package run

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"hop.top/kit/go/runtime/bus"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/budget"
	"hop.top/flo/spec/cel"
	specrun "hop.top/flo/spec/run"
)

// waitRef is what a parked step waits on: an approval, or an admission
// decision of the governance backend.
type waitRef struct {
	approval core.ApprovalID // set for an approval
	receipt  core.ReceiptID  // set for a deferred admission
	retry    time.Time       // set for a step waiting for its next attempt
}

func (w waitRef) event() string {
	if w.approval != "" {
		return core.WaitingForApproval(w.approval)
	}
	return fmt.Sprintf("flo.admission.%s", w.receipt)
}

// stepResult is how a step (or element) ended. status is terminal, waiting
// (parked) or running (the engine is shutting down: nothing was recorded and
// the run is picked up again).
type stepResult struct {
	status  core.StepStatus
	reason  core.StepReason
	output  any
	failure *core.Failure
	waits   []waitRef
}

type stepDone struct {
	id  string
	res stepResult
}

// turn is one run.advance: the state of the scheduler loop. Its maps belong
// to the loop goroutine; step goroutines get copies and report on done.
type turn struct {
	e     *Executor
	run   core.Run
	p     *plan
	meter *budget.Meter
	state map[string]any

	stopCtx  context.Context
	stop     context.CancelFunc
	stopping atomic.Bool
	sem      chan struct{}
	done     chan stepDone
	wg       sync.WaitGroup

	status   map[string]core.StepStatus
	reason   map[string]core.StepReason
	failure  map[string]*core.Failure
	results  map[string]any
	waits    map[string][]waitRef
	inflight map[string]bool
	probed   map[string]bool

	// recs and elems are the step records found at turn start; read-only
	// after load so goroutines may read them.
	recs  map[string]core.StepRun
	elems map[string]map[int]core.StepRun

	// records and bytes are what the run holds, counted against its limits.
	records atomic.Int64
	bytes   atomic.Int64

	mu  sync.Mutex
	hit *budget.Exceeded
}

func (e *Executor) newTurn(ctx context.Context, run core.Run, p *plan) *turn {
	sctx, stop := context.WithCancel(ctx)
	n := 1
	if p != nil {
		n += len(p.steps)
	}
	parallel := e.cfg.MaxParallel
	if p != nil && p.limits.MaxParallel > 0 {
		parallel = min(parallel, p.limits.MaxParallel)
	}
	var limits specrun.Budget
	if p != nil {
		limits = p.settings.Budget
	}
	return &turn{
		e: e, run: run, p: p, meter: budget.New(e.d.Clock, limits, run.Usage),
		stopCtx: sctx, stop: stop, sem: make(chan struct{}, parallel), done: make(chan stepDone, n),
		status: map[string]core.StepStatus{}, reason: map[string]core.StepReason{}, failure: map[string]*core.Failure{},
		results: map[string]any{}, waits: map[string][]waitRef{}, inflight: map[string]bool{}, probed: map[string]bool{},
		recs: map[string]core.StepRun{}, elems: map[string]map[int]core.StepRun{},
	}
}

func (t *turn) close() { t.stop() }

// load reads the run's step records into the turn: what is terminal stays
// terminal, a parked step stays parked, anything else starts over from its
// record.
func (t *turn) load(ctx context.Context) error {
	steps, err := t.e.d.Runs.ListSteps(ctx, t.run.Tenant, t.run.ID)
	if err != nil {
		return err //nolint:wrapcheck // port error passes through
	}
	staged, err := t.e.d.State.Staged(ctx, t.run.Tenant, t.run.ID)
	if err != nil {
		return err //nolint:wrapcheck // port error passes through
	}
	var bytes, elements int
	if len(staged) > 0 {
		bytes += t.sizeOf(staged)
	}
	if len(t.state) > 0 {
		bytes += t.sizeOf(t.state)
	}
	for _, s := range steps {
		bytes += t.sizeOf(s.Inputs) + t.sizeOf(s.Raw) + t.sizeOf(s.Output)
		if s.Element != nil {
			bytes += t.sizeOf(s.Element.Item)
			elements++
			if t.elems[s.StepID] == nil {
				t.elems[s.StepID] = map[int]core.StepRun{}
			}
			t.elems[s.StepID][s.Element.Index] = s
			continue
		}
		t.recs[s.StepID] = s
		t.status[s.StepID] = s.Status
		t.reason[s.StepID] = s.Reason
		t.failure[s.StepID] = s.Failure
		switch {
		case s.Status == core.StepSucceeded:
			t.results[s.StepID] = s.Output
		case s.Status == core.StepWaiting:
			t.waits[s.StepID] = t.waitsOf(s)
		case !s.Status.Terminal():
			t.status[s.StepID] = core.StepPending
		}
	}
	t.bytes.Store(int64(bytes))
	steps0 := 0
	if t.p != nil {
		steps0 = len(t.p.steps)
	}
	t.records.Store(int64(steps0 + elements))
	return nil
}

// sizeOf is a recorded value against the run's data limit.
func (t *turn) sizeOf(v any) int {
	if v == nil || t.p == nil || t.p.limits.MaxRunBytes <= 0 {
		return 0
	}
	return cel.ValueSize(v, t.p.limits.MaxRunBytes)
}

// hold counts values the run is about to record against its data limit: one
// budget for everything it keeps.
func (t *turn) hold(vs ...any) error {
	n := 0
	for _, v := range vs {
		n += t.sizeOf(v)
	}
	if n > 0 && t.bytes.Add(int64(n)) > int64(t.p.limits.MaxRunBytes) {
		return core.Errorf(core.CodeRunLimit, "the run's step data, returns and state are larger than %d bytes", t.p.limits.MaxRunBytes)
	}
	return nil
}

// reserve counts n more element records against the run's record limit.
func (t *turn) reserve(n int) error {
	max := t.p.limits.MaxRecords
	if max > 0 && n > 0 && t.records.Add(int64(n)) > int64(max) {
		return core.Errorf(core.CodeRunLimit, "the run would make more than %d step and element records", max)
	}
	return nil
}

// waitsOf lists what a loaded waiting step record (or its waiting elements)
// waits on.
func (t *turn) waitsOf(s core.StepRun) []waitRef {
	var out []waitRef
	add := func(r core.StepRun) {
		switch {
		case r.Status != core.StepWaiting:
		case r.Reason == core.ReasonRetry:
			if r.RetryAt != nil {
				out = append(out, waitRef{retry: *r.RetryAt})
			}
		case r.Approval != "":
			out = append(out, waitRef{approval: r.Approval})
		case r.Reason == core.ReasonAdmissionDeferred && len(r.Receipts) > 0:
			out = append(out, waitRef{receipt: r.Receipts[len(r.Receipts)-1]})
		}
	}
	add(s)
	idx := make([]int, 0, len(t.elems[s.StepID]))
	for i := range t.elems[s.StepID] {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		add(t.elems[s.StepID][i])
	}
	return out
}

// begin moves the run to running, takes the state snapshot on the first
// turn, and loads the step records.
func (t *turn) begin(ctx context.Context) error {
	run := t.run
	first := run.StartedAt == nil
	resumed := run.Status == core.RunAwaitingApproval
	if first || resumed || run.Status != core.RunRunning {
		patch := core.RunPatch{Status: ptr(core.RunRunning)}
		if first {
			now := t.e.d.Clock.Now()
			snap, err := t.e.stateSnapshot(ctx, run, t.p)
			if err != nil {
				return err
			}
			patch.StartedAt, patch.StateSnapshot = &now, snap
		}
		if resumed {
			patch.WaitingFor, patch.ExpiresAt = ptr(""), ptr(time.Time{})
		}
		var err error
		run, err = t.e.d.Runs.UpdateRun(ctx, run.Tenant, run.ID,
			[]core.RunStatus{core.RunQueued, core.RunRunning, core.RunAwaitingApproval}, patch)
		if err != nil {
			return err //nolint:wrapcheck // port error passes through
		}
		t.run = run
		switch {
		case first:
			t.emitRun(ctx, core.TopicRunStarted, nil)
		case resumed:
			t.emitRun(ctx, core.TopicRunResumed, nil)
		}
	}
	t.state = run.StateSnapshot
	if t.state == nil {
		t.state = map[string]any{}
	}
	if err := t.load(ctx); err != nil {
		return err
	}
	if ex := t.meter.Charge(core.Cost{}, 0); ex != nil {
		t.noteBudget(ctx, ex)
	}
	return nil
}

// loop schedules until the run parks or ends.
func (t *turn) loop(ctx context.Context) error {
	var tick <-chan time.Time
	if t.e.cfg.CancelPoll > 0 {
		tk := time.NewTicker(t.e.cfg.CancelPoll)
		defer tk.Stop()
		tick = tk.C
	}
	first := true
	for {
		if ctx.Err() != nil {
			return t.shutdown(ctx)
		}
		if t.cancelRequested(ctx) {
			return t.cancelRun(ctx)
		}
		if err := t.dispatch(ctx, first); err != nil {
			return err
		}
		first = false
		if len(t.inflight) == 0 {
			switch {
			case t.budgetHit() != nil:
				return t.stopForBudget(ctx)
			case t.allTerminal():
				return t.complete(ctx)
			case t.hasWaiting():
				if due, ok := t.nextRetry(); ok {
					if !t.e.d.Clock.Now().Before(due) {
						// A retry goes on from its record, so the records
						// are read again: nothing is in flight here.
						clear(t.waits)
						if err := t.load(ctx); err != nil {
							return err
						}
						first = true
						continue
					}
					if !t.hasDecision() {
						return t.yield(ctx, due)
					}
					if _, err := t.e.d.Jobs.Enqueue(ctx, core.AdvanceJob(t.run.Tenant, t.run.ID, &due)); err != nil {
						return err //nolint:wrapcheck // port error passes through
					}
				}
				if parked, err := t.park(ctx); err != nil || parked {
					return err
				}
				first = true // an approval completed meanwhile: resume its step
				continue
			default:
				return t.finish(core.RunFailed, core.FailureOf(core.Errorf(core.CodeInternal, "no step can make progress")), nil)
			}
		}
		select {
		case d := <-t.done:
			t.apply(ctx, d)
		case <-tick:
		case <-ctx.Done():
		}
	}
}

// nextRetry is the earliest next attempt a waiting step is due for.
func (t *turn) nextRetry() (due time.Time, ok bool) {
	for _, refs := range t.waits {
		for _, w := range refs {
			if !w.retry.IsZero() && (!ok || w.retry.Before(due)) {
				due, ok = w.retry, true
			}
		}
	}
	return due, ok
}

// hasDecision reports a step parked on a person or the admission backend.
func (t *turn) hasDecision() bool {
	for _, refs := range t.waits {
		for _, w := range refs {
			if w.retry.IsZero() {
				return true
			}
		}
	}
	return false
}

// yield ends the turn until the next retry is due, so the worker is free for
// other runs: the run stays running and its job is queued for that time.
func (t *turn) yield(ctx context.Context, due time.Time) error {
	t.meter.Pause()
	u := t.meter.Usage()
	if _, err := t.e.d.Runs.UpdateRun(ctx, t.run.Tenant, t.run.ID, nil, core.RunPatch{Usage: &u}); err != nil {
		return err //nolint:wrapcheck // port error passes through
	}
	_, err := t.e.d.Jobs.Enqueue(ctx, core.AdvanceJob(t.run.Tenant, t.run.ID, &due))
	return err //nolint:wrapcheck // port error passes through
}

func (t *turn) shutdown(ctx context.Context) error {
	t.stop()
	t.wg.Wait()
	return ctx.Err() //nolint:wrapcheck // the caller's own cancellation
}

func (t *turn) cancelRequested(ctx context.Context) bool {
	r, err := t.e.d.Runs.GetRun(ctx, t.run.Tenant, t.run.ID)
	return err == nil && r.CancelRequested
}

func (t *turn) allTerminal() bool {
	for _, sp := range t.p.steps {
		if !t.status[sp.step.ID].Terminal() {
			return false
		}
	}
	return true
}

func (t *turn) hasWaiting() bool {
	for _, st := range t.status {
		if st == core.StepWaiting {
			return true
		}
	}
	return false
}

// dispatch starts every step that can start and settles the ones that can be
// skipped, until nothing changes. checkWaiting also re-examines parked steps
// for a decision that has arrived.
func (t *turn) dispatch(ctx context.Context, checkWaiting bool) error {
	for changed := true; changed; {
		changed = false
		for _, sp := range t.p.steps {
			id := sp.step.ID
			st := t.status[id]
			switch {
			case t.inflight[id] || st.Terminal():
				continue
			case st == core.StepWaiting:
				// A step parked in this turn is looked at again only from a
				// freshly read record.
				if !checkWaiting || t.budgetHit() != nil {
					continue
				}
				ok, err := t.resumable(ctx, id)
				if err != nil {
					return err
				}
				if ok {
					t.launch(sp)
				}
				continue
			}
			if t.budgetHit() != nil {
				t.settle(ctx, sp, core.StepCancelled, core.ReasonBudgetExceeded, nil)
				changed = true
				continue
			}
			ready, failedDep := t.depState(sp)
			switch {
			case !ready:
			case failedDep:
				t.settle(ctx, sp, core.StepSkipped, core.ReasonUpstreamFailed, nil)
				changed = true
			default:
				t.launch(sp)
			}
		}
	}
	return nil
}

// depState reports whether every dependency of sp is terminal, and whether
// one of them failed (flow.md §5.4). A step skipped for an upstream failure
// carries the failure on to its own dependents.
func (t *turn) depState(sp *stepPlan) (ready, failed bool) {
	for _, d := range sp.deps {
		st, ok := t.status[d]
		if !ok || !st.Terminal() {
			return false, false
		}
		if st == core.StepFailed || (st == core.StepSkipped && t.reason[d] == core.ReasonUpstreamFailed) {
			failed = true
		}
	}
	return true, failed
}

// resumable reports whether a parked step can go on: its approval is complete
// (or an uncertain-step decision has been given), or, for a deferred
// admission, it is time to ask the backend again (once per turn).
func (t *turn) resumable(ctx context.Context, id string) (bool, error) {
	if t.probed[id] {
		return false, nil
	}
	refs := t.waits[id]
	if len(refs) == 0 {
		return true, nil
	}
	now := t.e.d.Clock.Now()
	for _, w := range refs {
		if !w.retry.IsZero() {
			if !now.Before(w.retry) {
				return true, nil
			}
			continue
		}
		if w.approval == "" {
			t.probed[id] = true
			return true, nil
		}
		a, err := t.e.d.ApprovalSvc.Get(ctx, t.run.Tenant, w.approval)
		if err != nil {
			return false, err //nolint:wrapcheck // port error passes through
		}
		if a.Complete() {
			return true, nil
		}
	}
	return false, nil
}

// launch starts a step in its own goroutine.
func (t *turn) launch(sp *stepPlan) {
	id := sp.step.ID
	t.inflight[id] = true
	u := t.newUnit(sp)
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		t.done <- stepDone{id: id, res: u.guarded(func() stepResult { return u.runStep(t.stopCtx) })}
	}()
}

// apply records how a step ended.
func (t *turn) apply(ctx context.Context, d stepDone) {
	delete(t.inflight, d.id)
	r := d.res
	if r.status == core.StepRunning {
		return // interrupted by shutdown; recovered next turn
	}
	t.status[d.id], t.reason[d.id], t.failure[d.id] = r.status, r.reason, r.failure
	delete(t.waits, d.id)
	if r.status.Terminal() {
		t.settleElements(ctx, d.id, r.reason)
	}
	switch r.status {
	case core.StepSucceeded:
		t.results[d.id] = r.output
	case core.StepWaiting:
		t.waits[d.id] = r.waits
	}
	u := t.meter.Usage()
	_, _ = t.e.d.Runs.UpdateRun(ctx, t.run.Tenant, t.run.ID, nil, core.RunPatch{Usage: &u})
}

// settle records a step that ends without running (skipped, or cancelled
// before it started).
func (t *turn) settle(ctx context.Context, sp *stepPlan, st core.StepStatus, why core.StepReason, f *core.Failure) {
	id := sp.step.ID
	rec, ok := t.recs[id]
	if !ok {
		rec = t.newRec(sp, nil)
	}
	now := t.e.d.Clock.Now()
	rec.Status, rec.Reason, rec.Failure, rec.FinishedAt = st, why, f, &now
	_ = t.e.d.Runs.PutStep(ctx, t.run.Tenant, rec)
	t.emitStep(ctx, rec, 0)
	t.status[id], t.reason[id], t.failure[id] = st, why, f
	delete(t.waits, id)
}

// settleElements ends every element record a step that is over left open: one
// waiting for a retry, or for a turn that will not come.
func (t *turn) settleElements(ctx context.Context, id string, why core.StepReason) {
	if t.p == nil || t.p.byID[id] == nil || t.p.byID[id].forEach == nil {
		return
	}
	if why == "" {
		why = core.ReasonRunFailed
	}
	ctx = context.WithoutCancel(ctx)
	recs, err := t.e.d.Runs.ListSteps(ctx, t.run.Tenant, t.run.ID)
	if err != nil {
		return
	}
	for _, el := range recs {
		if el.StepID != id || el.Element == nil || el.Status.Terminal() {
			continue
		}
		now := t.e.d.Clock.Now()
		el.Status, el.Reason, el.RetryAt, el.FinishedAt = core.StepCancelled, why, nil, &now
		_ = t.e.d.Runs.PutStep(ctx, t.run.Tenant, el)
		t.emitStep(ctx, el, len(el.Attempts))
	}
}

func (t *turn) newRec(sp *stepPlan, el *core.Element) core.StepRun {
	now := t.e.d.Clock.Now()
	rec := core.StepRun{
		ID: core.NewStepRunID(t.e.d.IDs), Tenant: t.run.Tenant, Run: t.run.ID, StepID: sp.step.ID,
		Element: el, Kind: sp.kind, Status: core.StepPending, CreatedAt: now, UpdatedAt: now,
	}
	if sp.node != nil {
		rec.Node, rec.NodeSource = sp.node.Spec.Node, sp.node.Source
	}
	return rec
}

// park stores the run as awaiting approval. It reports false when a decision
// arrived while parking, so the loop goes on instead.
func (t *turn) park(ctx context.Context) (bool, error) {
	var refs []waitRef
	for _, sp := range t.p.steps {
		refs = append(refs, t.waits[sp.step.ID]...)
	}
	t.meter.Pause()
	usage := t.meter.Usage()
	patch := core.RunPatch{Status: ptr(core.RunAwaitingApproval), Usage: &usage}
	if len(refs) > 0 {
		patch.WaitingFor = ptr(refs[0].event())
	}
	if exp := t.earliestExpiry(ctx, refs); exp != nil {
		patch.ExpiresAt = exp
	}
	run, err := t.e.d.Runs.UpdateRun(ctx, t.run.Tenant, t.run.ID, []core.RunStatus{core.RunRunning}, patch)
	if err != nil {
		return false, err //nolint:wrapcheck // port error passes through
	}
	t.run = run
	t.emitRun(ctx, core.TopicRunParked, nil)
	arrived, err := t.decisionArrived(ctx)
	if err != nil || !arrived {
		return err == nil, err
	}
	// A decision landed between the last look and the park; its wake-up job
	// was deduplicated against this one, so carry on instead of waiting.
	back := core.RunPatch{Status: ptr(core.RunRunning), WaitingFor: ptr(""), ExpiresAt: ptr(time.Time{})}
	if t.run, err = t.e.d.Runs.UpdateRun(ctx, t.run.Tenant, t.run.ID, []core.RunStatus{core.RunAwaitingApproval}, back); err != nil {
		return false, err //nolint:wrapcheck // port error passes through
	}
	t.meter.Resume()
	t.emitRun(ctx, core.TopicRunResumed, nil)
	return false, nil
}

// decisionArrived reports whether an approval a parked step waits on is
// complete.
func (t *turn) decisionArrived(ctx context.Context) (bool, error) {
	for _, refs := range t.waits {
		for _, w := range refs {
			if w.approval == "" {
				continue
			}
			a, err := t.e.d.ApprovalSvc.Get(ctx, t.run.Tenant, w.approval)
			if err != nil {
				return false, err //nolint:wrapcheck // port error passes through
			}
			if a.Complete() {
				return true, nil
			}
		}
	}
	return false, nil
}

func (t *turn) earliestExpiry(ctx context.Context, refs []waitRef) *time.Time {
	var min *time.Time
	for _, w := range refs {
		if w.approval == "" {
			continue
		}
		a, err := t.e.d.ApprovalSvc.Get(ctx, t.run.Tenant, w.approval)
		if err != nil || a.ExpiresAt == nil || a.Complete() {
			continue
		}
		if min == nil || a.ExpiresAt.Before(*min) {
			min = a.ExpiresAt
		}
	}
	return min
}

// noteBudget records that a limit was passed: no step starts after it, the
// ones in flight finish (flow.md §7.7).
func (t *turn) noteBudget(ctx context.Context, ex *budget.Exceeded) {
	t.mu.Lock()
	first := t.hit == nil
	if first {
		t.hit = ex
	}
	t.mu.Unlock()
	if first {
		ev := core.NewEvent(t.e.d.Clock, t.e.d.IDs, core.TopicBudgetExceeded, t.run.Tenant, t.run.ID, core.BudgetEvent{
			Tenant: t.run.Tenant, Run: t.run.ID, Step: ex.Scope, Limit: ex.Limit, Max: ex.Max, Used: ex.Used,
		})
		_ = t.e.d.RunLog.Emit(ctx, t.run.Tenant, t.run.ID, ev)
	}
}

func (t *turn) budgetHit() *budget.Exceeded {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hit
}

// stopForBudget ends a run whose budget ran out: parked steps are cancelled
// with it, the run fails with budget_exceeded.
func (t *turn) stopForBudget(ctx context.Context) error {
	t.cancelOpen(ctx, core.ReasonBudgetExceeded)
	return t.finish(core.RunFailed, t.budgetHit().Failure(), nil)
}

// cancelOpen cancels every step that has not ended, and rejects what is
// waiting for a person.
func (t *turn) cancelOpen(ctx context.Context, why core.StepReason) {
	waiting := false
	for _, sp := range t.p.steps {
		if st := t.status[sp.step.ID]; !st.Terminal() {
			waiting = waiting || st == core.StepWaiting
			t.settle(ctx, sp, core.StepCancelled, why, nil)
		}
		t.settleElements(ctx, sp.step.ID, why)
	}
	if waiting {
		_ = t.e.d.ApprovalSvc.CancelRun(ctx, t.run.Tenant, t.run.ID)
	}
}

// cancelRun finalizes a run whose cancel was requested.
func (t *turn) cancelRun(ctx context.Context) error {
	t.stopping.Store(true)
	t.stop()
	t.wg.Wait()
	if err := t.load(ctx); err != nil {
		return err
	}
	for len(t.done) > 0 {
		t.apply(ctx, <-t.done)
	}
	if t.p != nil {
		t.cancelOpen(ctx, core.ReasonRunCancelled)
	} else {
		for id, rec := range t.recs {
			if !rec.Status.Terminal() {
				rec.Status, rec.Reason = core.StepCancelled, core.ReasonRunCancelled
				_ = t.e.d.Runs.PutStep(ctx, t.run.Tenant, rec)
				t.status[id] = core.StepCancelled
			}
		}
	}
	_ = t.e.d.ApprovalSvc.CancelRun(ctx, t.run.Tenant, t.run.ID)
	return t.finish(core.RunCancelled, core.FailureOf(core.New(core.CodeRunCancelled, "run cancelled")), nil)
}

// complete finishes a run whose steps are all terminal.
func (t *turn) complete(ctx context.Context) error {
	for _, sp := range t.p.steps {
		id := sp.step.ID
		if t.status[id] != core.StepFailed {
			continue
		}
		f := t.failure[id]
		if f == nil {
			f = core.FailureOf(core.New(core.CodeRunFailed, "step failed"))
		}
		out := &core.Failure{Code: core.CodeRunFailed, Message: fmt.Sprintf("step %s failed: %s", id, f.Message), Transience: core.TransiencePermanent,
			Detail: map[string]any{"step": id, "code": string(f.Code), "class": string(f.Transience)}}
		if f.Code == core.CodeStateTooLarge {
			out.Code = f.Code
		}
		return t.finish(core.RunFailed, out, nil)
	}
	result, err := t.returns(ctx)
	if err != nil && ctx.Err() != nil {
		return t.shutdown(ctx)
	}
	if err != nil {
		return t.finish(core.RunFailed, core.FailureOf(err), nil)
	}
	return t.finish(core.RunSucceeded, nil, result)
}

// returns evaluates the flow's `returns` after the last step.
func (t *turn) returns(ctx context.Context) (any, error) {
	if len(t.p.returns) == 0 {
		return nil, nil //nolint:nilnil // no returns: no result
	}
	act := t.baseAct()
	keys := make([]string, 0, len(t.p.returns))
	for k := range t.p.returns {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := map[string]any{}
	size := 0
	for _, k := range keys {
		v, err := t.p.returns[k].RenderContext(ctx, act)
		if err != nil {
			return nil, core.CELFailure(core.CodeEvalError, fmt.Errorf("returns.%s: %w", k, err))
		}
		if max := t.p.limits.MaxResultBytes; max > 0 {
			if size += cel.ValueSize(v, max); size > max {
				return nil, core.Errorf(core.CodeRunLimit, "the run's returns are larger than %d bytes", max)
			}
		}
		// Before the next is rendered.
		if err := t.hold(v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return core.NormalizeJSON(out)
}

// finish writes the terminal status and everything that follows from it.
func (t *turn) finish(status core.RunStatus, f *core.Failure, result any) error {
	ctx := context.WithoutCancel(t.stopCtx)
	t.meter.Pause()
	fin := core.RunFinish{
		Status: status, Failure: f, Result: result, Usage: t.meter.Usage(), At: t.e.d.Clock.Now(),
	}
	if t.p != nil {
		fin.MaxStateKeys, fin.MaxStateBytes = t.p.limits.MaxStateKeys, t.p.limits.MaxStateBytes
	}
	run, err := t.e.d.State.FinishRun(ctx, t.run.Tenant, t.run.ID, fin)
	if status == core.RunSucceeded && core.IsCode(err, core.CodeStateTooLarge) {
		return t.finish(core.RunFailed, core.FailureOf(err), nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // port error passes through
	}
	topic := map[core.RunStatus]bus.Topic{
		core.RunSucceeded: core.TopicRunSucceeded, core.RunFailed: core.TopicRunFailed, core.RunCancelled: core.TopicRunCancelled,
	}[status]
	t.run = run
	t.emitRun(ctx, topic, f)
	return t.e.d.Starter.Release(ctx, run) //nolint:wrapcheck // port error passes through
}

// baseAct is the activation every expression of a step starts from: the
// namespaces bound at run start plus the results present now.
func (t *turn) baseAct() cel.Activation {
	vars := map[string]any{}
	for k, d := range t.p.flow.Vars { // declared defaults for what the caller did not bind
		if d.Default != nil {
			vars[k] = d.Default
		}
	}
	for k, v := range t.run.Vars {
		vars[k] = v
	}
	act := cel.BindVars(cel.Activation{}, vars)
	started := ""
	if t.run.StartedAt != nil {
		started = t.run.StartedAt.UTC().Format(time.RFC3339)
	}
	act["run"] = map[string]any{
		"id": string(t.run.ID), "flow": t.run.Flow.Name, "version": t.run.Flow.Version, "started_at": started,
	}
	trig := map[string]any{"kind": string(t.run.Trigger.Kind), "at": t.run.Trigger.At.UTC().Format(time.RFC3339)}
	for k, v := range t.run.Trigger.Payload {
		trig[k] = v
	}
	act["trigger"] = trig
	act["state"] = t.state
	cfg := t.p.config
	if cfg == nil {
		cfg = map[string]any{}
	}
	act["config"] = cfg
	act["subject"] = map[string]any{}
	act["steps"] = t.p.staticSteps
	res := make(map[string]any, len(t.results))
	for k, v := range t.results {
		res[k] = v
	}
	act["results"] = res
	return act
}

func ptr[T any](v T) *T { return &v }
