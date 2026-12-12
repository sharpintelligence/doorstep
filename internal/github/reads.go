package github

import (
	"bytes"
	"container/list"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
)

const (
	maxStoredBody    = 1 << 20
	maxConditional   = 16 << 20
	maxSharedPerTurn = 16 << 20
)

type readKey struct {
	scope  tokenScope
	url    string
	accept string
}

type repoKey struct {
	installationID int64
	repository     string
}

func (s tokenScope) repo() repoKey {
	return repoKey{installationID: s.installationID, repository: strings.ToLower(s.repository)}
}

type storedResponse struct {
	header http.Header
	body   []byte
}

func (r storedResponse) response(req *http.Request) *http.Response {
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        r.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(r.body)),
		ContentLength: int64(len(r.body)),
		Request:       req,
	}
}

type joinedBody struct {
	io.Reader
	io.Closer
}

func keep(resp *http.Response) (storedResponse, *http.Response, bool) {
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxStoredBody {
		return storedResponse{}, resp, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStoredBody+1))
	if err != nil || len(body) > maxStoredBody {
		resp.Body = joinedBody{Reader: io.MultiReader(bytes.NewReader(body), resp.Body), Closer: resp.Body}
		return storedResponse{}, resp, false
	}
	_ = resp.Body.Close()
	stored := storedResponse{header: resp.Header.Clone(), body: body}
	return stored, stored.response(resp.Request), true
}

func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxStoredBody))
	_ = resp.Body.Close()
}

type validated struct {
	key    readKey
	etag   string
	stored storedResponse
}

type conditionalCache struct {
	mu      sync.Mutex
	order   list.List
	entries map[readKey]*list.Element
	bytes   int
}

func (c *conditionalCache) get(key readKey) (validated, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return validated{}, false
	}
	c.order.MoveToFront(e)
	return e.Value.(validated), true
}

func (c *conditionalCache) put(key readKey, etag string, stored storedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[readKey]*list.Element{}
	}
	c.removeLocked(key)
	c.entries[key] = c.order.PushFront(validated{key: key, etag: etag, stored: stored})
	c.bytes += len(stored.body)
	for c.bytes > maxConditional {
		c.removeLocked(c.order.Back().Value.(validated).key)
	}
}

func (c *conditionalCache) drop(key readKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
}

func (c *conditionalCache) removeLocked(key readKey) {
	e, ok := c.entries[key]
	if !ok {
		return
	}
	c.order.Remove(e)
	delete(c.entries, key)
	c.bytes -= len(e.Value.(validated).stored.body)
}

type writeGenerations struct {
	mu sync.Mutex
	n  map[repoKey]uint64
}

func (g *writeGenerations) current(key repoKey) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n[key]
}

func (g *writeGenerations) bump(key repoKey) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n == nil {
		g.n = map[repoKey]uint64{}
	}
	g.n[key]++
}

type sharedReadsKey struct{}

type sharedRead struct {
	generation uint64
	stored     storedResponse
}

type sharedReads struct {
	mu      sync.Mutex
	entries map[readKey]sharedRead
	bytes   int
}

func ShareReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedReadsKey{}, &sharedReads{entries: map[readKey]sharedRead{}})
}

func FreshReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedReadsKey{}, (*sharedReads)(nil))
}

func sharedReadsFrom(ctx context.Context) *sharedReads {
	shared, _ := ctx.Value(sharedReadsKey{}).(*sharedReads)
	return shared
}

func (s *sharedReads) get(key readKey, generation uint64) (storedResponse, bool) {
	if s == nil {
		return storedResponse{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	read, ok := s.entries[key]
	if !ok || read.generation != generation {
		return storedResponse{}, false
	}
	return read.stored, true
}

func (s *sharedReads) put(key readKey, generation uint64, stored storedResponse) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, ok := s.entries[key]; ok {
		s.bytes -= len(previous.stored.body)
	}
	if s.bytes+len(stored.body) > maxSharedPerTurn {
		delete(s.entries, key)
		return
	}
	s.entries[key] = sharedRead{generation: generation, stored: stored}
	s.bytes += len(stored.body)
}

func (t *installationTransport) read(req *http.Request) (*http.Response, error) {
	key := readKey{scope: t.scope, url: req.URL.String(), accept: req.Header.Get("Accept")}
	shared := sharedReadsFrom(req.Context())
	generation := t.app.writes.current(t.scope.repo())
	if stored, ok := shared.get(key, generation); ok {
		return stored.response(req), nil
	}
	resp, stored, err := t.conditional(req, key)
	if err != nil {
		return nil, err
	}
	if stored != nil {
		shared.put(key, generation, *stored)
	}
	return resp, nil
}

func (t *installationTransport) conditional(req *http.Request, key readKey) (*http.Response, *storedResponse, error) {
	cached, ok := t.app.conditional.get(key)
	etag := ""
	if ok && req.Header.Get("If-None-Match") == "" {
		etag = cached.etag
	}
	resp, err := t.send(req, etag)
	if err != nil {
		return nil, nil, err
	}
	if etag != "" && resp.StatusCode == http.StatusNotModified {
		discard(resp)
		return cached.stored.response(req), &cached.stored, nil
	}
	stored, resp, kept := keep(resp)
	if !kept {
		return resp, nil, nil
	}
	if tag := resp.Header.Get("ETag"); tag != "" {
		t.app.conditional.put(key, tag, stored)
	} else {
		t.app.conditional.drop(key)
	}
	return resp, &stored, nil
}
