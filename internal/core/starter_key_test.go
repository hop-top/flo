package core_test

import (
	"sync"
	"testing"

	"hop.top/flo/internal/core"
	specrun "hop.top/flo/spec/run"
)

func keyed(payload map[string]any) core.StartRequest {
	r := req(specrun.TriggerManual)
	r.IdemKey, r.StrictKey = "k1", true
	r.Vars = map[string]any{"n": 1}
	r.Trigger.Payload = payload
	return r
}

func TestStrictKeyRefusesOtherInputs(t *testing.T) {
	f, ctx := setup(t, "")
	first, err := f.Starter.Start(ctx, keyed(map[string]any{"lead": "a"}))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*core.StartRequest){
		"payload":  func(r *core.StartRequest) { r.Trigger.Payload = map[string]any{"lead": "b"} },
		"vars":     func(r *core.StartRequest) { r.Vars = map[string]any{"n": 2} },
		"kind":     func(r *core.StartRequest) { r.Trigger.Kind = specrun.TriggerEvent },
		"event id": func(r *core.StartRequest) { r.Trigger.EventID = "e9" },
	} {
		r := keyed(map[string]any{"lead": "a"})
		change(&r)
		if res, err := f.Starter.Start(ctx, r); !core.IsCode(err, core.CodeKeyReused) {
			t.Errorf("%s: res = %+v, err = %v; want idempotency_key_reused", name, res, err)
		}
	}
	// what is left out is not compared
	for name, change := range map[string]func(*core.StartRequest){
		"no vars":    func(r *core.StartRequest) { r.Vars = nil },
		"no payload": func(r *core.StartRequest) { r.Trigger.Payload = nil },
		"no kind":    func(r *core.StartRequest) { r.Trigger.Kind = "" },
		"nothing":    func(r *core.StartRequest) { r.Vars, r.Trigger = nil, core.TriggerInfo{} },
	} {
		r := keyed(map[string]any{"lead": "a"})
		change(&r)
		res, err := f.Starter.Start(ctx, r)
		if err != nil || res.Created || res.Run.ID != first.Run.ID {
			t.Errorf("%s = %+v, %v", name, res, err)
		}
	}
	again, err := f.Starter.Start(ctx, keyed(map[string]any{"lead": "a"}))
	if err != nil || again.Created || again.Run.ID != first.Run.ID {
		t.Fatalf("same inputs = %+v, %v", again, err)
	}
}

// A redelivery after the flow was paused is still answered with its run.
func TestStrictKeyAnswersAfterPause(t *testing.T) {
	f, ctx := setup(t, "")
	first, err := f.Starter.Start(ctx, keyed(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.Flows.SetState(ctx, core.DefaultTenant, "demo", "h1", core.FlowPaused, f.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	again, err := f.Starter.Start(ctx, keyed(nil))
	if err != nil || again.Created || again.Run.ID != first.Run.ID {
		t.Fatalf("retry after pause = %+v, %v", again, err)
	}
	fresh := keyed(nil)
	fresh.IdemKey = "k2"
	if _, err := f.Starter.Start(ctx, fresh); !core.IsCode(err, core.CodeFlowNotActive) {
		t.Fatalf("new key on a paused flow: %v", err)
	}
}

// With a flow that skips overlapping starts, two starts with one key at once
// must both get the one run, never "skipped".
func TestConcurrentStartsSameKey(t *testing.T) {
	for i := range 50 {
		f, ctx := setup(t, "concurrency: { max: 1, on_overlap: skip }")
		var wg sync.WaitGroup
		out := make([]core.StartResult, 4)
		errs := make([]error, 4)
		for n := range out {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out[n], errs[n] = f.Starter.Start(ctx, keyed(nil))
			}()
		}
		wg.Wait()
		created := 0
		for n := range out {
			if errs[n] != nil || out[n].Skipped || out[n].Run.ID != out[0].Run.ID {
				t.Fatalf("round %d: start %d = %+v, %v", i, n, out[n], errs[n])
			}
			if out[n].Created {
				created++
			}
		}
		if created != 1 {
			t.Fatalf("round %d: %d runs created", i, created)
		}
	}
}

// A run stored but never queued (the queue failed after the store) is queued
// by the retry, not left waiting for a restart.
func TestStrictKeyQueuesAStuckRun(t *testing.T) {
	f, ctx := setup(t, "")
	first, err := f.Starter.Start(ctx, keyed(nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range f.Jobs.Pending(core.JobRunAdvance) {
		if err := f.Jobs.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Starter.Start(ctx, keyed(nil)); err != nil {
		t.Fatal(err)
	}
	if jobs := f.Jobs.Pending(core.JobRunAdvance); len(jobs) != 1 || jobs[0].Key != string(first.Run.ID) {
		t.Fatalf("jobs = %+v", jobs)
	}
}

// Vars bound for one version never start another.
func TestStartExpectedVersion(t *testing.T) {
	f, ctx := setup(t, "")
	r := keyed(nil)
	r.Expect = "h0"
	if res, err := f.Starter.Start(ctx, r); !core.IsCode(err, core.CodeFlowVersionConflict) || !core.FailureOf(err).Err().Retryable() {
		t.Fatalf("res = %+v, %v", res, err)
	}
	r.Expect = "h1"
	if res, err := f.Starter.Start(ctx, r); err != nil || !res.Created {
		t.Fatalf("res = %+v, %v", res, err)
	}
}
