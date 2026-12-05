package worktrace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type (
	key     struct{}
	bailErr struct{ err error }
	stopSig struct{}
	Writer  struct {
		mu     sync.Mutex
		Out    io.Writer
		closed bool
	}
	Recorder struct {
		mu                                                                  sync.Mutex
		seq                                                                 uint64
		origin, method                                                      string
		reqID                                                               json.RawMessage
		writer                                                              io.Writer
		admitted, received, started, finished, cancelled, replied, released time.Time
		work                                                                map[string]int64
	}
)

var (
	armed  atomic.Bool
	noop   = func() {}
	common = []string{"readAttempts", "readFiles", "readBytes", "readFailures", "parseCalls", "parseBytes", "projectionCalls", "configDecodes", "schemaLoads", "schemaCompiles", "schemaQueries", "domainPasses", "domainResources", "factsRestored"}
)

func Catch(err *error) {
	if r := recover(); r != nil {
		switch v := r.(type) {
		case bailErr:
			*err = v.err
		case stopSig:
		default:
			panic(r)
		}
	}
}
func CatchStop() {
	if r := recover(); r != nil {
		if _, ok := r.(stopSig); !ok {
			panic(r)
		}
	}
}
func CatchOK(ok *bool) {
	if r := recover(); r != nil {
		if _, is := r.(stopSig); is {
			*ok = false
			return
		}
		panic(r)
	}
}
func Bail(err error)                   { panic(bailErr{err}) }
func Chk(err error)                    { Call1(err != nil, Bail, err) }
func ChkIf(c bool, err error)          { Call1(c && err != nil, Bail, err) }
func Must[T any](v T, err error) T     { Chk(err); return v }
func Reqf(ok bool, f string, a ...any) { DoIf(!ok, func() { Bail(fmt.Errorf(f, a...)) }) }
func StopIf(c bool)                    { DoIf(c, func() { panic(stopSig{}) }) }
func SetStop[T any](d *T, c bool, v T) { DoIf(c, func() { *d = v; panic(stopSig{}) }) }
func SetStop2[A, B any](a *A, b *B, c bool, va A, vb B) {
	DoIf(c, func() { *a, *b = va, vb; panic(stopSig{}) })
}
func ErrStop[T any](v T, err error) T { StopIf(err != nil); return v }
func OkStop[T any](v T, ok bool) T    { StopIf(!ok); return v }
func CloseIf[T interface {
	comparable
	io.Closer
}](c T) {
	var zero T
	DoIf(c != zero, func() { _ = c.Close() })
}
func B2i(c bool) int                 { return Pick(c, 1, 0) }
func SHA256Hex(b []byte) string      { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func Set[T any](dst *T, c bool, v T) { DoIf(c && dst != nil, func() { *dst = v }) }
func Set2[A, B any](a *A, b *B, c bool, va A, vb B) {
	DoIf(c, func() { *a, *b = va, vb })
}
func Set3[A, B, C any](a *A, b *B, c3 *C, c bool, va A, vb B, vc C) {
	DoIf(c, func() { *a, *b, *c3 = va, vb, vc })
}
func SetIf[K comparable, V any](c bool, m map[K]V, k K, v V) { DoIf(c, func() { m[k] = v }) }
func DelIf[K comparable, V any](c bool, m map[K]V, k K)      { DoIf(c, func() { delete(m, k) }) }
func AppendIf[T any](s *[]T, c bool, v ...T)                 { DoIf(c, func() { *s = append(*s, v...) }) }
func IncIf[K comparable](c bool, m map[K]int, k K, d int)    { DoIf(c, func() { m[k] += d }) }
func AddSet[K comparable](m map[K]bool, ks ...K) {
	for _, k := range ks {
		m[k] = true
	}
}
func Each[T any](xs []T, fn func(T)) {
	for _, x := range xs {
		fn(x)
	}
}
func Map[A, B any](xs []A, fn func(A) B) []B {
	out := make([]B, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
}
func Filter[T any](xs []T, fn func(T) bool) (out []T) {
	for _, x := range xs {
		AppendIf(&out, fn(x), x)
	}
	return out
}
func Pick[T any](c bool, a, b T) T {
	if c {
		return a
	}
	return b
}
func DoIf(c bool, fn func()) {
	if c {
		fn()
	}
}
func Call1[A any](c bool, fn func(A), a A) {
	if c {
		fn(a)
	}
}
func Call2[A, B any](c bool, fn func(A, B), a A, b B) {
	if c {
		fn(a, b)
	}
}
func Call3[A, B, C any](c bool, fn func(A, B, C), a A, b B, c3 C) {
	if c {
		fn(a, b, c3)
	}
}
func Call4[A, B, C, D any](c bool, fn func(A, B, C, D), a A, b B, c3 C, d D) {
	if c {
		fn(a, b, c3, d)
	}
}
func PathWithin(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	return w.Out.Write(p)
}
func (w *Writer) Close() { w.mu.Lock(); w.closed = true; w.mu.Unlock() }
func New(ctx context.Context, writer io.Writer, sequence uint64, origin, method string, id json.RawMessage, received time.Time) (context.Context, *Recorder) {
	if writer == nil {
		return ctx, nil
	}
	armed.Store(true)
	Set(&id, len(id) > 128, nil)
	r := &Recorder{seq: sequence, origin: origin, method: method, reqID: append(json.RawMessage(nil), id...), writer: writer, admitted: time.Now(), received: received, work: make(map[string]int64, len(common))}
	Each(common, func(n string) { r.work[n] = 0 })
	return context.WithValue(ctx, key{}, r), r
}
func From(ctx context.Context) *Recorder {
	if !armed.Load() || ctx == nil {
		return nil
	}
	r, _ := ctx.Value(key{}).(*Recorder)
	return r
}
func Carry(recipient, owner context.Context) context.Context {
	if r := From(owner); r != nil {
		return context.WithValue(Pick(recipient == nil, context.Background(), recipient), key{}, r)
	}
	return recipient
}
func Add(ctx context.Context, name string, n int64) {
	if r := From(ctx); r != nil {
		r.mu.Lock()
		r.work[name] += n
		r.mu.Unlock()
	}
}
func Measure(ctx context.Context, count, duration string) func() {
	if From(ctx) == nil {
		return noop
	}
	Add(ctx, count, 1)
	start := time.Now()
	return func() { Add(ctx, duration, time.Since(start).Nanoseconds()) }
}
func Read(ctx context.Context) func(error) {
	if From(ctx) == nil {
		return func(error) {}
	}
	done := Measure(ctx, "readAttempts", "readNs")
	return func(err error) { done(); Call3(err != nil, Add, ctx, "readFailures", int64(1)) }
}
func ReadBytes(ctx context.Context, bytes int, err error) {
	Add(ctx, "readBytes", int64(bytes))
	Call3(err == nil, Add, ctx, "readFiles", int64(1))
}
func Queue(ctx context.Context, elapsed time.Duration) {
	if r := From(ctx); r != nil {
		ns := elapsed.Nanoseconds()
		r.mu.Lock()
		r.work["queueJobs"], r.work["queueWaitNs"], r.work["queueWaitMaxNs"] = r.work["queueJobs"]+1, r.work["queueWaitNs"]+ns, max(r.work["queueWaitMaxNs"], ns)
		r.mu.Unlock()
	}
}
func (r *Recorder) stamp(slot int, once bool, event, status string, withWork bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if slot >= 0 {
		s := []*time.Time{&r.started, &r.finished, &r.cancelled, &r.replied, &r.released}[slot]
		Set(s, !once || s.IsZero(), time.Now())
	}
	if event == "" {
		r.mu.Unlock()
		return
	}
	timing, rec := map[string]int64{}, map[string]any{"schemaVersion": 1, "sequence": r.seq, "origin": r.origin, "event": event}
	SetIf(r.method != "", rec, "method", any(r.method))
	SetIf(len(r.reqID) > 0, rec, "requestId", any(r.reqID))
	SetIf(status != "", rec, "status", any(status))
	for _, s := range []struct {
		n    string
		a, b time.Time
	}{{"ownerWaitNs", r.received, r.admitted}, {"dispatchNs", r.admitted, r.started}, {"serviceNs", r.started, r.finished}, {"admitToReplyNs", r.admitted, r.replied}, {"admitToReleaseNs", r.admitted, r.released}, {"cancelToReplyNs", r.cancelled, r.replied}, {"cancelToReleaseNs", r.cancelled, r.released}, {"deliveryNs", r.finished, r.replied}} {
		SetIf(!s.a.IsZero() && !s.b.IsZero(), timing, s.n, max(int64(0), s.b.Sub(s.a).Nanoseconds()))
	}
	rec["timing"] = timing
	DoIf(withWork, func() { rec["work"] = maps.Clone(r.work) })
	r.mu.Unlock()
	if data, err := json.Marshal(rec); err == nil {
		_, _ = fmt.Fprintf(r.writer, "argocd-work %s\n", data)
	}
}
func (r *Recorder) Start()            { r.stamp(0, false, "started", "", false) }
func (r *Recorder) Finish()           { r.stamp(1, false, "", "", false) }
func (r *Recorder) Cancel()           { r.stamp(2, true, "", "", false) }
func (r *Recorder) Reply(s string)    { r.stamp(3, false, "reply", s, false) }
func (r *Recorder) Release(s string)  { r.stamp(4, false, "worker-released", s, true) }
func (r *Recorder) Complete(s string) { r.stamp(-1, false, "completed", s, true) }
func (r *Recorder) Publish(s string)  { r.stamp(3, false, "publication", s, false) }
