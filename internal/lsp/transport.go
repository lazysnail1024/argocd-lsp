package lsp

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lazysnail1024/argocd-lsp/internal/analysis"
	"github.com/lazysnail1024/argocd-lsp/internal/workspace"
	wt "github.com/lazysnail1024/argocd-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func (e *rpcErr) Error() string {
	if e.msg != "" {
		return e.msg
	}
	if e.refusal != nil {
		return e.refusal.Message
	}
	return fmt.Sprintf("rpc error %d", e.code)
}

func newRPCErr(code int, msg string, ref ...*analysis.Refusal) *rpcErr {
	var r *analysis.Refusal
	if len(ref) > 0 {
		r = ref[0]
	}
	if msg == "" && r != nil {
		msg = r.Message
	}
	return &rpcErr{code: code, msg: msg, refusal: r}
}

func sendOrDone[T any](ch chan<- T, v T, done <-chan struct{}) {
	select {
	case ch <- v:
	case <-done:
	}
}

func diag(uri, code string, sev int, msg string) analysis.Diagnostic {
	return analysis.Diagnostic{URI: uri, Code: code, Source: "argocd-ls", Severity: sev, Message: msg}
}

func canonURI(path string) source.URI                 { return source.URI(workspace.FileURI(path)) }
func sha256Text(text string) string                   { return wt.SHA256Hex([]byte(text)) }
func configFile(root string) string                   { return filepath.Join(root, ".argocd-ls.yaml") }
func stripTarget(t workspace.Target) workspace.Target { t.Complete = false; return t }
func indexScope(root, scope string) index.Scope       { return index.Scope(root + "\x00" + scope) }
func isYAMLPath(p string) bool                        { return strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml") }
func fileOK(f *indexedFile) bool                      { return f != nil && f.err == nil && !f.incomplete && !f.invalidated }

func sortRootsDesc(roots []string) {
	slices.SortFunc(roots, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
}

func optVer(buffers map[string]buffer, uri string) *int {
	b, ok := buffers[uri]
	if !ok {
		return nil
	}
	v := b.version
	return &v
}

func newAnalyzer(schemas *analysis.SchemaCache, reuse ...[]analysis.Document) *analysis.Analyzer {
	a := &analysis.Analyzer{}
	a.SetSchemaCache(schemas)
	for _, docs := range reuse {
		a.ReuseSchemas(docs)
	}
	return a
}

func bufferHash(b buffer) [32]byte {
	if b.hasHash {
		return b.hash
	}
	return sha256.Sum256([]byte(b.snapshot.Text()))
}

func findBufferPath(buffers map[string]buffer, target string) (uri string, b buffer, ok bool) {
	for u, cur := range buffers {
		if cur.path != "" {
			if cur.path == target {
				return u, cur, true
			}
			continue
		}
		if p, e := workspace.PathFromURI(u); e == nil && p == target {
			return u, cur, true
		}
	}
	return "", buffer{}, false
}

func spanFromRange(snap source.Snapshot, r analysis.Range) (source.Span, error) {
	a, e1 := snap.Offset(source.Position{Line: r.Start.Line, UTF16Column: r.Start.Character})
	b, e2 := snap.Offset(source.Position{Line: r.End.Line, UTF16Column: r.End.Character})
	return source.Span{Start: a, End: b}, cmp.Or(e1, e2)
}

func replacementEdit(snap source.Snapshot, span source.Span, text string) analysis.TextEdit {
	a, _ := snap.Position(span.Start)
	b, _ := snap.Position(span.End)
	return analysis.TextEdit{
		Range: analysis.Range{
			Start: analysis.Position{Line: a.Line, Character: a.UTF16Column},
			End:   analysis.Position{Line: b.Line, Character: b.UTF16Column},
		},
		NewText: text,
	}
}

func docChange(uri string, version int, edits ...analysis.TextEdit) textDocumentEdit {
	return textDocumentEdit{
		TextDocument: versionedTextDocumentIdentifier{URI: uri, Version: version},
		Edits:        edits,
	}
}

func parseParams(raw json.RawMessage) (p rpcParams, ok bool) {
	return p, json.Unmarshal(raw, &p) == nil
}

func parseCmd[T any](raw json.RawMessage, names ...string) (cmd string, args []T, ok bool) {
	p, ok := parseParams(raw)
	if !ok || json.Unmarshal(p.Command, &cmd) != nil || !slices.Contains(names, cmd) {
		return "", nil, false
	}
	if len(p.Arguments) > 0 && json.Unmarshal(p.Arguments, &args) != nil {
		return "", nil, false
	}
	return cmd, args, true
}

func queryURI(m message) string {
	p, ok := parseParams(m.Params)
	if !ok {
		return ""
	}
	if m.Method == "codeAction/resolve" {
		return p.Data.URI
	}
	return p.TextDocument.URI
}

func inputTarget(input completed, uri string) workspace.Target {
	for _, sc := range input.scopes {
		if i := slices.IndexFunc(sc.files, func(f workspace.File) bool { return string(f.Snapshot.URI()) == uri }); i >= 0 {
			return stripTarget(sc.files[i].Target)
		}
	}
	return workspace.Target{}
}

func readHeaderLine(reader *bufio.Reader, remaining int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > remaining || (err == bufio.ErrBufferFull && len(line)+len(chunk) >= remaining) {
			return nil, fmt.Errorf("LSP headers too large")
		}
		if err == nil {
			if len(line) == 0 {
				return chunk, nil
			}
			return append(line, chunk...), nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
		line = append(line, chunk...)
	}
}

func readMessage(reader *bufio.Reader) (message, error) {
	var m message
	length, headers := -1, 0
	for {
		line, err := readHeaderLine(reader, 8192-headers)
		if err != nil {
			return m, err
		}
		headers += len(line)
		text := strings.TrimSpace(string(line))
		if text == "" {
			break
		}
		k, v, ok := strings.Cut(text, ":")
		if !ok {
			return m, fmt.Errorf("invalid LSP header")
		}
		if strings.EqualFold(k, "Content-Length") {
			if length >= 0 {
				return m, fmt.Errorf("duplicate Content-Length")
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return m, err
			}
			length = n
		}
	}
	if length < 0 || length > 10<<20 {
		return m, fmt.Errorf("invalid LSP message length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return m, err
	}
	return m, json.Unmarshal(body, &m)
}

// ValidateLoopbackAddr checks that addr names a loopback host:port suitable
// for local-only diagnostic endpoints such as pprof.
func ValidateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid loopback address %q: %w", addr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("pprof address %q must bind to loopback (127.0.0.1, ::1, or localhost)", addr)
	}
	return nil
}

func startPprofServer(addr string, logger *slog.Logger) (*http.Server, string, error) {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return nil, "", err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", fmt.Errorf("listen pprof %q: %w", addr, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	bound := ln.Addr().String()
	logger.Info("pprof diagnostic endpoint started", "addr", bound)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Warn("pprof server stopped with error", "error", err)
		}
	}()
	return srv, bound, nil
}
