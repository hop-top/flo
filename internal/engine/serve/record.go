package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"hop.top/flo/internal/check/eva"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/run"
	"hop.top/flo/internal/flowtest"
	"hop.top/flo/internal/nodes/command"
	"hop.top/flo/internal/nodes/dispatch"
	"hop.top/flo/internal/placement"
	"hop.top/flo/internal/runrec"
	"hop.top/flo/spec/cel"
	"hop.top/flo/spec/node"
	specrun "hop.top/flo/spec/run"
)

// Recording a run (`flo run create --record`).
//
// A recorded run is executed by the engine as any other, but its job handler
// opens a recSession (the recording's files, the redactor) that rides on the
// context. The run's Runner and Checker see it and send the exec and HTTP
// calls of the nodes a replay would execute through a Tape of their own, over
// the same live seams: the call is made for real and kept as a cassette, with
// the redact paths of the flow's nodes dropped and secrets scrubbed out.
// Recording never changes the run: what cannot be kept is noted, and the
// recording is partial (a partial recording is refused by replay).

type recKey struct{}

func sessionFrom(ctx context.Context) *recSession {
	s, _ := ctx.Value(recKey{}).(*recSession)
	return s
}

// recSession is the recording of one run for the length of one turn.
type recSession struct {
	e      *Engine
	tenant core.TenantID
	run    core.RunID
	redact *runrec.Redactor // the redact paths of the flow's nodes, and the secrets of the environment
	cass   string

	mu   sync.Mutex
	meta runrec.Meta
}

// advance is the run.advance job handler. A service tenant's run is watched,
// as it shares the process with every other.
func (e *Engine) advance(ctx context.Context, j core.Job) error {
	var p core.RunAdvancePayload
	if json.Unmarshal(j.Payload, &p) != nil {
		return e.Executor.Handle(ctx, j)
	}
	_, service, err := e.Policy(p.Tenant)
	if err != nil {
		return err
	}
	if service {
		return e.watched(ctx, j, p)
	}
	return e.turn(ctx, j, p)
}

// turn is the executor's handler, with the recording of a run started with
// --record around it.
func (e *Engine) turn(ctx context.Context, j core.Job, p core.RunAdvancePayload) error {
	if r, err := e.Services.Runs.GetRun(ctx, p.Tenant, p.Run); err == nil && r.Record && !r.Status.Terminal() {
		if s := e.beginRecording(ctx, r); s != nil {
			err := e.Executor.Handle(context.WithValue(ctx, recKey{}, s), j)
			e.endRecording(context.WithoutCancel(ctx), s)
			return err
		}
	}
	return e.Executor.Handle(ctx, j)
}

// MaxStops is how many times the process may stop while a run of a service
// tenant is at work at one place: the run is then failed instead.
const MaxStops = 3

// suspectWait is how long a run that has a stop behind it waits for another
// such run to be done.
const suspectWait = time.Second

// watched is the turn of a service tenant's run, which is failed once it has
// stopped the process MaxStops times without getting further, so that it
// cannot do so for ever.
//
// Which of the runs at work stopped the process is not known at the time. So
// runs with a stop behind them are taken up one at a time, and one that is
// waiting is not at work: a run that only stood beside the culprit counts
// that stop once, and not the ones the culprit causes when it is taken up
// alone.
func (e *Engine) watched(ctx context.Context, j core.Job, p core.RunAdvancePayload) error {
	stops, reached := j.Expired, j.Reached
	if stops == 0 {
		return e.turn(ctx, j, p)
	}
	select {
	case e.suspect <- struct{}{}:
		defer func() { <-e.suspect }()
	default:
		later := e.Config.Clock.Now().Add(suspectWait)
		_, err := e.Queue.Enqueue(ctx, core.AdvanceJob(p.Tenant, p.Run, &later))
		return err //nolint:wrapcheck // *core.Error
	}
	now, err := e.progress(ctx, p)
	if err != nil {
		return err
	}
	// Further than at the stop before: this one is at another place.
	if stops > 1 && now > reached {
		stops = 1
	}
	reached = now
	// Kept before the turn: the process may not live to keep it after.
	if err := e.Queue.SetStops(ctx, j.ID, stops, reached); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if stops >= MaxStops {
		e.Config.Logger.Error("run given up", "tenant", p.Tenant, "run", string(p.Run), "stops", stops)
		why := core.FailureOf(core.Errorf(core.CodeRunAbandoned, "the process stopped %d times while the run was at work at the same place", stops))
		return e.Executor.Abandon(ctx, p.Tenant, p.Run, why) //nolint:wrapcheck // *core.Error
	}
	err = e.turn(ctx, j, p)
	// A turn that ends having got further clears the count; one that only
	// waits (a retry) does not.
	after := context.WithoutCancel(ctx)
	if now, perr := e.progress(after, p); perr == nil && now > reached {
		return errors.Join(err, e.Queue.SetStops(after, j.ID, 0, now))
	}
	return err
}

// progress is how far a run has got.
func (e *Engine) progress(ctx context.Context, p core.RunAdvancePayload) (int, error) {
	records, err := e.Services.Runs.ListSteps(ctx, p.Tenant, p.Run)
	if err != nil {
		return 0, err //nolint:wrapcheck // port error passes through
	}
	return run.Progress(records), nil
}

// beginRecording opens the recording of run, or takes up the one an earlier
// turn began. A fault is logged and the run goes unrecorded: recording never
// stops a run.
func (e *Engine) beginRecording(ctx context.Context, run core.Run) *recSession {
	s, err := e.openRecording(ctx, run)
	if err != nil {
		e.Config.Logger.Error("run recording not started", "run", string(run.ID), "error", err)
		return nil
	}
	return s
}

func (e *Engine) openRecording(ctx context.Context, run core.Run) (*recSession, error) {
	v, err := e.Services.Flows.GetVersion(ctx, run.Tenant, run.Flow.Name, run.Flow.Hash)
	if err != nil {
		return nil, err //nolint:wrapcheck // *core.Error
	}
	f, err := cel.ParseFlow(bytes.NewReader(v.Source), v.Name+".yaml")
	if err != nil {
		return nil, core.Wrap(core.CodeInvalidFlow, err)
	}
	set, err := specrun.Decode(f)
	if err != nil {
		return nil, core.Wrap(core.CodeInvalidFlow, err)
	}
	paths, err := e.redactPaths(v, f)
	if err != nil {
		return nil, err
	}
	secrets := envSecretValues()
	rs := e.Recordings
	if err := rs.Open(run.Tenant, run.ID); err != nil {
		return nil, err //nolint:wrapcheck // *core.Error
	}
	cass, _ := rs.Cassettes(run.Tenant, run.ID)
	s := &recSession{e: e, tenant: run.Tenant, run: run.ID, redact: runrec.NewRedactor(paths, secrets...), cass: cass}
	m, found, err := rs.Load(run.Tenant, run.ID)
	if err != nil {
		return nil, err //nolint:wrapcheck // *core.Error
	}
	if found {
		s.meta = m
		return s, nil
	}
	privacy := set.Privacy
	if privacy == "" {
		privacy = specrun.PrivacyLocalOnly
	}
	s.meta = runrec.Meta{
		Run: string(run.ID), Flow: v.Name, Version: v.Version, Hash: v.Hash, Privacy: string(privacy),
		Status: runrec.StatusRecording, CreatedAt: e.Config.Clock.Now().UTC(), Redacted: slices.Compact(slices.Sorted(slices.Values(paths))),
	}
	// What the replay starts from, except the state, which the run takes at
	// its first turn (closeTurn). Redact paths are dropped from every doc;
	// a replay asks for what was dropped (ReplayRequest overrides).
	docs := map[string]any{}
	for _, d := range []struct {
		file, label string
		in          map[string]any
	}{{runrec.TriggerFile, "trigger", run.Trigger.Payload}, {runrec.VarsFile, "vars", run.Vars}} {
		doc, dropped := s.redact.DocDropped(orEmpty(d.in))
		docs[d.file] = doc
		for _, p := range dropped {
			s.meta.Dropped = append(s.meta.Dropped, d.label+"."+p)
		}
	}
	for name, doc := range docs {
		if err := rs.WriteJSON(run.Tenant, run.ID, name, doc); err != nil {
			return nil, err //nolint:wrapcheck // *core.Error
		}
	}
	if err := rs.Save(run.Tenant, s.meta); err != nil {
		return nil, err //nolint:wrapcheck // *core.Error
	}
	return s, nil
}

// endRecording writes what the turn added: the starting state (taken by the
// run at its first turn), the counts, and, when the run ended, the close.
func (e *Engine) endRecording(ctx context.Context, s *recSession) {
	if err := e.closeTurn(ctx, s); err != nil {
		e.Config.Logger.Error("run recording not saved", "run", string(s.run), "error", err)
	}
}

func (e *Engine) closeTurn(ctx context.Context, s *recSession) error {
	run, err := e.Services.Runs.GetRun(ctx, s.tenant, s.run)
	if err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	rs := e.Recordings
	if run.StateSnapshot != nil && !rs.Exists(s.tenant, s.run, runrec.StateFile) {
		state := orEmpty(run.StateSnapshot)
		out := make(map[string]any, len(state))
		names := s.redact.Names()
		var dropped []string
		for k, v := range state {
			if slices.Contains(names, k) {
				dropped = append(dropped, "state."+k)
				continue
			}
			out[k] = v
		}
		doc, more := s.redact.DocDropped(out)
		for _, p := range more {
			dropped = append(dropped, "state."+p)
		}
		if err := rs.WriteJSON(s.tenant, s.run, runrec.StateFile, doc); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		s.mu.Lock()
		s.meta.Dropped = append(s.meta.Dropped, dropped...)
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if run.Status.Terminal() {
		s.meta.Status, s.meta.RunStatus = runrec.StatusComplete, string(run.Status)
		now := e.Config.Clock.Now().UTC()
		s.meta.FinishedAt = &now
	}
	return rs.Save(s.tenant, s.meta) //nolint:wrapcheck // *core.Error
}

// redactorFor is the redactor of one call: the flow's, the secrets any node
// has resolved so far, and the redacted inputs of the node being run.
func (s *recSession) redactorFor(in map[string]any) *runrec.Redactor {
	r := s.redact.With(s.e.secretValues()...)
	if in != nil {
		r = r.With(r.ValuesAt(in)...)
	}
	return r
}

// tape returns a Tape that records the calls of one node attempt (in nil:
// the contract check) over the live seams.
func (s *recSession) tape(in map[string]any) (*flowtest.Tape, error) {
	return flowtest.NewTapeWith(flowtest.ModeRecord, s.cass, flowtest.Options{
		Live:  true,
		Scrub: func(v any) any { return s.redactorFor(in).Payload(v) },
	})
}

// done adds what a Tape kept, or could not keep, to the recording.
func (s *recSession) done(t *flowtest.Tape) {
	calls, _ := t.Stats()
	s.partial(calls, t.Partial()...)
}

func (s *recSession) partial(calls int, why ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.Calls += calls
	for _, w := range why {
		if !slices.Contains(s.meta.Partial, w) {
			s.meta.Partial = append(s.meta.Partial, w)
		}
	}
}

// recordingRunner is the run's core.Runner: placement, and, for a recorded
// run, the node attempts a replay will execute go through a tape.
type recordingRunner struct {
	e     *Engine
	inner core.Runner
}

func (r recordingRunner) Run(ctx context.Context, inv core.Invocation) (core.Result, error) {
	s := sessionFrom(ctx)
	if s == nil || inv.Kind != core.StepKindNode || inv.Node == nil || !dispatch.ExecutesInDryRun(inv.Node.SideEffect) {
		return r.inner.Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
	}
	if k := inv.Node.Kind; (k == node.KindCommand || k == node.KindHTTP) && !inv.Node.EffectiveRecord() {
		s.partial(0, "node "+inv.Node.Node+" has record: false, so its calls are not recorded")
		return r.inner.Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
	}
	tape, err := s.tape(inv.In)
	if err != nil {
		s.partial(0, err.Error())
		return r.inner.Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
	}
	deps := r.e.dispDeps
	deps.Commands = command.NewRunner(tape.Exec(r.e.liveExec))
	deps.HTTP = tape.HTTP(r.e.liveHTTP)
	defer s.done(tape)
	return placement.New(humanDispatcher{dispatch.New(deps)}).Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
}

// recordingChecker is the run's core.Checker; the contract check of a
// recorded run goes through a tape.
type recordingChecker struct {
	e     *Engine
	inner core.Checker
}

func (c recordingChecker) Check(ctx context.Context, req core.CheckRequest) (core.CheckResult, error) {
	s := sessionFrom(ctx)
	if s == nil {
		return c.inner.Check(ctx, req) //nolint:wrapcheck // the checker's own contract
	}
	tape, err := s.tape(nil)
	if err != nil {
		s.partial(0, err.Error())
		return c.inner.Check(ctx, req) //nolint:wrapcheck // the checker's own contract
	}
	defer s.done(tape)
	return eva.New(tape.HTTP(c.e.liveHTTP)).Check(ctx, req) //nolint:wrapcheck // the checker's own contract
}

// secretLog remembers the value of every secret a node resolved, so a
// recording can scrub it from whatever it keeps, whichever store it came from.
type secretLog struct {
	core.Secrets
	mu   sync.Mutex
	seen map[string]struct{}
}

func (l *secretLog) Get(ctx context.Context, tenant core.TenantID, profile, name string) ([]byte, error) {
	v, err := l.Secrets.Get(ctx, tenant, profile, name)
	if err == nil && len(v) > 0 {
		l.mu.Lock()
		if l.seen == nil {
			l.seen = map[string]struct{}{}
		}
		l.seen[string(v)] = struct{}{}
		l.mu.Unlock()
	}
	return v, err //nolint:wrapcheck // the store's own contract
}

func (l *secretLog) values() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.seen))
	for v := range l.seen {
		out = append(out, v)
	}
	return out
}

func (e *Engine) secretValues() []string { return e.secretLog.values() }

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
