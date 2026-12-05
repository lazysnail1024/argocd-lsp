package rendercache

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		marker fileState
		files  []fileState
	}
)

func randomNonce() string { var b [16]byte; wt.Must(rand.Read(b[:])); return hex.EncodeToString(b[:]) }
func regular(i fs.FileInfo) bool {
	return i != nil && i.Mode().IsRegular() && i.Mode()&os.ModeSymlink == 0
}
func plainDir(i fs.FileInfo) bool { return i != nil && i.IsDir() && i.Mode()&os.ModeSymlink == 0 }
func validHex(v string, n int) bool {
	b, e := hex.DecodeString(v)
	return e == nil && len(b) == n && hex.EncodeToString(b) == v
}
func dirInfo(root *os.Root) (fs.FileInfo, string) {
	f := wt.Must(root.Open("."))
	defer f.Close()
	info := wt.Must(f.Stat())
	wt.Reqf(info.IsDir(), "cache handle does not name a directory")
	return info, wt.Must(nativeDirectoryIdentity(f))
}
func childRoot(parent *os.Root, name string, create bool) (*os.Root, fs.FileInfo) {
	wt.DoIf(create, func() { e := parent.Mkdir(name, 0700); wt.ChkIf(!errors.Is(e, fs.ErrExist), e) })
	before := wt.Must(parent.Lstat(name))
	wt.Reqf(plainDir(before), "cache directory %q must not be a symlink or non-directory", name)
	root := wt.Must(parent.OpenRoot(name))
	opened, _ := dirInfo(root)
	after, pathErr := parent.Lstat(name)
	wt.DoIf(pathErr != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, opened) || !os.SameFile(opened, after), func() {
		root.Close()
		wt.Reqf(false, "cache directory %q changed while opening", name)
	})
	return root, opened
}
func openNamespace(create bool) (n *namespace, err error) {
	defer func() { wt.DoIf(err != nil && n != nil, func() { n.close(); n = nil }) }()
	defer wt.Catch(&err)
	cache := wt.Must(filepath.Abs(wt.Must(os.UserCacheDir())))
	wt.DoIf(create, func() { wt.Chk(os.MkdirAll(cache, 0700)) })
	cache = wt.Must(filepath.EvalSymlinks(cache))
	n = &namespace{cachePath: cache, directory: filepath.Join(cache, product, "render"), cache: wt.Must(os.OpenRoot(cache))}
	n.cacheInfo, _ = dirInfo(n.cache)
	n.product, n.productInfo = childRoot(n.cache, product, create)
	n.base, n.baseInfo = childRoot(n.product, "render", create)
	n.check()
	return n, nil
}
func sameDir(parent *os.Root, name string, expected fs.FileInfo) {
	cur := wt.Must(parent.Lstat(name))
	wt.Reqf(plainDir(cur) && os.SameFile(cur, expected), "cache directory identity changed: %s", name)
}
func (n *namespace) check() {
	cur := wt.Must(os.Lstat(n.cachePath))
	wt.Reqf(plainDir(cur) && os.SameFile(cur, n.cacheInfo), "user cache anchor changed")
	sameDir(n.cache, product, n.productInfo)
	sameDir(n.product, "render", n.baseInfo)
}
func (n *namespace) close() error {
	var errs []error
	wt.Each([]*os.Root{n.base, n.product, n.cache}, func(r *os.Root) { wt.DoIf(r != nil, func() { errs = append(errs, r.Close()) }) })
	return errors.Join(errs...)
}
func Create() (s *Store, err error) {
	var n *namespace
	defer func() {
		wt.DoIf(err != nil && s != nil, func() { s.Close(); s = nil })
		wt.DoIf(err != nil && s == nil && n != nil, func() { n.close() })
	}()
	defer wt.Catch(&err)
	n = wt.Must(openNamespace(true))
	nonce := randomNonce()
	name := "chart-" + nonce
	wt.Chk(n.base.Mkdir(name, 0700))
	root, info := childRoot(n.base, name, false)
	s = &Store{Directory: filepath.Join(n.directory, name), ns: n, root: root, info: info, files: map[string]fileState{}}
	_, id := dirInfo(root)
	s.metadata = manifest{1, product, nonce, s.Directory, id, time.Now().UTC().Format(time.RFC3339Nano), false, []File{}}
	s.marker = s.writeFile(MarkerName, append(wt.Must(json.Marshal(s.metadata)), '\n'), nil)
	return s, nil
}
func (s *Store) check() {
	wt.ChkIf(s.closed, os.ErrClosed)
	s.ns.check()
	sameDir(s.ns.base, filepath.Base(s.Directory), s.info)
}
func verifyFile(root *os.Root, rec File, expected fs.FileInfo) fs.FileInfo {
	before := wt.Must(root.Lstat(rec.Name))
	wt.Reqf(regular(before) && before.Size() == rec.Size && uint32(before.Mode()) == rec.Mode && (expected == nil || os.SameFile(before, expected)), "artifact file changed or is not regular: %s", rec.Name)
	f := wt.Must(openRegular(root, rec.Name))
	defer f.Close()
	opened, err := f.Stat()
	wt.Reqf(err == nil && regular(opened) && os.SameFile(before, opened), "artifact file changed while opening: %s", rec.Name)
	h := sha256.New()
	count := wt.Must(io.Copy(h, io.LimitReader(f, rec.Size+1)))
	after, e1 := f.Stat()
	pathInfo, e2 := root.Lstat(rec.Name)
	wt.Reqf(e1 == nil && e2 == nil && regular(pathInfo) && os.SameFile(opened, pathInfo) && count == rec.Size && after.Size() == rec.Size && uint32(after.Mode()) == rec.Mode && hex.EncodeToString(h.Sum(nil)) == rec.SHA256, "artifact content, mode or identity changed: %s", rec.Name)
	return after
}
func (s *Store) writeFile(name string, data []byte, prev *fileState) fileState {
	s.check()
	tmp := name
	if prev != nil {
		verifyFile(s.root, prev.record, prev.info)
		tmp = ".write-" + randomNonce()
	} else {
		_, err := s.root.Lstat(name)
		wt.Reqf(errors.Is(err, fs.ErrNotExist), "artifact destination is not a fresh owned leaf: %s", name)
	}
	f := wt.Must(s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600))
	info, infoErr := f.Stat()
	defer func() {
		f.Close()
		cur, e := s.root.Lstat(tmp)
		wt.DoIf(tmp != name && e == nil && regular(cur) && info != nil && os.SameFile(info, cur), func() { _ = s.root.Remove(tmp) })
	}()
	wt.Chk(infoErr)
	wt.Must(io.Copy(f, bytes.NewReader(data)))
	wt.Chk(f.Sync())
	info = wt.Must(f.Stat())
	wt.Chk(f.Close())
	s.check()
	wt.DoIf(prev != nil, func() { verifyFile(s.root, prev.record, prev.info); wt.Chk(s.root.Rename(tmp, name)) })
	rec := File{name, int64(len(data)), wt.SHA256Hex(data), uint32(info.Mode())}
	return fileState{rec, verifyFile(s.root, rec, info)}
}
func (s *Store) Write(name string, data []byte) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer wt.Catch(&err)
	wt.Reqf(artifactNames[name] && !s.metadata.Sealed && len(data) <= maxFileBytes, "unsupported, sealed, or oversized render artifact leaf %q", name)
	total := int64(len(data))
	for k, v := range s.files {
		total += wt.Pick(k != name, v.record.Size, 0)
	}
	wt.Reqf(total <= maxTotalBytes, "render artifact inventory exceeds %d bytes", maxTotalBytes)
	p, ok := s.files[name]
	s.files[name] = s.writeFile(name, data, wt.Pick(ok, &p, nil))
	return nil
}
func namesIn(root *os.Root, limit int) []fs.DirEntry {
	f := wt.Must(root.Open("."))
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	wt.ChkIf(!errors.Is(err, io.EOF), err)
	wt.Reqf(len(entries) <= limit, "cache directory has more than %d entries", limit)
	return entries
}
func exactNames(root *os.Root, records []File) {
	entries, expected := namesIn(root, len(artifactNames)+1), map[string]bool{MarkerName: true}
	wt.Each(records, func(r File) { expected[r.Name] = true })
	wt.Reqf(len(entries) == len(expected), "cache contains missing or extra files")
	for _, e := range entries {
		info, err := root.Lstat(e.Name())
		wt.Reqf(expected[e.Name()], "cache contains an unowned file: %s", e.Name())
		wt.Reqf(err == nil && regular(info), "cache contains a symlink, directory or nonregular file: %s", e.Name())
	}
}
func (s *Store) Seal() (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer wt.Catch(&err)
	s.check()
	records := make([]File, 0, len(s.files))
	for _, st := range s.files {
		verifyFile(s.root, st.record, st.info)
		records = append(records, st.record)
	}
	slices.SortFunc(records, func(a, b File) int { return cmp.Compare(a.Name, b.Name) })
	exactNames(s.root, records)
	verifyFile(s.root, s.marker.record, s.marker.info)
	wt.DoIf(!s.metadata.Sealed, func() {
		sealed := s.metadata
		sealed.Sealed, sealed.Files = true, records
		s.marker, s.metadata = s.writeFile(MarkerName, append(wt.Must(json.Marshal(sealed)), '\n'), &s.marker), sealed
	})
	return nil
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
	defer func() { wt.DoIf(err != nil && res.root != nil, func() { res.root.Close(); res.root = nil }) }()
	defer wt.Catch(&err)
	nonce, ok := strings.CutPrefix(name, "chart-")
	wt.Reqf(ok && validHex(nonce, 16), "directory is not a program-allocated render entry")
	n.check()
	res.root, res.info = childRoot(n.base, name, false)
	info, e := res.root.Lstat(MarkerName)
	wt.Reqf(e == nil && regular(info) && info.Size() > 0 && info.Size() <= maxMarker, "cache ownership marker is missing or not a bounded regular file")
	f := wt.Must(openRegular(res.root, MarkerName))
	defer f.Close()
	opened, e := f.Stat()
	wt.Reqf(e == nil && regular(opened) && os.SameFile(info, opened), "cache marker changed while opening")
	data, e := io.ReadAll(io.LimitReader(f, maxMarker+1))
	wt.Reqf(e == nil && len(data) <= maxMarker, "cache marker is unreadable or exceeds its bound")
	meta, extra, dec := manifest{}, any(nil), json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	wt.Chk(dec.Decode(&meta))
	wt.Reqf(errors.Is(dec.Decode(&extra), io.EOF), "cache marker contains trailing data")
	rec := File{MarkerName, int64(len(data)), wt.SHA256Hex(data), uint32(opened.Mode())}
	marker := fileState{rec, verifyFile(res.root, rec, opened)}
	_, id := dirInfo(res.root)
	_, tsErr := time.Parse(time.RFC3339Nano, meta.CreatedAt)
	wt.Reqf(meta.SchemaVersion == 1 && meta.Product == product && meta.Sealed && meta.Nonce == nonce && meta.Directory == res.entry.Directory && meta.DirectoryIdentity == id && tsErr == nil && len(meta.Files) <= len(artifactNames), "cache marker is unsealed, copied or does not match this program/directory")
	seen, total := map[string]bool{}, int64(0)
	for _, r := range meta.Files {
		wt.Reqf(artifactNames[r.Name] && !seen[r.Name] && r.Size >= 0 && r.Size <= maxFileBytes && validHex(r.SHA256, sha256.Size), "cache inventory contains an invalid or repeated artifact")
		seen[r.Name], total = true, total+r.Size
		wt.Reqf(total <= maxTotalBytes, "cache inventory exceeds its byte bound")
		res.files = append(res.files, fileState{r, verifyFile(res.root, r, nil)})
	}
	exactNames(res.root, meta.Files)
	sameDir(n.base, name, res.info)
	res.entry.Owned, res.entry.Files, res.entry.CreatedAt, res.marker = true, meta.Files, meta.CreatedAt, marker
	return res, nil
}
func List() (result []Entry, err error) {
	result = []Entry{}
	defer wt.Catch(&err)
	n, e := openNamespace(false)
	wt.StopIf(errors.Is(e, fs.ErrNotExist))
	wt.Chk(e)
	defer n.close()
	entries := namesIn(n.base, maxEntries)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	for _, e := range entries {
		v, err := inspect(n, e.Name())
		wt.DoIf(err != nil, func() { v.entry.Reason = err.Error() })
		wt.DoIf(err == nil, func() { v.root.Close() })
		result = append(result, v.entry)
	}
	return result, nil
}
func Remove(directory string) (err error) {
	defer wt.Catch(&err)
	wt.Reqf(filepath.IsAbs(directory) && filepath.Clean(directory) == directory, "cache removal requires one absolute managed artifact directory")
	n := wt.Must(openNamespace(false))
	defer n.close()
	wt.Reqf(filepath.Dir(directory) == n.directory, "refusing to remove a directory outside the default program cache")
	name := filepath.Base(directory)
	v := wt.Must(inspect(n, name))
	defer v.root.Close()
	checkPlace := func() { n.check(); sameDir(n.base, name, v.info) }
	for _, st := range append(v.files, v.marker) {
		checkPlace()
		verifyFile(v.root, st.record, st.info)
		wt.Chk(v.root.Remove(st.record.Name))
	}
	checkPlace()
	wt.Reqf(len(namesIn(v.root, len(artifactNames)+1)) == 0, "cache directory changed during removal; unlisted entries were preserved")
	wt.Chk(v.root.Close())
	checkPlace()
	return n.base.Remove(name)
}
