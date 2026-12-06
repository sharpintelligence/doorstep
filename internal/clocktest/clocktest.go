package clocktest

import (
	"sync"
	"time"
)

type Clock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func New(start time.Time) *Clock {
	return &Clock{now: start}
}

func NewTicking(start time.Time, step time.Duration) *Clock {
	return &Clock{now: start, step: step}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(c.step)
	return c.now
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}
