package clocktest_test

import (
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
)

var start = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func TestClockHoldsTimeUntilAdvancedOrSet(t *testing.T) {
	t.Parallel()
	c := clocktest.New(start)
	if got := c.Now(); !got.Equal(start) {
		t.Fatalf("Now() = %v, want %v", got, start)
	}
	if got := c.Now(); !got.Equal(start) {
		t.Fatalf("second Now() = %v, want %v", got, start)
	}
	c.Advance(time.Hour)
	if got, want := c.Now(), start.Add(time.Hour); !got.Equal(want) {
		t.Fatalf("after Advance, Now() = %v, want %v", got, want)
	}
	c.Set(start)
	if got := c.Now(); !got.Equal(start) {
		t.Fatalf("after Set, Now() = %v, want %v", got, start)
	}
}

func TestTickingClockAdvancesOnEveryRead(t *testing.T) {
	t.Parallel()
	c := clocktest.NewTicking(start, time.Second)
	for i := 1; i <= 3; i++ {
		if got, want := c.Now(), start.Add(time.Duration(i)*time.Second); !got.Equal(want) {
			t.Fatalf("read %d = %v, want %v", i, got, want)
		}
	}
}
