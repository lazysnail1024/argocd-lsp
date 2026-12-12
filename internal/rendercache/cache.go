package rendercache

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
)

const (
	product, MarkerName                                               = "argocd-ls", "cache-manifest.json"
	maxFileBytes, maxTotalBytes, maxMarker, maxEntries, maxWriteTemps = 64 << 20, 128 << 20, 64 << 10, 4096, 16
)

var artifactNames = map[string]bool{"helm.stdout": true, "helm.stderr": true, "report.json": true, "generated.yaml": true}

type (
	File struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
		Mode   uint32 `json:"mode"`
	}
	Entry struct {
		Directory string `json:"directory"`
		Owned     bool   `json:"owned"`
		Reason    string `json:"reason,omitempty"`
		CreatedAt string `json:"createdAt,omitempty"`
		Files     []File `json:"files,omitempty"`
	}
	manifest struct {
		SchemaVersion     int    `json:"schemaVersion"`
		Product           string `json:"product"`
		Nonce             string `json:"nonce"`
		Directory         string `json:"directory"`
		DirectoryIdentity string `json:"directoryIdentity"`
		CreatedAt         string `json:"createdAt"`
		Sealed            bool   `json:"sealed"`
		Removing          bool   `json:"removing,omitempty"`
		Files             []File `json:"files"`
	}
	fileState struct {
		record File
		info   fs.FileInfo
	}
	Store struct {
		Directory string
		dirName   string
		mu        sync.Mutex
		ns        *namespace
		root      *os.Root
		info      fs.FileInfo
		metadata  manifest
		marker    fileState
		files     map[string]fileState
		closed    bool
	}
	namespace struct {
		cachePath, directory             string
		cache, product, base             *os.Root
		cacheInfo, productInfo, baseInfo fs.FileInfo
	}
	inspected struct {
		entry          Entry
		root           *os.Root
		info           fs.FileInfo
		meta           manifest
		marker         fileState
		markerRemoving bool
		files          []fileState
		temps          []fileState
	}
)

func randomNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func regular(i fs.FileInfo) bool {
	return i != nil && i.Mode().IsRegular() && i.Mode()&os.ModeSymlink == 0
}
func plainDir(i fs.FileInfo) bool { return i != nil && i.IsDir() && i.Mode()&os.ModeSymlink == 0 }
func validHex(v string, n int) bool {
	b, e := hex.DecodeString(v)
	return e == nil && len(b) == n && hex.EncodeToString(b) == v
}
func isWriteTempName(name string) bool {
	nonce, ok := strings.CutPrefix(name, ".write-")
	return ok && validHex(nonce, 16)
}
func dirInfo(root *os.Root) (fs.FileInfo, string, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("cache handle does not name a directory")
	}
	id, err := nativeDirectoryIdentity(f)
	if err != nil {
		return nil, "", err
	}
	return info, id, nil
}
func childRoot(parent *os.Root, name string, create bool) (*os.Root, fs.FileInfo, error) {
	if create {
		if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, nil, err
		}
	}
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !plainDir(before) {
		return nil, nil, fmt.Errorf("cache directory %q must not be a symlink or non-directory", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	opened, _, err := dirInfo(root)
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	after, pathErr := parent.Lstat(name)
	if pathErr != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, opened) || !os.SameFile(opened, after) {
		_ = root.Close()
		return nil, nil, fmt.Errorf("cache directory %q changed while opening", name)
	}
	return root, opened, nil
}
func openNamespace(create bool) (n *namespace, err error) {
	defer func() {
		if err != nil && n != nil {
			_ = n.close()
			n = nil
		}
	}()
	userCache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	cache, err := filepath.Abs(userCache)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(cache, 0700); err != nil {
			return nil, err
		}
	}
	cache, err = filepath.EvalSymlinks(cache)
	if err != nil {
		return nil, err
	}
	cacheRoot, err := os.OpenRoot(cache)
	if err != nil {
		return nil, err
	}
	n = &namespace{cachePath: cache, directory: filepath.Join(cache, product, "render"), cache: cacheRoot}
	n.cacheInfo, _, err = dirInfo(n.cache)
	if err != nil {
		return nil, err
	}
	n.product, n.productInfo, err = childRoot(n.cache, product, create)
	if err != nil {
		return nil, err
	}
	n.base, n.baseInfo, err = childRoot(n.product, "render", create)
	if err != nil {
		return nil, err
	}
	if err := n.check(); err != nil {
		return nil, err
	}
	return n, nil
}
func sameDir(parent *os.Root, name string, expected fs.FileInfo) error {
	cur, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if !plainDir(cur) || !os.SameFile(cur, expected) {
		return fmt.Errorf("cache directory identity changed: %s", name)
	}
	return nil
}
func (n *namespace) check() error {
	cur, err := os.Lstat(n.cachePath)
	if err != nil {
		return err
	}
	if !plainDir(cur) || !os.SameFile(cur, n.cacheInfo) {
		return fmt.Errorf("user cache anchor changed")
	}
	if err := sameDir(n.cache, product, n.productInfo); err != nil {
		return err
	}
	return sameDir(n.product, "render", n.baseInfo)
}
func (n *namespace) close() error {
	var errs []error
	for _, r := range []*os.Root{n.base, n.product, n.cache} {
		if r != nil {
			errs = append(errs, r.Close())
		}
	}
	return errors.Join(errs...)
}
func Create() (s *Store, err error) {
	var n *namespace
	var stageName string
	var stageInfo fs.FileInfo
	var published bool
	var keepStage bool
	defer func() {
		if err == nil {
			return
		}
		if s != nil {
			if !published && !keepStage && stageName != "" && s.root != nil && s.marker.info != nil {
				if _, vErr := verifyFile(s.root, s.marker.record, s.marker.info); vErr == nil {
					_ = s.root.Remove(MarkerName)
				}
			}
			if s.root != nil {
				_ = s.root.Close()
			}
			if !published && !keepStage && stageName != "" && stageInfo != nil && s.ns != nil {
				if s.ns.check() == nil && sameDir(s.ns.base, stageName, stageInfo) == nil {
					_ = s.ns.base.Remove(stageName)
				}
			}
			if s.ns != nil {
				_ = s.ns.close()
			}
			s = nil
			return
		}
		if n != nil {
			if !published && !keepStage && stageName != "" && stageInfo != nil {
				if n.check() == nil && sameDir(n.base, stageName, stageInfo) == nil {
					_ = n.base.Remove(stageName)
				}
			}
			_ = n.close()
		}
	}()
	n, err = openNamespace(true)
	if err != nil {
		return nil, err
	}
	nonce, err := randomNonce()
	if err != nil {
		return nil, err
	}
	stageName = ".creating-" + nonce
	name := "chart-" + nonce
	if err = n.base.Mkdir(stageName, 0700); err != nil {
		return nil, err
	}
	var root *os.Root
	root, stageInfo, err = childRoot(n.base, stageName, false)
	if err != nil {
		return nil, err
	}
	s = &Store{
		Directory: filepath.Join(n.directory, name),
		dirName:   stageName,
		ns:        n,
		root:      root,
		info:      stageInfo,
		files:     map[string]fileState{},
	}
	if err = emitTraceStep("writerCreateStage", true); err != nil {
		if errors.Is(err, errTraceCrash) {
			keepStage = true
		}
		return nil, err
	}
	_, id, err := dirInfo(root)
	if err != nil {
		return nil, err
	}
	s.metadata = manifest{
		SchemaVersion:     1,
		Product:           product,
		Nonce:             nonce,
		Directory:         s.Directory,
		DirectoryIdentity: id,
		CreatedAt:         time.Now().UTC().Format(time.RFC3339Nano),
		Sealed:            false,
		Files:             []File{},
	}
	encoded, err := json.Marshal(s.metadata)
	if err != nil {
		return nil, err
	}
	s.marker, err = s.writeFile(MarkerName, append(encoded, '\n'), nil, "", "")
	if err != nil {
		return nil, err
	}
	if err = emitTraceStep("writerWriteStageMarker", true); err != nil {
		if errors.Is(err, errTraceCrash) {
			keepStage = true
		}
		return nil, err
	}
	if err = s.check(); err != nil {
		return nil, err
	}
	if _, err = verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
		return nil, err
	}
	if _, statErr := n.base.Lstat(name); !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("cache destination already exists: %s", name)
	}
	if err = n.base.Rename(stageName, name); err != nil {
		return nil, err
	}
	s.dirName = name
	published = true
	if err = s.check(); err != nil {
		return nil, err
	}
	if _, err = verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
		return nil, err
	}
	if err = emitTraceStep("writerPublishDir", true); err != nil {
		return nil, err
	}
	return s, nil
}
func (s *Store) check() error {
	if s.closed {
		return os.ErrClosed
	}
	if err := s.ns.check(); err != nil {
		return err
	}
	return sameDir(s.ns.base, s.dirName, s.info)
}
func verifyFile(root *os.Root, rec File, expected fs.FileInfo) (fs.FileInfo, error) {
	before, err := root.Lstat(rec.Name)
	if err != nil {
		return nil, err
	}
	if !regular(before) || before.Size() != rec.Size || uint32(before.Mode()) != rec.Mode || (expected != nil && !os.SameFile(before, expected)) {
		return nil, fmt.Errorf("artifact file changed or is not regular: %s", rec.Name)
	}
	f, err := openRegular(root, rec.Name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !regular(opened) || !os.SameFile(before, opened) {
		return nil, fmt.Errorf("artifact file changed while opening: %s", rec.Name)
	}
	h := sha256.New()
	count, err := io.Copy(h, io.LimitReader(f, rec.Size+1))
	if err != nil {
		return nil, err
	}
	after, e1 := f.Stat()
	pathInfo, e2 := root.Lstat(rec.Name)
	if e1 != nil || e2 != nil || !regular(pathInfo) || !os.SameFile(opened, pathInfo) || count != rec.Size || after.Size() != rec.Size || uint32(after.Mode()) != rec.Mode || hex.EncodeToString(h.Sum(nil)) != rec.SHA256 {
		return nil, fmt.Errorf("artifact content, mode or identity changed: %s", rec.Name)
	}
	return after, nil
}
func (s *Store) writeFile(name string, data []byte, prev *fileState, createStep, renameStep string) (fileState, error) {
	if err := s.check(); err != nil {
		return fileState{}, err
	}
	tmp := name
	if prev != nil {
		if _, err := verifyFile(s.root, prev.record, prev.info); err != nil {
			return fileState{}, err
		}
		nonce, err := randomNonce()
		if err != nil {
			return fileState{}, err
		}
		tmp = ".write-" + nonce
	} else {
		_, err := s.root.Lstat(name)
		if !errors.Is(err, fs.ErrNotExist) {
			return fileState{}, fmt.Errorf("artifact destination is not a fresh owned leaf: %s", name)
		}
	}
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fileState{}, err
	}
	info, infoErr := f.Stat()
	keepTemp := false
	defer func() {
		_ = f.Close()
		if keepTemp {
			return
		}
		cur, e := s.root.Lstat(tmp)
		if tmp != name && e == nil && regular(cur) && info != nil && os.SameFile(info, cur) {
			_ = s.root.Remove(tmp)
		}
	}()
	if infoErr != nil {
		return fileState{}, infoErr
	}
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		return fileState{}, err
	}
	if err := f.Sync(); err != nil {
		return fileState{}, err
	}
	info, err = f.Stat()
	if err != nil {
		return fileState{}, err
	}
	if err := f.Close(); err != nil {
		return fileState{}, err
	}
	if prev != nil && createStep != "" {
		if err := emitTraceStep(createStep, true); err != nil {
			if errors.Is(err, errTraceCrash) {
				keepTemp = true
			}
			return fileState{}, err
		}
	}
	if err := s.check(); err != nil {
		return fileState{}, err
	}
	if prev != nil {
		if _, err := verifyFile(s.root, prev.record, prev.info); err != nil {
			return fileState{}, err
		}
		if err := s.root.Rename(tmp, name); err != nil {
			return fileState{}, err
		}
	}
	rec := File{name, int64(len(data)), wt.SHA256Hex(data), uint32(info.Mode())}
	verified, err := verifyFile(s.root, rec, info)
	if err != nil {
		return fileState{}, err
	}
	if prev != nil && renameStep != "" {
		if err := emitTraceStep(renameStep, true); err != nil {
			return fileState{}, err
		}
	}
	return fileState{rec, verified}, nil
}
func (s *Store) Write(name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !artifactNames[name] || s.metadata.Sealed || len(data) > maxFileBytes {
		return fmt.Errorf("unsupported, sealed, or oversized render artifact leaf %q", name)
	}
	total := int64(len(data))
	for k, v := range s.files {
		if k != name {
			total += v.record.Size
		}
	}
	if total > maxTotalBytes {
		return fmt.Errorf("render artifact inventory exceeds %d bytes", maxTotalBytes)
	}
	var prev *fileState
	if p, ok := s.files[name]; ok {
		prev = &p
	}
	st, err := s.writeFile(name, data, prev, "", "")
	if err != nil {
		return err
	}
	s.files[name] = st
	return nil
}
func namesIn(root *os.Root, limit int) ([]fs.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("cache directory has more than %d entries", limit)
	}
	return entries, nil
}
func exactNames(root *os.Root, records []File) error {
	entries, err := namesIn(root, len(artifactNames)+1)
	if err != nil {
		return err
	}
	expected := map[string]bool{MarkerName: true}
	for _, r := range records {
		expected[r.Name] = true
	}
	if len(entries) != len(expected) {
		return fmt.Errorf("cache contains missing or extra files")
	}
	for _, e := range entries {
		info, err := root.Lstat(e.Name())
		if !expected[e.Name()] {
			return fmt.Errorf("cache contains an unowned file: %s", e.Name())
		}
		if err != nil || !regular(info) {
			return fmt.Errorf("cache contains a symlink, directory or nonregular file: %s", e.Name())
		}
	}
	return nil
}
func (s *Store) Seal() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	records := make([]File, 0, len(s.files))
	for _, st := range s.files {
		if _, err := verifyFile(s.root, st.record, st.info); err != nil {
			return err
		}
		records = append(records, st.record)
	}
	slices.SortFunc(records, func(a, b File) int { return cmp.Compare(a.Name, b.Name) })
	if err := exactNames(s.root, records); err != nil {
		return err
	}
	if _, err := verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
		return err
	}
	if !s.metadata.Sealed {
		sealed := s.metadata
		sealed.Sealed, sealed.Files = true, records
		encoded, err := json.Marshal(sealed)
		if err != nil {
			return err
		}
		marker, err := s.writeFile(MarkerName, append(encoded, '\n'), &s.marker, "writerSealCreateTemp", "writerSealRenameTemp")
		if err != nil {
			return err
		}
		s.marker, s.metadata = marker, sealed
	}
	return nil
}
func verifyWriteTemp(root *os.Root, name string, info fs.FileInfo, expectedPrefix, extraExact []byte) (fileState, error) {
	if !regular(info) {
		return fileState{}, fmt.Errorf("cache contains a symlink, directory or nonregular file: %s", name)
	}
	maxLen := max(len(expectedPrefix), len(extraExact))
	if info.Size() < 0 || info.Size() > int64(maxLen) {
		return fileState{}, fmt.Errorf("cache contains an unowned file: %s", name)
	}
	f, err := openRegular(root, name)
	if err != nil {
		return fileState{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !regular(opened) || !os.SameFile(info, opened) {
		return fileState{}, fmt.Errorf("cache temp file changed while opening: %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxLen)+1))
	if err != nil {
		return fileState{}, err
	}
	matchesPrefix := len(data) <= len(expectedPrefix) && bytes.HasPrefix(expectedPrefix, data)
	matchesExact := len(extraExact) > 0 && bytes.Equal(data, extraExact)
	if !matchesPrefix && !matchesExact {
		return fileState{}, fmt.Errorf("cache contains an unowned file: %s", name)
	}
	rec := File{name, int64(len(data)), wt.SHA256Hex(data), uint32(opened.Mode())}
	verified, err := verifyFile(root, rec, opened)
	if err != nil {
		return fileState{}, err
	}
	return fileState{rec, verified}, nil
}

// findPendingManifestWriteTemp checks an unsealed entry directory for a complete,
// identity-matching manifest written to .write-<nonce> before a pre-rename crash
// in Store.Abort() (Removing=true) or Store.Seal() (Sealed=true). Empty or partial
// .write-<nonce> files on an unsealed entry fail closed to preserve ZeroUnsealedDeletion.
func findPendingManifestWriteTemp(root *os.Root, base manifest) (manifest, bool) {
	entries, err := namesIn(root, len(artifactNames)+1+maxWriteTemps)
	if err != nil {
		return manifest{}, false
	}
	var sealedCand manifest
	hasSealed := false
	for _, e := range entries {
		name := e.Name()
		if !isWriteTempName(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !regular(info) || info.Size() <= 0 || info.Size() > maxMarker {
			continue
		}
		f, err := openRegular(root, name)
		if err != nil {
			continue
		}
		opened, statErr := f.Stat()
		var data []byte
		var readErr error
		if statErr == nil && regular(opened) && os.SameFile(info, opened) {
			data, readErr = io.ReadAll(io.LimitReader(f, maxMarker+1))
		}
		_ = f.Close()
		if statErr != nil || readErr != nil || len(data) == 0 || len(data) > maxMarker {
			continue
		}
		var cand manifest
		var extra any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if dec.Decode(&cand) != nil || !errors.Is(dec.Decode(&extra), io.EOF) {
			continue
		}
		if cand.SchemaVersion != 1 || cand.Product != product ||
			cand.Nonce != base.Nonce || cand.Directory != base.Directory ||
			cand.DirectoryIdentity != base.DirectoryIdentity || cand.CreatedAt != base.CreatedAt ||
			len(cand.Files) > len(artifactNames) {
			continue
		}
		if cand.Removing {
			return cand, true
		}
		if cand.Sealed {
			sealedCand, hasSealed = cand, true
		}
	}
	return sealedCand, hasSealed
}

func inspectEntries(root *os.Root, meta manifest, allowMissing bool, extraExact []byte) ([]fileState, error) {
	entries, err := namesIn(root, len(artifactNames)+1+maxWriteTemps)
	if err != nil {
		return nil, err
	}
	expectedMeta := meta
	expectedMeta.Removing = true
	encoded, err := json.Marshal(expectedMeta)
	if err != nil {
		return nil, err
	}
	expectedRemoving := append(encoded, '\n')
	allowed := map[string]bool{MarkerName: true}
	for _, r := range meta.Files {
		allowed[r.Name] = true
	}
	seenAllowed := map[string]bool{}
	var temps []fileState
	for _, e := range entries {
		name := e.Name()
		info, err := root.Lstat(name)
		if allowed[name] {
			if err != nil || !regular(info) {
				return nil, fmt.Errorf("cache contains a symlink, directory or nonregular file: %s", name)
			}
			seenAllowed[name] = true
			continue
		}
		if isWriteTempName(name) {
			if err != nil {
				return nil, err
			}
			st, err := verifyWriteTemp(root, name, info, expectedRemoving, extraExact)
			if err != nil {
				return nil, err
			}
			temps = append(temps, st)
			continue
		}
		return nil, fmt.Errorf("cache contains an unowned file: %s", name)
	}
	if !seenAllowed[MarkerName] {
		return nil, fmt.Errorf("cache ownership marker is missing")
	}
	if !allowMissing && len(seenAllowed) != len(allowed) {
		return nil, fmt.Errorf("cache contains missing or extra files")
	}
	return temps, nil
}

var (
	traceStepHook func(step string, ok bool) error
	errTraceCrash = errors.New("simulated trace crash")
)

func emitTraceStep(step string, ok bool) error {
	if traceStepHook != nil {
		return traceStepHook(step, ok)
	}
	return nil
}

func writeMarkerForRemove(root *os.Root, checkPlace func() error, prev fileState, nextMeta manifest, aborting bool) (fileState, error) {
	if err := checkPlace(); err != nil {
		return fileState{}, err
	}
	if _, err := verifyFile(root, prev.record, prev.info); err != nil {
		return fileState{}, err
	}
	encoded, err := json.Marshal(nextMeta)
	if err != nil {
		return fileState{}, err
	}
	data := append(encoded, '\n')
	nonce, err := randomNonce()
	if err != nil {
		return fileState{}, err
	}
	tmp := ".write-" + nonce
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fileState{}, err
	}
	info, infoErr := f.Stat()
	keepTemp := false
	defer func() {
		_ = f.Close()
		if keepTemp {
			return
		}
		cur, e := root.Lstat(tmp)
		if e == nil && regular(cur) && info != nil && os.SameFile(info, cur) {
			_ = root.Remove(tmp)
		}
	}()
	if infoErr != nil {
		return fileState{}, infoErr
	}
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		return fileState{}, err
	}
	if err := f.Sync(); err != nil {
		return fileState{}, err
	}
	info, err = f.Stat()
	if err != nil {
		return fileState{}, err
	}
	if err := f.Close(); err != nil {
		return fileState{}, err
	}
	createStep := "removerCreateWriteTemp"
	renameStep := "removerRenameWriteTemp"
	if aborting {
		createStep = "writerAbortCreateTemp"
		renameStep = "writerAbortRenameTemp"
	}
	if err := emitTraceStep(createStep, true); err != nil {
		if errors.Is(err, errTraceCrash) {
			keepTemp = true
		}
		return fileState{}, err
	}
	if err := checkPlace(); err != nil {
		return fileState{}, err
	}
	if _, err := verifyFile(root, prev.record, prev.info); err != nil {
		return fileState{}, err
	}
	if err := root.Rename(tmp, MarkerName); err != nil {
		return fileState{}, err
	}
	rec := File{MarkerName, int64(len(data)), wt.SHA256Hex(data), uint32(info.Mode())}
	verified, err := verifyFile(root, rec, info)
	if err != nil {
		return fileState{}, err
	}
	if err := emitTraceStep(renameStep, true); err != nil {
		return fileState{}, err
	}
	return fileState{rec, verified}, nil
}

func (s *Store) Abort() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.metadata.Sealed {
		s.closed = true
		return errors.Join(s.root.Close(), s.ns.close())
	}
	s.closed = true
	name := s.dirName
	checkPlace := func() error {
		if err := s.ns.check(); err != nil {
			return err
		}
		return sameDir(s.ns.base, name, s.info)
	}
	var firstErr error
	if !s.metadata.Removing {
		records := make([]File, 0, len(s.files))
		for _, st := range s.files {
			records = append(records, st.record)
		}
		slices.SortFunc(records, func(a, b File) int { return cmp.Compare(a.Name, b.Name) })
		abortMeta := s.metadata
		abortMeta.Removing, abortMeta.Files = true, records
		updated, err := writeMarkerForRemove(s.root, checkPlace, s.marker, abortMeta, true)
		if err != nil {
			firstErr = err
		} else {
			s.marker, s.metadata = updated, abortMeta
		}
	}
	if firstErr == nil {
		for _, st := range s.files {
			if err := checkPlace(); err != nil {
				firstErr = cmp.Or(firstErr, err)
				break
			}
			if _, err := verifyFile(s.root, st.record, st.info); err != nil {
				firstErr = cmp.Or(firstErr, err)
				break
			}
			if err := s.root.Remove(st.record.Name); err != nil {
				firstErr = cmp.Or(firstErr, err)
				break
			}
			if err := emitTraceStep("writerAbortRemoveGen", true); err != nil {
				firstErr = cmp.Or(firstErr, err)
				break
			}
		}
	}
	if firstErr == nil {
		if err := checkPlace(); err != nil {
			firstErr = err
		} else if err := exactNames(s.root, nil); err != nil {
			firstErr = fmt.Errorf("cache directory changed during abort; unlisted entries were preserved")
		} else if _, err := verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
			firstErr = err
		} else if err := s.root.Remove(s.marker.record.Name); err != nil {
			firstErr = err
		} else if err := emitTraceStep("writerAbortRemoveMarker", true); err != nil {
			firstErr = err
		} else if remaining, err := namesIn(s.root, len(artifactNames)+1); err != nil {
			firstErr = err
		} else if len(remaining) != 0 {
			firstErr = fmt.Errorf("cache directory changed during abort; unlisted entries were preserved")
		}
	}
	closeRootErr := s.root.Close()
	if firstErr == nil && closeRootErr == nil {
		if err := checkPlace(); err != nil {
			firstErr = err
		} else {
			firstErr = s.ns.base.Remove(name)
			if firstErr == nil {
				firstErr = emitTraceStep("writerAbortRemoveDir", true)
			}
		}
	}
	return errors.Join(firstErr, closeRootErr, s.ns.close())
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return errors.Join(s.root.Close(), s.ns.close())
}
func inspect(n *namespace, name string) (res inspected, err error) {
	res = inspected{entry: Entry{Directory: filepath.Join(n.directory, name)}}
	defer func() {
		if err != nil && res.root != nil {
			_ = res.root.Close()
			res.root = nil
		}
	}()
	nonce, ok := strings.CutPrefix(name, "chart-")
	if !ok || !validHex(nonce, 16) {
		return res, fmt.Errorf("directory is not a program-allocated render entry")
	}
	if err := n.check(); err != nil {
		return res, err
	}
	res.root, res.info, err = childRoot(n.base, name, false)
	if err != nil {
		return res, err
	}
	info, e := res.root.Lstat(MarkerName)
	if e != nil || !regular(info) || info.Size() <= 0 || info.Size() > maxMarker {
		return res, fmt.Errorf("cache ownership marker is missing or not a bounded regular file")
	}
	f, err := openRegular(res.root, MarkerName)
	if err != nil {
		return res, err
	}
	defer f.Close()
	opened, e := f.Stat()
	if e != nil || !regular(opened) || !os.SameFile(info, opened) {
		return res, fmt.Errorf("cache marker changed while opening")
	}
	data, e := io.ReadAll(io.LimitReader(f, maxMarker+1))
	if e != nil || len(data) > maxMarker {
		return res, fmt.Errorf("cache marker is unreadable or exceeds its bound")
	}
	meta, extra, dec := manifest{}, any(nil), json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&meta); err != nil {
		return res, err
	}
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return res, fmt.Errorf("cache marker contains trailing data")
	}
	rec := File{MarkerName, int64(len(data)), wt.SHA256Hex(data), uint32(opened.Mode())}
	verifiedMarker, err := verifyFile(res.root, rec, opened)
	if err != nil {
		return res, err
	}
	marker := fileState{rec, verifiedMarker}
	_, id, err := dirInfo(res.root)
	if err != nil {
		return res, err
	}
	_, tsErr := time.Parse(time.RFC3339Nano, meta.CreatedAt)
	if meta.SchemaVersion != 1 || meta.Product != product || meta.Nonce != nonce || meta.Directory != res.entry.Directory || meta.DirectoryIdentity != id || tsErr != nil || len(meta.Files) > len(artifactNames) {
		return res, fmt.Errorf("cache marker is unsealed, copied or does not match this program/directory")
	}
	onDiskSealed := meta.Sealed
	onDiskRemoving := meta.Removing
	if !meta.Sealed && !meta.Removing {
		if pending, ok := findPendingManifestWriteTemp(res.root, meta); ok {
			meta = pending
		} else {
			return res, fmt.Errorf("cache marker is unsealed, copied or does not match this program/directory")
		}
	}
	seen, total := map[string]bool{}, int64(0)
	for _, r := range meta.Files {
		if !artifactNames[r.Name] || seen[r.Name] || r.Size < 0 || r.Size > maxFileBytes || !validHex(r.SHA256, sha256.Size) {
			return res, fmt.Errorf("cache inventory contains an invalid or repeated artifact")
		}
		seen[r.Name], total = true, total+r.Size
		if total > maxTotalBytes {
			return res, fmt.Errorf("cache inventory exceeds its byte bound")
		}
		verified, err := verifyFile(res.root, r, nil)
		if err != nil {
			if onDiskRemoving && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return res, err
		}
		res.files = append(res.files, fileState{r, verified})
	}
	var extraExact []byte
	if meta.Sealed && (!onDiskSealed || onDiskRemoving) {
		sealedMeta := meta
		sealedMeta.Removing = false
		encodedSealed, err := json.Marshal(sealedMeta)
		if err != nil {
			return res, err
		}
		extraExact = append(encodedSealed, '\n')
	}
	temps, err := inspectEntries(res.root, meta, onDiskRemoving, extraExact)
	if err != nil {
		return res, err
	}
	if err := sameDir(n.base, name, res.info); err != nil {
		return res, err
	}
	res.entry.Owned, res.entry.Files, res.entry.CreatedAt, res.meta, res.marker, res.markerRemoving, res.temps = true, meta.Files, meta.CreatedAt, meta, marker, onDiskRemoving, temps
	return res, nil
}
func List() ([]Entry, error) {
	result := []Entry{}
	n, err := openNamespace(false)
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer n.close()
	entries, err := namesIn(n.base, maxEntries)
	if err != nil {
		return result, err
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	for _, e := range entries {
		v, err := inspect(n, e.Name())
		if err != nil {
			v.entry.Reason = err.Error()
		} else {
			_ = v.root.Close()
		}
		result = append(result, v.entry)
	}
	return result, nil
}
func Remove(directory string) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return fmt.Errorf("cache removal requires one absolute managed artifact directory")
	}
	n, err := openNamespace(false)
	if err != nil {
		return err
	}
	defer n.close()
	if filepath.Dir(directory) != n.directory {
		return fmt.Errorf("refusing to remove a directory outside the default program cache")
	}
	name := filepath.Base(directory)
	v, err := inspect(n, name)
	if err != nil {
		_ = emitTraceStep("removerInspect", false)
		return err
	}
	defer v.root.Close()
	if err := emitTraceStep("removerInspect", true); err != nil {
		return err
	}
	checkPlace := func() error {
		if err := n.check(); err != nil {
			return err
		}
		return sameDir(n.base, name, v.info)
	}
	if !v.markerRemoving {
		nextMeta := v.meta
		nextMeta.Removing = true
		updated, err := writeMarkerForRemove(v.root, checkPlace, v.marker, nextMeta, false)
		if err != nil {
			return err
		}
		v.marker, v.meta, v.markerRemoving = updated, nextMeta, true
	}
	for _, st := range v.temps {
		if err := checkPlace(); err != nil {
			return err
		}
		if _, err := verifyFile(v.root, st.record, st.info); err != nil {
			return err
		}
		if err := emitTraceStep("removerVerifyTemp", true); err != nil {
			return err
		}
		if err := v.root.Remove(st.record.Name); err != nil {
			return err
		}
		if err := emitTraceStep("removerRemoveTemp", true); err != nil {
			return err
		}
	}
	for _, st := range v.files {
		if err := checkPlace(); err != nil {
			return err
		}
		if _, err := verifyFile(v.root, st.record, st.info); err != nil {
			return err
		}
		if err := emitTraceStep("removerVerifyGen", true); err != nil {
			return err
		}
		if err := v.root.Remove(st.record.Name); err != nil {
			return err
		}
		if err := emitTraceStep("removerRemoveGen", true); err != nil {
			return err
		}
	}
	if err := checkPlace(); err != nil {
		return err
	}
	if err := exactNames(v.root, nil); err != nil {
		return fmt.Errorf("cache directory changed during removal; unlisted entries were preserved")
	}
	if _, err := verifyFile(v.root, v.marker.record, v.marker.info); err != nil {
		return err
	}
	if err := emitTraceStep("removerVerifyMarker", true); err != nil {
		return err
	}
	if err := v.root.Remove(v.marker.record.Name); err != nil {
		return err
	}
	if err := emitTraceStep("removerRemoveMarker", true); err != nil {
		return err
	}
	if err := checkPlace(); err != nil {
		return err
	}
	remaining, err := namesIn(v.root, len(artifactNames)+1)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("cache directory changed during removal; unlisted entries were preserved")
	}
	if err := v.root.Close(); err != nil {
		return err
	}
	if err := emitTraceStep("removerCheckEmptyAndClose", true); err != nil {
		return err
	}
	if err := checkPlace(); err != nil {
		return err
	}
	if err := n.base.Remove(name); err != nil {
		return err
	}
	return emitTraceStep("removerRemoveEntryDir", true)
}
