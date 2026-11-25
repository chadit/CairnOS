package reliability_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chadit/CairnOS/internal/reliability"
)

const breakerKey = "openai"

// testConfig builds a breaker that opens at a 50% failure rate over 4+
// samples, with a cooldown short enough to keep the suite fast.
func testConfig() reliability.BreakerConfig {
	return reliability.BreakerConfig{
		FailureThreshold: 0.5,
		Window:           time.Second,
		MinRequests:      4,
		Cooldown:         20 * time.Millisecond,
	}
}

// tripBreaker records the given number of failures.
func tripBreaker(breaker *reliability.Breaker, failures int) {
	for range failures {
		breaker.Record(false)
	}
}

func TestBreakerOpensAtThresholdAndFailsFast(t *testing.T) {
	t.Parallel()

	breaker := reliability.NewBreaker(breakerKey, testConfig())

	breaker.Record(true)
	breaker.Record(true)

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("state = %v, want CLOSED before the threshold trips", state)
	}

	tripBreaker(breaker, 2) // 2 failures out of 4 samples hits the 0.5 threshold exactly

	if state := breaker.State(); state != reliability.StateOpen {
		t.Fatalf("state = %v, want OPEN", state)
	}

	_, err := breaker.Allow()
	if !errors.Is(err, reliability.ErrCircuitOpen) {
		t.Fatalf("allow while open = %v, want ErrCircuitOpen", err)
	}
}

func TestBreakerMinRequestsPreventsTrippingOnTinySamples(t *testing.T) {
	t.Parallel()

	breaker := reliability.NewBreaker(breakerKey, testConfig())

	tripBreaker(breaker, 3) // 100% failures, but still below MinRequests of 4

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("state = %v, want CLOSED below MinRequests", state)
	}

	if _, err := breaker.Allow(); err != nil {
		t.Fatalf("allow = %v, want nil", err)
	}
}

func TestBreakerHalfOpenProbeSuccessCloses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		breaker := reliability.NewBreaker(breakerKey, config)

		tripBreaker(breaker, 4)
		time.Sleep(config.Cooldown + time.Millisecond)

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("probe allow = %v, want nil after cooldown", err)
		}

		if state := breaker.State(); state != reliability.StateHalfOpen {
			t.Fatalf("state = %v, want HALF_OPEN", state)
		}

		if _, err := breaker.Allow(); !errors.Is(err, reliability.ErrCircuitOpen) {
			t.Fatalf("second allow during probe = %v, want ErrCircuitOpen", err)
		}

		breaker.Record(true)

		if state := breaker.State(); state != reliability.StateClosed {
			t.Fatalf("state = %v, want CLOSED after probe success", state)
		}

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("allow after close = %v, want nil", err)
		}
	})
}

func TestBreakerHalfOpenProbeFailureReopens(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		breaker := reliability.NewBreaker(breakerKey, config)

		tripBreaker(breaker, 4)
		time.Sleep(config.Cooldown + time.Millisecond)

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("probe allow = %v, want nil after cooldown", err)
		}

		breaker.Record(false)

		if state := breaker.State(); state != reliability.StateOpen {
			t.Fatalf("state = %v, want OPEN after probe failure", state)
		}

		if _, err := breaker.Allow(); !errors.Is(err, reliability.ErrCircuitOpen) {
			t.Fatalf("allow after reopen = %v, want ErrCircuitOpen", err)
		}
	})
}

func TestBreakerWindowExpiresOldFailures(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		config.Window = 20 * time.Millisecond
		breaker := reliability.NewBreaker(breakerKey, config)

		tripBreaker(breaker, 3)
		time.Sleep(config.Window + time.Millisecond)

		breaker.Record(false) // stale failures fell out of the window: 1 sample is below MinRequests

		if state := breaker.State(); state != reliability.StateClosed {
			t.Fatalf("state = %v, want CLOSED once stale failures expire", state)
		}
	})
}

func TestBreakerTransitionCallbackSeesEveryStateChange(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		breaker := reliability.NewBreaker(breakerKey, config)

		var transitions []reliability.State

		breaker.OnTransition(func(key string, to reliability.State) {
			if key != breakerKey {
				t.Errorf("callback key = %q, want %q", key, breakerKey)
			}

			transitions = append(transitions, to)
		})

		tripBreaker(breaker, 4)
		time.Sleep(config.Cooldown + time.Millisecond)

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("probe allow = %v", err)
		}

		breaker.Record(true)

		want := []reliability.State{reliability.StateOpen, reliability.StateHalfOpen, reliability.StateClosed}
		if !slices.Equal(transitions, want) {
			t.Fatalf("transitions = %v, want %v", transitions, want)
		}
	})
}

func TestBreakerSetKeysBreakersIndependently(t *testing.T) {
	t.Parallel()

	set := reliability.NewBreakerSet(testConfig())

	failing := set.Get("flaky_api")
	healthy := set.Get("steady_api")

	tripBreaker(failing, 4)

	if state := failing.State(); state != reliability.StateOpen {
		t.Fatalf("failing breaker state = %v, want OPEN", state)
	}

	if state := healthy.State(); state != reliability.StateClosed {
		t.Fatalf("healthy breaker state = %v, want CLOSED", state)
	}

	if set.Get("flaky_api") != failing {
		t.Fatal("set returned a new breaker for an existing key")
	}
}

func TestBreakerResetForcesClosedAndNotifiesOnce(t *testing.T) {
	t.Parallel()

	breaker := reliability.NewBreaker(breakerKey, testConfig())

	var transitions []reliability.State

	breaker.OnTransition(func(_ string, to reliability.State) {
		transitions = append(transitions, to)
	})

	tripBreaker(breaker, 4)

	if state := breaker.State(); state != reliability.StateOpen {
		t.Fatalf("state after tripping = %v, want OPEN", state)
	}

	breaker.Reset()

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("state after reset = %v, want CLOSED", state)
	}

	// A second reset changes nothing, so the callback must stay quiet:
	// metrics would otherwise count transitions that never happened.
	breaker.Reset()

	want := []reliability.State{reliability.StateOpen, reliability.StateClosed}
	if !slices.Equal(transitions, want) {
		t.Fatalf("transitions = %v, want %v", transitions, want)
	}

	if _, err := breaker.Allow(); err != nil {
		t.Fatalf("allow after reset = %v, want calls admitted", err)
	}
}

func TestBreakerResetClearsWindowSamples(t *testing.T) {
	t.Parallel()

	breaker := reliability.NewBreaker(breakerKey, testConfig())

	// Three failures sit below MinRequests, so the breaker is still
	// CLOSED; a reset must drop them, or the next single failure would
	// trip on stale history.
	tripBreaker(breaker, 3)
	breaker.Reset()

	tripBreaker(breaker, 1)

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("state = %v, want CLOSED: reset should have cleared the rolling window", state)
	}
}

func TestBreakerSetResetAndStates(t *testing.T) {
	t.Parallel()

	set := reliability.NewBreakerSet(testConfig())

	tripBreaker(set.Get("flaky_api"), 4)
	set.Get("steady_api").Record(true)

	states := set.States()
	if states["flaky_api"] != reliability.StateOpen || states["steady_api"] != reliability.StateClosed {
		t.Fatalf("states = %v, want flaky_api OPEN and steady_api CLOSED", states)
	}

	if !set.Reset("flaky_api") {
		t.Fatal("Reset(flaky_api) = false, want true for an existing breaker")
	}

	if state := set.States()["flaky_api"]; state != reliability.StateClosed {
		t.Fatalf("flaky_api after reset = %v, want CLOSED", state)
	}

	if set.Reset("ghost") {
		t.Fatal("Reset(ghost) = true, want false: unknown keys must not mint breakers")
	}

	if _, exists := set.States()["ghost"]; exists {
		t.Fatal("States() lists ghost: Reset must not create breakers")
	}
}

// allowProbe returns the admission of the HALF_OPEN probe a tripped breaker
// lets through once its cooldown has passed. The caller waits out the cooldown
// inside its synctest bubble, so the wait runs on synthetic time.
func allowProbe(t *testing.T, breaker *reliability.Breaker) reliability.Admission {
	t.Helper()

	probe, err := breaker.Allow()
	if err != nil {
		t.Fatalf("probe allow = %v, want nil after cooldown", err)
	}

	return probe
}

// requireFailsFast fails unless the breaker turns the next call away.
func requireFailsFast(t *testing.T, breaker *reliability.Breaker, when string) {
	t.Helper()

	if _, err := breaker.Allow(); !errors.Is(err, reliability.ErrCircuitOpen) {
		t.Fatalf("allow %s = %v, want ErrCircuitOpen", when, err)
	}
}

// TestBreakerReleaseFreesTheHalfOpenProbe covers a probe whose run was
// canceled. Releasing its admission records nothing, so the breaker stays
// HALF_OPEN, and the next call is admitted as the new probe.
func TestBreakerReleaseFreesTheHalfOpenProbe(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		breaker := reliability.NewBreaker(breakerKey, config)

		tripBreaker(breaker, config.MinRequests)
		time.Sleep(config.Cooldown + time.Millisecond)

		breaker.Release(allowProbe(t, breaker))

		if state := breaker.State(); state != reliability.StateHalfOpen {
			t.Fatalf("state after release = %v, want HALF_OPEN", state)
		}

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("allow after release = %v, want the next call admitted as the probe", err)
		}

		requireFailsFast(t, breaker, "during the new probe")
	})
}

// TestBreakerReleaseKeepsAnotherCallsProbe covers releases from calls that do
// not hold the HALF_OPEN slot: one admitted while CLOSED and an older probe
// whose slot a later probe took. Neither frees the slot, so the probe in
// flight stays the only call let through.
func TestBreakerReleaseKeepsAnotherCallsProbe(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		config := testConfig()
		breaker := reliability.NewBreaker(breakerKey, config)

		closedCall, err := breaker.Allow()
		if err != nil {
			t.Fatalf("allow while closed = %v, want nil", err)
		}

		tripBreaker(breaker, config.MinRequests)
		time.Sleep(config.Cooldown + time.Millisecond)

		olderProbe := allowProbe(t, breaker)

		// A failed probe reopens the breaker, and the cooldown after it admits
		// a new probe in the older one's place.
		breaker.Record(false)
		time.Sleep(config.Cooldown + time.Millisecond)

		probe, err := breaker.Allow()
		if err != nil {
			t.Fatalf("second probe allow = %v, want nil after cooldown", err)
		}

		breaker.Release(closedCall)
		requireFailsFast(t, breaker, "after a call admitted while closed was released")

		breaker.Release(olderProbe)
		requireFailsFast(t, breaker, "after an older probe was released")

		breaker.Release(probe)

		if _, err := breaker.Allow(); err != nil {
			t.Fatalf("allow after the probe in flight was released = %v, want nil", err)
		}
	})
}

// TestBreakerReleaseOutsideHalfOpenChangesNothing covers a canceled call in
// the other two states. CLOSED keeps its window, so the next failure still
// trips it, and OPEN keeps failing fast until its cooldown ends.
func TestBreakerReleaseOutsideHalfOpenChangesNothing(t *testing.T) {
	t.Parallel()

	t.Run("closed", func(t *testing.T) {
		t.Parallel()

		breaker := reliability.NewBreaker(breakerKey, testConfig())

		call, err := breaker.Allow()
		if err != nil {
			t.Fatalf("allow while closed = %v, want nil", err)
		}

		tripBreaker(breaker, 3)
		breaker.Release(call)

		if state := breaker.State(); state != reliability.StateClosed {
			t.Fatalf("state after release = %v, want CLOSED", state)
		}

		breaker.Record(false)

		if state := breaker.State(); state != reliability.StateOpen {
			t.Fatalf("state after the fourth failure = %v, want OPEN: the release dropped samples", state)
		}
	})

	t.Run("open", func(t *testing.T) {
		t.Parallel()

		breaker := reliability.NewBreaker(breakerKey, reliability.BreakerConfig{
			FailureThreshold: 0.5, Window: time.Minute, MinRequests: 4, Cooldown: time.Minute,
		})

		call, err := breaker.Allow()
		if err != nil {
			t.Fatalf("allow while closed = %v, want nil", err)
		}

		tripBreaker(breaker, 4)
		breaker.Release(call)

		if state := breaker.State(); state != reliability.StateOpen {
			t.Fatalf("state after release = %v, want OPEN", state)
		}

		requireFailsFast(t, breaker, "after release, before the cooldown ends")
	})
}
