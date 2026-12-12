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
	product, MarkerName                                = "argocd-ls", "cache-manifest.json"
	maxFileBytes, maxTotalBytes, maxMarker, maxEntries = 64 << 20, 128 << 20, 64 << 10, 4096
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
		entry  Entry
		root   *os.Root
		info   fs.FileInfo
		meta   manifest
		marker fileState
		files  []fileState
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
	defer func() {
		if err != nil && s != nil {
			_ = s.Close()
			s = nil
		}
		if err != nil && s == nil && n != nil {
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
	name := "chart-" + nonce
	if err := n.base.Mkdir(name, 0700); err != nil {
		return nil, err
	}
	root, info, err := childRoot(n.base, name, false)
	if err != nil {
		return nil, err
	}
	s = &Store{Directory: filepath.Join(n.directory, name), ns: n, root: root, info: info, files: map[string]fileState{}}
	_, id, err := dirInfo(root)
	if err != nil {
		return nil, err
	}
	s.metadata = manifest{SchemaVersion: 1, Product: product, Nonce: nonce, Directory: s.Directory, DirectoryIdentity: id, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Sealed: false, Files: []File{}}
	encoded, err := json.Marshal(s.metadata)
	if err != nil {
		return nil, err
	}
	s.marker, err = s.writeFile(MarkerName, append(encoded, '\n'), nil)
	if err != nil {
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
	return sameDir(s.ns.base, filepath.Base(s.Directory), s.info)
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
func (s *Store) writeFile(name string, data []byte, prev *fileState) (fileState, error) {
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
	defer func() {
		_ = f.Close()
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
	st, err := s.writeFile(name, data, prev)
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
		marker, err := s.writeFile(MarkerName, append(encoded, '\n'), &s.marker)
		if err != nil {
			return err
		}
		s.marker, s.metadata = marker, sealed
	}
	return nil
}
func allowedNames(root *os.Root, records []File) error {
	entries, err := namesIn(root, len(artifactNames)+1)
	if err != nil {
		return err
	}
	allowed := map[string]bool{MarkerName: true}
	for _, r := range records {
		allowed[r.Name] = true
	}
	hasMarker := false
	for _, e := range entries {
		info, err := root.Lstat(e.Name())
		if !allowed[e.Name()] {
			return fmt.Errorf("cache contains an unowned file: %s", e.Name())
		}
		if err != nil || !regular(info) {
			return fmt.Errorf("cache contains a symlink, directory or nonregular file: %s", e.Name())
		}
		if e.Name() == MarkerName {
			hasMarker = true
		}
	}
	if !hasMarker {
		return fmt.Errorf("cache ownership marker is missing")
	}
	return nil
}

func writeMarkerForRemove(root *os.Root, checkPlace func() error, prev fileState, nextMeta manifest) (fileState, error) {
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
	defer func() {
		_ = f.Close()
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
	name := filepath.Base(s.Directory)
	checkPlace := func() error {
		if err := s.ns.check(); err != nil {
			return err
		}
		return sameDir(s.ns.base, name, s.info)
	}
	var firstErr error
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
	}
	if firstErr == nil {
		if err := checkPlace(); err != nil {
			firstErr = err
		} else if _, err := verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
			firstErr = err
		} else if err := s.root.Remove(s.marker.record.Name); err != nil {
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
	if meta.SchemaVersion != 1 || meta.Product != product || !meta.Sealed || meta.Nonce != nonce || meta.Directory != res.entry.Directory || meta.DirectoryIdentity != id || tsErr != nil || len(meta.Files) > len(artifactNames) {
		return res, fmt.Errorf("cache marker is unsealed, copied or does not match this program/directory")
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
			if meta.Removing && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return res, err
		}
		res.files = append(res.files, fileState{r, verified})
	}
	if meta.Removing {
		if err := allowedNames(res.root, meta.Files); err != nil {
			return res, err
		}
	} else {
		if err := exactNames(res.root, meta.Files); err != nil {
			return res, err
		}
	}
	if err := sameDir(n.base, name, res.info); err != nil {
		return res, err
	}
	res.entry.Owned, res.entry.Files, res.entry.CreatedAt, res.meta, res.marker = true, meta.Files, meta.CreatedAt, meta, marker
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
		return err
	}
	defer v.root.Close()
	checkPlace := func() error {
		if err := n.check(); err != nil {
			return err
		}
		return sameDir(n.base, name, v.info)
	}
	if !v.meta.Removing {
		nextMeta := v.meta
		nextMeta.Removing = true
		updated, err := writeMarkerForRemove(v.root, checkPlace, v.marker, nextMeta)
		if err != nil {
			return err
		}
		v.marker, v.meta = updated, nextMeta
	}
	for _, st := range v.files {
		if err := checkPlace(); err != nil {
			return err
		}
		if _, err := verifyFile(v.root, st.record, st.info); err != nil {
			return err
		}
		if err := v.root.Remove(st.record.Name); err != nil {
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
	if err := v.root.Remove(v.marker.record.Name); err != nil {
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
	if err := checkPlace(); err != nil {
		return err
	}
	return n.base.Remove(name)
}
