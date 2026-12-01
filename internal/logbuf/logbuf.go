// Package logbuf keeps the server's most recent log records in memory so
// they can be read over the API and MCP, without kubectl or pods/log RBAC.
package logbuf

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Entry is one log record.
type Entry struct {
	Seq   uint64            `json:"seq"`
	Time  time.Time         `json:"time"`
	Level string            `json:"level"`
	Msg   string            `json:"msg"`
	Attrs map[string]string `json:"attrs,omitempty"`
}

// Buffer is a fixed-size ring of log entries. Safe for concurrent use.
type Buffer struct {
	mu   sync.RWMutex
	ring []Entry
	next int
	full bool
	seq  uint64
}

// New returns a buffer holding the last size entries.
func New(size int) *Buffer {
	if size <= 0 {
		size = 2000
	}
	return &Buffer{ring: make([]Entry, size)}
}

// Add appends an entry, evicting the oldest when full.
func (b *Buffer) Add(e Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	e.Seq = b.seq
	b.ring[b.next] = e
	b.next = (b.next + 1) % len(b.ring)
	if b.next == 0 {
		b.full = true
	}
}

// Filter selects entries. Zero values mean "no constraint".
type Filter struct {
	Since    time.Time
	MinLevel slog.Level
	Text     string // case-insensitive, over message and attributes
	Attrs    map[string]string
	AfterSeq uint64
	Limit    int // newest N (default 200)
}

func (e Entry) matches(f Filter) bool {
	if !f.Since.IsZero() && e.Time.Before(f.Since) {
		return false
	}
	if e.Seq <= f.AfterSeq {
		return false
	}
	var lvl slog.Level
	if lvl.UnmarshalText([]byte(e.Level)) == nil && lvl < f.MinLevel {
		return false
	}
	for k, v := range f.Attrs {
		if !strings.EqualFold(e.Attrs[k], v) {
			return false
		}
	}
	if f.Text != "" {
		hay := strings.ToLower(e.String())
		if !strings.Contains(hay, strings.ToLower(f.Text)) {
			return false
		}
	}
	return true
}

// Query returns matching entries, oldest first (like a log file), keeping
// the newest Limit.
func (b *Buffer) Query(f Filter) []Entry {
	if f.Limit <= 0 {
		f.Limit = 200
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	n := b.next
	if b.full {
		n = len(b.ring)
	}
	var out []Entry
	// walk newest -> oldest
	for i := 0; i < n && len(out) < f.Limit; i++ {
		idx := (b.next - 1 - i + len(b.ring)) % len(b.ring)
		if e := b.ring[idx]; e.matches(f) {
			out = append(out, e)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if out == nil {
		out = []Entry{}
	}
	return out
}

// Counts returns how many buffered entries exist per level.
func (b *Buffer) Counts() map[string]int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := map[string]int{}
	n := b.next
	if b.full {
		n = len(b.ring)
	}
	for i := 0; i < n; i++ {
		out[b.ring[i].Level]++
	}
	return out
}

// String renders an entry as one logfmt-style line.
func (e Entry) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %-5s %s", e.Time.UTC().Format(time.RFC3339), e.Level, e.Msg)
	for _, k := range sortedKeys(e.Attrs) {
		v := e.Attrs[k]
		if strings.ContainsAny(v, " \"=") {
			v = fmt.Sprintf("%q", v)
		}
		fmt.Fprintf(&sb, " %s=%s", k, v)
	}
	return sb.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// small maps: insertion sort keeps this dependency-free and simple
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// Handler is a slog.Handler that records into a Buffer and forwards to an
// inner handler (stderr), so logs still reach kubectl logs as before.
type Handler struct {
	inner  slog.Handler
	buf    *Buffer
	attrs  []slog.Attr
	groups []string
}

// NewHandler tees records from inner into buf.
func NewHandler(inner slog.Handler, buf *Buffer) *Handler {
	return &Handler{inner: inner, buf: buf}
}

// Enabled implements slog.Handler. The buffer captures whatever the inner
// handler would emit, so --log-level applies to both.
func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) prefix() string {
	if len(h.groups) == 0 {
		return ""
	}
	return strings.Join(h.groups, ".") + "."
}

func addAttr(m map[string]string, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			addAttr(m, p, g)
		}
		return
	}
	v := a.Value.String()
	if len(v) > 2000 {
		v = v[:2000] + "…"
	}
	m[prefix+a.Key] = v
}

// Handle implements slog.Handler.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	attrs := map[string]string{}
	for _, a := range h.attrs {
		addAttr(attrs, "", a) // WithAttrs keys already carry their group prefix
	}
	p := h.prefix()
	r.Attrs(func(a slog.Attr) bool {
		addAttr(attrs, p, a)
		return true
	})
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	h.buf.Add(Entry{Time: t.UTC(), Level: r.Level.String(), Msg: r.Message, Attrs: attrs})
	return h.inner.Handle(ctx, r)
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	p := h.prefix()
	cp := *h
	cp.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, a := range as {
		a.Key = p + a.Key
		cp.attrs = append(cp.attrs, a)
	}
	cp.inner = h.inner.WithAttrs(as)
	return &cp
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	cp := *h
	cp.groups = append(append([]string(nil), h.groups...), name)
	cp.inner = h.inner.WithGroup(name)
	return &cp
}
