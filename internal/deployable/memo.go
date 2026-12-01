package deployable

import (
	"context"
	"strings"
	"sync"

	"github.com/sharpintelligence/doorstep/internal/github"
)

type compareKey struct {
	repository string
	base       string
	head       string
}

type memo struct {
	mu      sync.Mutex
	limit   int
	results map[compareKey]github.FileComparison
	compare Compare
}

func Memoize(compare Compare, limit int) Compare {
	m := &memo{limit: max(limit, 1), results: map[compareKey]github.FileComparison{}, compare: compare}
	return m.get
}

func (m *memo) get(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	key := compareKey{strings.ToLower(repository), base, head}
	m.mu.Lock()
	cached, ok := m.results[key]
	m.mu.Unlock()
	if ok {
		return cached, nil
	}
	result, err := m.compare(ctx, repository, base, head)
	if err != nil {
		return result, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.results) >= m.limit {
		clear(m.results)
	}
	m.results[key] = result
	return result, nil
}
