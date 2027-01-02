package ratelimit

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/config"
)

// The limiter's implicit invariants. Each comment names the level:
// EXHAUSTIVE (the whole finite domain), PROPERTY (generated inputs:
// evidence, not proof) or a literal case.

var invT0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// The window's edges, as literals: the first Max hits pass, the rest are
// refused up to the last millisecond, and the hit exactly at the reset
// time opens the next window.
func TestInvariantWindowBoundaries(t *testing.T) {
	now := invT0
	m := NewMemory(func() time.Time { return now })
	w := config.RateLimitWindow{Window: time.Minute, Max: 2}
	steps := []struct {
		at        time.Duration
		allowed   bool
		remaining int
		reset     time.Duration // ResetAt, after invT0
	}{
		{0, true, 1, time.Minute},
		{0, true, 0, time.Minute},
		{0, false, 0, time.Minute},
		{time.Minute - time.Millisecond, false, 0, time.Minute},
		{time.Minute, true, 1, 2 * time.Minute}, // exactly at the reset: a new window
		{time.Minute, true, 0, 2 * time.Minute},
		{time.Minute, false, 0, 2 * time.Minute},
		{10 * time.Minute, true, 1, 11 * time.Minute}, // windows start at the first hit, not on a grid
	}
	for i, s := range steps {
		now = invT0.Add(s.at)
		got := m.Hit("auth", "192.0.2.1", w)
		if got.Allowed != s.allowed || got.Remaining != s.remaining || got.Limit != 2 || !got.ResetAt.Equal(invT0.Add(s.reset)) {
			t.Fatalf("hit %d at +%s = %s, want allowed=%v remaining=%d reset=+%s", i, s.at, got, s.allowed, s.remaining, s.reset)
		}
	}
}

// A clock that goes backwards never lets extra requests through: the
// window keeps its count and its reset time.
func TestInvariantClockGoingBackwardsAllowsNothingExtra(t *testing.T) {
	now := invT0
	m := NewMemory(func() time.Time { return now })
	w := config.RateLimitWindow{Window: time.Minute, Max: 1}
	if r := m.Hit("auth", "k", w); !r.Allowed {
		t.Fatal("first hit refused")
	}
	for _, back := range []time.Duration{time.Second, time.Hour, 100 * 365 * 24 * time.Hour} {
		now = invT0.Add(-back)
		if r := m.Hit("auth", "k", w); r.Allowed || r.Remaining != 0 || !r.ResetAt.Equal(invT0.Add(time.Minute)) {
			t.Fatalf("clock back %s: %s", back, r)
		}
	}
	now = invT0.Add(time.Minute)
	if r := m.Hit("auth", "k", w); !r.Allowed {
		t.Fatalf("the window never ended: %s", r)
	}
}

// EXHAUSTIVE (Max −1..4 × 8 hits): exactly the first Max hits of a window
// pass, Remaining counts down to zero and is never negative; a Max of zero
// or less refuses everything.
func TestInvariantExactlyMaxPassPerWindow(t *testing.T) {
	for max := -1; max <= 4; max++ {
		m := NewMemory(func() time.Time { return invT0 })
		w := config.RateLimitWindow{Window: time.Minute, Max: max}
		for hit := 1; hit <= 8; hit++ {
			got := m.Hit("auth", "k", w)
			wantRemaining := max - hit
			if wantRemaining < 0 {
				wantRemaining = 0
			}
			if got.Allowed != (hit <= max) || got.Remaining != wantRemaining || got.Limit != max {
				t.Fatalf("max %d hit %d = %s", max, hit, got)
			}
		}
	}
}

// Counters are per limiter name and per key: neither shares a window with
// another, even when name + key spell the same string.
func TestInvariantCountersAreIndependent(t *testing.T) {
	m := NewMemory(func() time.Time { return invT0 })
	w := config.RateLimitWindow{Window: time.Minute, Max: 1}
	for _, c := range [][2]string{{"auth", "1.2.3.4"}, {"admin", "1.2.3.4"}, {"auth", "1.2.3.5"}, {"a", "uth1.2.3.4"}, {"auth1", ".2.3.4"}, {"", ""}, {"", "auth"}, {"auth", ""}} {
		if r := m.Hit(c[0], c[1], w); !r.Allowed {
			t.Errorf("first hit of (%q, %q) refused: it shares a window", c[0], c[1])
		}
		if r := m.Hit(c[0], c[1], w); r.Allowed {
			t.Errorf("second hit of (%q, %q) allowed", c[0], c[1])
		}
	}
}

// Dropping finished windows never drops a live one: a long window keeps
// its count across the sweeps, and a finished window starts from zero.
func TestInvariantSweepKeepsLiveWindows(t *testing.T) {
	now := invT0
	m := NewMemory(func() time.Time { return now })
	long := config.RateLimitWindow{Window: time.Hour, Max: 1}
	short := config.RateLimitWindow{Window: time.Second, Max: 1}
	m.Hit("long", "k", long)
	for i := 0; i < 50; i++ {
		m.Hit("short", fmt.Sprintf("k%d", i), short)
	}
	for minute := 1; minute < 60; minute++ {
		now = invT0.Add(time.Duration(minute)*time.Minute + time.Second) // a sweep is due each time
		if r := m.Hit("long", "k", long); r.Allowed {
			t.Fatalf("minute %d: the live window lost its count: %s", minute, r)
		}
	}
	for i := 0; i < 50; i++ {
		if r := m.Hit("short", fmt.Sprintf("k%d", i), short); !r.Allowed || r.Remaining != 0 {
			t.Fatalf("finished window k%d: %s", i, r)
		}
	}
}

// PROPERTY (seeded, 20,000 hits, the clock moving forwards and backwards):
// no window lets more than Max through, Allowed is true exactly for a
// window's first Max hits, Remaining is max(0, Max − hits), and with a
// forward clock the reset is in the future and at most one Window away.
// Fixed windows do allow up to 2 × Max inside one Window-long span that
// straddles a reset; they never allow more than that.
func TestInvariantNeverMoreThanMaxPerWindow(t *testing.T) {
	for _, forwardOnly := range []bool{true, false} {
		now := invT0
		m := NewMemory(func() time.Time { return now })
		rng := rand.New(rand.NewPCG(3, 5))
		const max = 3
		w := config.RateLimitWindow{Window: 10 * time.Second, Max: max}
		type windowID struct {
			key   string
			reset time.Time
		}
		hits := map[windowID]int{}
		allowedAt := map[string][]time.Time{}
		for i := 0; i < 20000; i++ {
			step := time.Duration(rng.IntN(1500)) * time.Millisecond
			if !forwardOnly && rng.IntN(10) == 0 {
				step = -time.Duration(rng.IntN(30000)) * time.Millisecond
			}
			now = now.Add(step)
			key := fmt.Sprintf("k%d", rng.IntN(4))
			r := m.Hit("auth", key, w)
			id := windowID{key, r.ResetAt}
			hits[id]++
			n := hits[id]
			if r.Allowed != (n <= max) || r.Remaining != maxInt(0, max-n) || r.Limit != max {
				t.Fatalf("hit %d (number %d of its window) = %s", i, n, r)
			}
			if forwardOnly {
				if until := r.ResetAt.Sub(now); until <= 0 || until > w.Window {
					t.Fatalf("hit %d: the reset is %s away", i, until)
				}
				if r.Allowed {
					allowedAt[key] = append(allowedAt[key], now)
				}
			}
		}
		for key, times := range allowedAt {
			lo := 0
			for hi := range times {
				for times[hi].Sub(times[lo]) >= w.Window {
					lo++
				}
				if hi-lo+1 > 2*max {
					t.Fatalf("%s: %d requests passed within one window length ending %s", key, hi-lo+1, times[hi])
				}
			}
		}
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// Under concurrency the count is exact: of 64 goroutines × 50 hits on one
// key with Max 100, exactly 100 pass.
func TestInvariantConcurrentHitsCountExactly(t *testing.T) {
	m := NewMemory(func() time.Time { return invT0 })
	w := config.RateLimitWindow{Window: time.Minute, Max: 100}
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if m.Hit("auth", "k", w).Allowed {
					allowed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 100 {
		t.Fatalf("%d hits passed, want 100", allowed.Load())
	}
}

// The middleware's headers: RateLimit-Reset and Retry-After are whole
// seconds rounded up (never 0 while the window is open), Remaining counts
// down, and a refused request never reaches the handler.
func TestInvariantMiddlewareHeaders(t *testing.T) {
	now := invT0
	clock := func() time.Time { return now }
	l := &Limiter{Name: "auth", Message: "Too many attempts", Store: NewMemory(clock), Now: clock,
		Window: func() config.RateLimitWindow { return config.RateLimitWindow{Window: time.Minute, Max: 2} }}
	mux := http.NewServeMux()
	handled := 0
	api.NewRouter(mux).Post("/login", func(w http.ResponseWriter, r *http.Request) error {
		handled++
		return api.Send(w, "ok")
	}, l.Middleware())
	steps := []struct {
		at                            time.Duration
		status                        int
		limit, remaining, reset, wait string
	}{
		{0, 200, "2", "1", "60", ""},
		{500 * time.Millisecond, 200, "2", "0", "60", ""},                // 59.5s left rounds up
		{59 * time.Second, 429, "2", "0", "1", "1"},                      // 1s left
		{59*time.Second + 999*time.Millisecond, 429, "2", "0", "1", "1"}, // 1ms left is still 1, not 0
		{time.Minute, 200, "2", "1", "60", ""},                           // the next window
	}
	for i, s := range steps {
		now = invT0.Add(s.at)
		req := httptest.NewRequest("POST", "/login", nil)
		req.RemoteAddr = "192.0.2.1:1"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		h := rec.Header()
		if rec.Code != s.status || h.Get("RateLimit-Limit") != s.limit || h.Get("RateLimit-Remaining") != s.remaining ||
			h.Get("RateLimit-Reset") != s.reset || h.Get("Retry-After") != s.wait {
			t.Fatalf("request %d at +%s = %d %v", i, s.at, rec.Code, h)
		}
	}
	if handled != 3 {
		t.Fatalf("the handler ran %d times, want 3", handled)
	}
}
