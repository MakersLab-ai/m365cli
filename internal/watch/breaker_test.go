package watch

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestBreakerWaitDoublesCapsAt30mAndJittersWithinBounds(t *testing.T) {
	e := &Engine{Opts: EngineOptions{BackoffBase: 30 * time.Second}.withDefaults()}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		for _, r := range []float64{0, 0.5, 0.999999} {
			e.Rand = func() float64 { return r }
			got := e.breakerWait(i + 1)
			lo := w - w/5
			if got > w || got < lo {
				t.Errorf("failures=%d rand=%v: wait %s outside [%s, %s]", i+1, r, got, lo, w)
			}
		}
	}
	// Real randomness stays in bounds too, and never exceeds the cap.
	e.Rand = nil
	for i := 0; i < 1000; i++ {
		if got := e.breakerWait(50); got > 30*time.Minute || got < 24*time.Minute {
			t.Fatalf("wait %s outside [24m, 30m]", got)
		}
	}
}

// Graph users keep today's behaviour: no breaker, no new state keys.
func TestGraphWithoutBreakerWritesNoBreakerKeys(t *testing.T) {
	h := newHarness(t)
	h.seed("old", 3)
	h.mustPoll()
	h.g.tokenFail = 503
	h.advance(30 * time.Second)
	if err := h.poll(); err == nil {
		t.Fatal("want the 503")
	}
	raw, err := os.ReadFile(h.store.Path(mbx, "inbox"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"backoff_until", "consecutive_failures"} {
		if strings.Contains(string(raw), `"`+k+`"`) {
			t.Errorf("Graph state has %q: %s", k, raw)
		}
	}
	if st := h.state(); st.ErrorClass != "transient" {
		t.Errorf("Graph 503 error_class = %q, want unchanged \"transient\"", st.ErrorClass)
	}
	// The next poll goes out as before (no persisted backoff).
	h.g.tokenFail = 0
	h.advance(30 * time.Second)
	h.mustPoll()
}
