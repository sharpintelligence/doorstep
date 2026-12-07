package store_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestTransientOpenError(t *testing.T) {
	t.Parallel()

	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "connection refused", err: fmt.Errorf("connect to database: %w", refused), want: true},
		{name: "no route", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, want: true},
		{name: "dns", err: &net.DNSError{Err: "no such host", Name: "doorstep-db", IsNotFound: true}, want: true},
		{name: "timeout", err: fmt.Errorf("connect to database: %w", context.DeadlineExceeded), want: true},
		{name: "starting up", err: &pgconn.PgError{Code: "57P03"}, want: true},
		{name: "connection failure", err: &pgconn.PgError{Code: "08006"}, want: true},
		{name: "connection exception", err: &pgconn.PgError{Code: "08000"}, want: true},
		{name: "unable to connect", err: &pgconn.PgError{Code: "08001"}, want: true},
		{name: "connection does not exist", err: &pgconn.PgError{Code: "08003"}, want: true},
		{name: "too many connections", err: &pgconn.PgError{Code: "53300"}, want: true},
		{name: "protocol violation", err: &pgconn.PgError{Code: "08P01"}, want: false},
		{name: "connection rejected", err: &pgconn.PgError{Code: "08004"}, want: false},
		{name: "bad password", err: &pgconn.PgError{Code: "28P01"}, want: false},
		{name: "bad authorization", err: &pgconn.PgError{Code: "28000"}, want: false},
		{name: "unknown database", err: fmt.Errorf("connect to database: %w", &pgconn.PgError{Code: "3D000"}), want: false},
		{name: "invalid URL", err: store.ErrInvalidDatabaseURL, want: false},
		{name: "canceled", err: context.Canceled, want: false},
		{name: "tls remote alert", err: fmt.Errorf("connect to database: %w", &net.OpError{Op: "remote error", Err: tls.AlertError(116)}), want: false},
		{name: "tls local alert", err: &net.OpError{Op: "local error", Err: tls.AlertError(42)}, want: false},
		{name: "read reset", err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, want: true},
		{name: "other", err: errors.New("unexpected"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := store.TransientOpenError(tt.err); got != tt.want {
				t.Errorf("TransientOpenError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

type waitFixture struct {
	clock  *clocktest.Clock
	sleeps []time.Duration
	logs   bytes.Buffer
}

func newWaitFixture() *waitFixture {
	return &waitFixture{clock: clocktest.New(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))}
}

func (f *waitFixture) wait() store.Wait {
	return store.Wait{
		Logger: slog.New(slog.NewTextHandler(&f.logs, nil)),
		Now:    f.clock.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			f.sleeps = append(f.sleeps, d)
			f.clock.Advance(d)
			return nil
		},
	}
}

func failing(errs ...error) (func(context.Context) (*store.Store, error), *int) {
	attempts := 0
	return func(context.Context) (*store.Store, error) {
		attempts++
		if attempts <= len(errs) {
			return nil, errs[attempts-1]
		}
		return nil, nil
	}, &attempts
}

func TestOpenWaitingRetriesTransientErrors(t *testing.T) {
	t.Parallel()

	f := newWaitFixture()
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	open, attempts := failing(refused, &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}, refused)
	if _, err := store.OpenWith(t.Context(), f.wait(), open); err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	if *attempts != 4 {
		t.Errorf("attempts = %d, want 4", *attempts)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if fmt.Sprint(f.sleeps) != fmt.Sprint(want) {
		t.Errorf("sleeps = %v, want %v", f.sleeps, want)
	}
	logs := f.logs.String()
	for _, s := range []string{"level=INFO", `msg="waiting for database"`, "attempt=1", "attempt=3", "retry_in=500ms", "connection refused", "starting up"} {
		if !strings.Contains(logs, s) {
			t.Errorf("logs missing %q:\n%s", s, logs)
		}
	}
}

func TestOpenWaitingGivesUpAfterTimeout(t *testing.T) {
	t.Parallel()

	f := newWaitFixture()
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	open := func(context.Context) (*store.Store, error) { return nil, refused }
	_, err := store.OpenWith(t.Context(), f.wait(), open)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("error = %v, want connection refused", err)
	}
	if !strings.Contains(err.Error(), "gave up after 16 attempts over 1m0s") {
		t.Errorf("error = %q, want the attempts and wait", err)
	}
	var total time.Duration
	for _, d := range f.sleeps {
		if d > 5*time.Second {
			t.Errorf("sleep %s exceeds the 5s cap", d)
		}
		total += d
	}
	if total != store.DefaultOpenWait {
		t.Errorf("total wait = %s, want %s", total, store.DefaultOpenWait)
	}
}

func TestOpenWaitingFailsAtOnceOnPermanentErrors(t *testing.T) {
	t.Parallel()

	for name, err := range map[string]error{
		"bad password":     &pgconn.PgError{Code: "28P01"},
		"unknown database": &pgconn.PgError{Code: "3D000"},
		"invalid URL":      store.ErrInvalidDatabaseURL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWaitFixture()
			open, attempts := failing(err)
			if _, got := store.OpenWith(t.Context(), f.wait(), open); !errors.Is(got, err) {
				t.Fatalf("error = %v, want %v", got, err)
			}
			if *attempts != 1 || len(f.sleeps) != 0 {
				t.Errorf("attempts = %d, sleeps = %v; want one attempt and no wait", *attempts, f.sleeps)
			}
		})
	}
}

func TestOpenWaitingStopsWhenCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	open := func(context.Context) (*store.Store, error) {
		time.AfterFunc(10*time.Millisecond, cancel)
		return nil, context.DeadlineExceeded
	}
	start := time.Now()
	_, err := store.OpenWith(ctx, store.Wait{}, open)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed >= 400*time.Millisecond {
		t.Errorf("returned after %s, want promptly after cancel", elapsed)
	}
}

func TestOpenWaitingAgainstPostgres(t *testing.T) {
	t.Parallel()

	base, err := url.Parse(storetest.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	badPassword := *base
	badPassword.User = url.UserPassword(base.User.Username(), "not-the-password")
	unknownDatabase := *base
	unknownDatabase.Path = "/doorstep_no_such_database"

	tests := []struct {
		name string
		url  string
		code string
	}{
		{name: "bad password", url: badPassword.String(), code: "28P01"},
		{name: "unknown database", url: unknownDatabase.String(), code: "3D000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newWaitFixture()
			st, err := store.OpenWaiting(t.Context(), tt.url, f.wait())
			if err == nil {
				st.Close()
				t.Fatal("OpenWaiting succeeded")
			}
			pgErr, ok := errors.AsType[*pgconn.PgError](err)
			if !ok || pgErr.Code != tt.code {
				t.Fatalf("error = %v, want SQLSTATE %s", err, tt.code)
			}
			if len(f.sleeps) != 0 {
				t.Errorf("waited %v before failing", f.sleeps)
			}
		})
	}

	t.Run("reachable", func(t *testing.T) {
		t.Parallel()
		st, err := store.OpenWaiting(t.Context(), base.String(), newWaitFixture().wait())
		if err != nil {
			t.Fatalf("OpenWaiting: %v", err)
		}
		st.Close()
	})
}

func TestOpenWaitingUnreachable(t *testing.T) {
	t.Parallel()

	f := newWaitFixture()
	w := f.wait()
	w.Timeout = 3 * time.Second
	_, err := store.OpenWaiting(t.Context(), "postgres://doorstep@127.0.0.1:1/doorstep?connect_timeout=1&sslmode=disable", w)
	if err == nil || !strings.Contains(err.Error(), "gave up after 4 attempts") {
		t.Fatalf("error = %v, want to give up after 4 attempts", err)
	}
}
