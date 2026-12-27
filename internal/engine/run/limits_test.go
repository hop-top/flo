package run_test

import (
	"sync"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/core/coretest"
	"hop.top/flo/internal/engine/run"
)

// limited is a test engine whose runs have limits.
func limited(t *testing.T, l core.RunLimits) *h {
	t.Helper()
	h := newH(t)
	svc := h.fx.Services()
	svc.Runner = ctxRunner{h.fx.Runner}
	h.ex = run.New(svc, run.Config{CancelPoll: -1, Limits: func(core.TenantID) (core.RunLimits, error) { return l, nil }})
	h.ex.Register(h.fx.Worker)
	return h
}

func failing(core.Invocation) (core.Result, error) {
	err := core.New(core.CodeProviderRateLimited, "busy").WithDetail("retry_after_ms", (48 * time.Hour).Milliseconds())
	return core.Result{Outcome: core.OutcomeFailed, Effect: core.EffectNone, Err: err}, nil
}

// Attempts and the wait between them are held to the run's limits, a wait the
// action asked for included.
func TestRetryLimits(t *testing.T) {
	h := limited(t, core.RunLimits{MaxAttempts: 3, MaxBackoff: time.Minute, YieldRetries: true})
	h.fx.Runner.ForNode(h.reads("t/read@1"), failing)
	id := h.do("flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: t/read@1\n    retry: { max_attempts: 1000000, backoff: 24h }\n", nil)
	for range 5 {
		rec := h.steps(id)["a"]
		if rec.Status != core.StepWaiting {
			break
		}
		if wait := rec.RetryAt.Sub(h.fx.Clock.Now()); wait != time.Minute {
			t.Fatalf("waits %s, want the limit of 1m", wait)
		}
		h.fx.Clock.Advance(time.Minute)
		h.drain()
	}
	if got := h.run(id); got.Status != core.RunFailed {
		t.Fatalf("run = %s", got.Status)
	}
	if n := len(h.steps(id)["a"].Attempts); n != 3 {
		t.Fatalf("%d attempts, want the limit of 3", n)
	}
}

// One attempt never runs longer than the run's limit.
func TestStepTimeoutLimit(t *testing.T) {
	h := limited(t, core.RunLimits{MaxStepTimeout: time.Second})
	h.fx.Runner.ForNode(h.reads("t/read@1"), func(inv core.Invocation) (core.Result, error) {
		if inv.Timeout != time.Second {
			t.Errorf("timeout = %s, want the limit of 1s", inv.Timeout)
		}
		return core.Result{Outcome: core.OutcomeOK, Effect: core.EffectDone, Output: map[string]any{}}, nil
	})
	id := h.do("flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: t/read@1\n    timeout: 1h\n", nil)
	if got := h.run(id); got.Status != core.RunSucceeded {
		t.Fatalf("run = %s %+v", got.Status, got.Failure)
	}
}

// Every turn of a run that ended frees its slot, also one that comes after the
// turn that ended it stopped short.
func TestAdvanceOfAFinishedRunReleasesItsGroup(t *testing.T) {
	h := newH(t)
	h.reads("t/read@1")
	name := h.flow("flow: f\nversion: 1.0.0\nconcurrency: { max: 1 }\nsteps:\n  - id: a\n    uses: t/read@1\n")
	first, second := h.start(name, nil), h.start(name, nil)
	if _, err := h.fx.DB.State.FinishRun(h.ctx, core.DefaultTenant, first, core.RunFinish{Status: core.RunSucceeded}); err != nil {
		t.Fatal(err)
	}
	if h.run(second).Admitted {
		t.Fatal("the second run was admitted before any release")
	}
	if err := h.ex.Advance(h.ctx, core.DefaultTenant, first); err != nil {
		t.Fatal(err)
	}
	if !h.run(second).Admitted {
		t.Fatal("the queued run is stranded")
	}
}

// A retry that falls due while the turn still runs goes on from its record:
// the attempts made are counted, not started over.
func TestRetryDueWithinTheTurn(t *testing.T) {
	h := limited(t, core.RunLimits{MaxAttempts: 3, YieldRetries: true})
	h.fx.Runner.ForStep("a", coretest.Fail(core.CodeProviderRateLimited, "busy", core.EffectNone), coretest.OK("done"))
	h.fx.Runner.ForNode(h.reads("t/slow@1"), func(core.Invocation) (core.Result, error) {
		for end := time.Now().Add(5 * time.Second); h.steps(h.lastRun())["a"].Status != core.StepWaiting && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		h.fx.Clock.Advance(time.Hour)
		return coretest.OK("done"), nil
	})
	h.reads("t/read@1")
	id := h.start(h.flow("flow: f\nversion: 1.0.0\nsteps:\n"+
		"  - id: a\n    uses: t/read@1\n    retry: { max_attempts: 3, backoff: 30s }\n"+
		"  - id: b\n    uses: t/slow@1\n"), nil)
	h.setLast(id)
	h.drain()
	if got := h.run(id); got.Status != core.RunSucceeded {
		t.Fatalf("run = %s %+v", got.Status, got.Failure)
	}
	all, err := h.fx.DB.Runs.ListSteps(h.ctx, core.DefaultTenant, id)
	if err != nil || len(all) != 2 {
		t.Fatalf("%d step records, %v", len(all), err)
	}
	if n := len(h.steps(id)["a"].Attempts); n != 2 {
		t.Fatalf("%d attempts, want 2", n)
	}
}

// A step whose code panics fails; the engine goes on.
func TestPanickingStepFails(t *testing.T) {
	h := newH(t)
	svc := h.fx.Services()
	svc.Runner = h.fx.Runner // on the step's own goroutine
	h.ex = run.New(svc, run.Config{CancelPoll: -1})
	h.ex.Register(h.fx.Worker)
	h.fx.Runner.ForNode(h.reads("t/boom@1"), func(core.Invocation) (core.Result, error) { panic("boom") })
	id := h.do("flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: t/boom@1\n  - id: each\n    uses: t/boom@1\n    for_each: '{{ [1] }}'\n", nil)
	h.wantRun(id, core.RunFailed, core.CodeRunFailed)
	for _, rec := range []core.StepRun{h.steps(id)["a"], h.elements(id, "each")[0]} {
		if rec.Status != core.StepFailed || rec.Failure.Code != core.CodeInternal {
			t.Errorf("step %s = %s %+v", rec.StepID, rec.Status, rec.Failure)
		}
	}
}

// Elements wait each for their own time: the step going on for one does not
// send another early.
func TestElementRetryNotYetDue(t *testing.T) {
	h := limited(t, core.RunLimits{MaxAttempts: 3, YieldRetries: true})
	calls := map[int]int{}
	var mu sync.Mutex
	h.fx.Runner.ForNode(h.reads("t/read@1"), func(inv core.Invocation) (core.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		i := *inv.Index
		if calls[i]++; calls[i] > 1 {
			return coretest.OK("done"), nil
		}
		wait := []time.Duration{10 * time.Minute, time.Hour}[i]
		err := core.New(core.CodeProviderRateLimited, "busy").WithDetail("retry_after_ms", wait.Milliseconds())
		return core.Result{Outcome: core.OutcomeFailed, Effect: core.EffectNone, Err: err}, nil
	})
	id := h.do("flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: t/read@1\n    for_each: '{{ [1, 2] }}'\n    retry: { max_attempts: 3 }\n", nil)
	h.fx.Clock.Advance(10 * time.Minute)
	h.drain()
	if calls[0] != 2 || calls[1] != 1 {
		t.Fatalf("calls = %v, want the first element alone sent again", calls)
	}
	h.fx.Clock.Advance(time.Hour)
	h.drain()
	h.wantRun(id, core.RunSucceeded, "")
	if calls[1] != 2 {
		t.Errorf("calls = %v", calls)
	}
}
