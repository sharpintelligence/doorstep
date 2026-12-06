package logtest

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

type Record struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

type Recorder struct {
	mu      sync.Mutex
	records []Record
}

func New() (*slog.Logger, *Recorder) {
	r := &Recorder{}
	return slog.New(&handler{recorder: r}), r
}

func (r *Recorder) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func (r *Recorder) Find(message string) []Record {
	var found []Record
	for _, rec := range r.Records() {
		if rec.Message == message {
			found = append(found, rec)
		}
	}
	return found
}

func (r *Recorder) add(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
}

type handler struct {
	recorder *Recorder
	attrs    []slog.Attr
	group    string
}

func (h *handler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	for _, a := range h.attrs {
		flatten(attrs, "", a)
	}
	r.Attrs(func(a slog.Attr) bool {
		flatten(attrs, h.group, a)
		return true
	})
	h.recorder.add(Record{Level: r.Level, Message: r.Message, Attrs: attrs})
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = slices.Clone(h.attrs)
	for _, a := range attrs {
		if h.group != "" {
			a.Key = h.group + "." + a.Key
		}
		next.attrs = append(next.attrs, a)
	}
	return &next
}

func (h *handler) WithGroup(name string) slog.Handler {
	next := *h
	next.group = join(h.group, name)
	return &next
}

func flatten(into map[string]string, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	key := join(prefix, a.Key)
	if v.Kind() == slog.KindGroup {
		for _, member := range v.Group() {
			flatten(into, key, member)
		}
		return
	}
	into[key] = v.String()
}

func join(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}
