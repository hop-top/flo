package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"hop.top/kit/go/runtime/bus"

	"hop.top/flo/spec"
	"hop.top/flo/spec/cel"
	specrun "hop.top/flo/spec/run"
)

// StarterDeps are the ports a Starter is built from.
type StarterDeps struct {
	Clock  Clock
	IDs    IDs
	Flows  FlowStore
	Runs   RunStore
	Groups Groups
	Jobs   Jobs
	RunLog RunLog
	// Limits, when set, bounds the expressions a start evaluates.
	Limits func(tenant TenantID) (RunLimits, error)
	// Admit, when set, is asked about a version before its document is read.
	// For a tenant whose flows are installed templates it answers the values
	// the version was applied with, the only vars such a run has; nil for any
	// other tenant.
	Admit func(tenant TenantID, v FlowVersion) (values map[string]any, err error)
	// Meter, when set, is asked before a new run is made, a repeat of a key
	// not included: it refuses a tenant over its start rate or storage.
	Meter func(ctx context.Context, tenant TenantID) error
}

type starter struct {
	StarterDeps
	keys keyLocks
}

// NewStarter returns the Starter over the given ports.
func NewStarter(d StarterDeps) Starter { return &starter{StarterDeps: d} }

// AdvanceJob returns the run.advance job of a run: one per run, keyed by its
// id so a second request while one is pending changes nothing (D2).
func AdvanceJob(tenant TenantID, run RunID, at *time.Time) JobSpec {
	return JobSpec{
		Type: JobRunAdvance, Tenant: tenant, Key: string(run),
		Payload: RunAdvancePayload{Tenant: tenant, Run: run}, At: at,
	}
}

type jobResumer struct{ jobs Jobs }

// NewJobResumer returns a Resumer that enqueues the run's advance job.
func NewJobResumer(jobs Jobs) Resumer { return jobResumer{jobs} }

// Resume implements Resumer.
func (r jobResumer) Resume(ctx context.Context, tenant TenantID, run RunID) error {
	if err := RequireTenant(tenant); err != nil {
		return err
	}
	_, err := r.jobs.Enqueue(ctx, AdvanceJob(tenant, run, nil))
	return err //nolint:wrapcheck // port error passes through
}

func (s *starter) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	if err := RequireTenant(req.Tenant); err != nil {
		return StartResult{}, err
	}
	if req.Trigger.Kind == "" {
		req.Trigger.Kind, req.AnyKind = specrun.TriggerManual, true
	}
	if req.IdemKey != "" {
		// Starts with one key take turns: the second must find the first's
		// run, not lose to it for the group's slot.
		defer s.keys.lock(string(req.Tenant) + "\x00" + req.Flow + "\x00" + req.IdemKey)()
		if req.StrictKey {
			// The key answers before the flow is looked at: a repeat gets
			// its run even when the flow was paused since.
			if r, ok, err := s.Runs.LookupIdem(ctx, req.Tenant, req.Flow, req.IdemKey); err != nil {
				return StartResult{}, err //nolint:wrapcheck // port error passes through
			} else if ok {
				return s.repeat(ctx, req, r)
			}
		}
	}
	fv, err := s.version(ctx, req)
	if err != nil {
		return StartResult{}, err
	}
	if req.IdemKey != "" && !req.StrictKey {
		if r, ok, err := s.Runs.LookupIdem(ctx, req.Tenant, fv.Name, req.IdemKey); err != nil {
			return StartResult{}, err //nolint:wrapcheck // port error passes through
		} else if ok {
			return StartResult{Run: r}, nil
		}
	}
	// Before anything evaluates it or is stored. A repeat of a key is past
	// this: it starts nothing, whatever the bound is now.
	if err := s.payload(req); err != nil {
		return StartResult{}, err
	}
	// given is what the caller asked for: what a repeat is compared on.
	given := req
	if s.Admit != nil {
		values, err := s.Admit(req.Tenant, fv)
		if err != nil {
			return StartResult{}, err
		}
		if values != nil {
			req.Vars = values // the only vars such a run has
		}
	}
	f, err := spec.ParseFlow(bytes.NewReader(fv.Source), fv.Name+".yaml")
	if err != nil {
		return StartResult{}, Wrap(CodeInvalidFlow, err)
	}
	if err := cel.Validate(f); err != nil {
		return StartResult{}, Wrap(CodeInvalidFlow, err)
	}
	set, err := specrun.Decode(f)
	if err != nil {
		return StartResult{}, Wrap(CodeInvalidFlow, err)
	}
	now := s.Clock.Now()
	if req.Trigger.At.IsZero() {
		req.Trigger.At = now
	}
	var limits RunLimits
	if s.Limits != nil {
		if limits, err = s.Limits(req.Tenant); err != nil {
			return StartResult{}, err
		}
	}
	group, err := s.group(ctx, f, set, req, limits)
	if err != nil {
		return StartResult{}, err
	}
	if s.Meter != nil {
		if err := s.Meter(ctx, req.Tenant); err != nil {
			return StartResult{}, err
		}
	}
	id := NewRunID(s.IDs)
	dec, err := s.Groups.Admit(ctx, GroupRequest{
		Tenant: req.Tenant, Group: group, Max: set.Concurrency.Max,
		OnOverlap: set.Concurrency.OverlapFor(req.Trigger.Kind), Run: id,
	})
	if err != nil {
		return StartResult{}, err //nolint:wrapcheck // port error passes through
	}
	if dec.Action == GroupSkip {
		return StartResult{Skipped: true}, nil
	}
	runAs := set.RunAs
	if runAs == "" {
		runAs = req.StartedBy
	}
	run, created, err := s.Runs.CreateRun(ctx, NewRun{
		ID: id, Tenant: req.Tenant, Flow: fv.Ref(), Vars: req.Vars, Trigger: req.Trigger,
		IdemKey: req.IdemKey, Group: group, GroupMax: set.Concurrency.Max, Admitted: dec.Action == GroupRun,
		StartedBy: req.StartedBy, RunAs: runAs, Record: req.Record, At: now,
		// The version may be deleted while the start is at work.
		PinnedVersion: limits.PinVersion,
	})
	if err != nil {
		_ = s.Groups.Abandon(ctx, req.Tenant, group, id)
		return StartResult{}, err //nolint:wrapcheck // port error passes through
	}
	if !created {
		_ = s.Groups.Abandon(ctx, req.Tenant, group, id)
		if req.StrictKey {
			return s.repeat(ctx, given, run) // another process made it meanwhile
		}
		return StartResult{Run: run}, nil
	}
	res := StartResult{Run: run, Created: true, Queued: dec.Action == GroupQueue, Cancelled: dec.Cancel}
	if err := s.afterCreate(ctx, run, dec); err != nil {
		return res, err
	}
	return res, nil
}

// payload refuses a trigger payload over the tenant's bound.
func (s *starter) payload(req StartRequest) error {
	if s.Limits == nil || len(req.Trigger.Payload) == 0 {
		return nil
	}
	limits, err := s.Limits(req.Tenant)
	if err != nil || limits.MaxPayload <= 0 {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req.Trigger.Payload); err != nil {
		return Wrap(CodeInputInvalid, err)
	}
	if n := b.Len() - 1; n > limits.MaxPayload { // Encode ends with a newline
		return Errorf(CodePayloadTooLarge, "trigger payload: %d bytes, at most %d", n, limits.MaxPayload)
	}
	return nil
}

func (s *starter) afterCreate(ctx context.Context, run Run, dec GroupDecision) error {
	s.emit(ctx, run, TopicRunCreated)
	if dec.Action == GroupRun {
		if _, err := s.Jobs.Enqueue(ctx, AdvanceJob(run.Tenant, run.ID, nil)); err != nil {
			return err //nolint:wrapcheck // port error passes through
		}
	}
	var errs []error
	for _, id := range dec.Cancel {
		if _, err := s.Runs.RequestCancel(ctx, run.Tenant, id); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := s.Jobs.Enqueue(ctx, AdvanceJob(run.Tenant, id, nil)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *starter) Release(ctx context.Context, run Run) error {
	if run.Group == "" {
		return nil
	}
	promoted, err := s.Groups.Release(ctx, run.Tenant, run.Group)
	if err != nil {
		return err //nolint:wrapcheck // port error passes through
	}
	var errs []error
	for _, id := range promoted {
		if _, err := s.Jobs.Enqueue(ctx, AdvanceJob(run.Tenant, id, nil)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *starter) version(ctx context.Context, req StartRequest) (FlowVersion, error) {
	if req.Flow == "" {
		return FlowVersion{}, Errorf(CodeUsage, "a flow name is required")
	}
	if req.Version == "" {
		return s.Flows.Active(ctx, req.Tenant, req.Flow) //nolint:wrapcheck // port error passes through
	}
	return s.Flows.GetVersion(ctx, req.Tenant, req.Flow, req.Version) //nolint:wrapcheck // port error passes through
}

// MaxGroupName is the longest rendered concurrency group.
const MaxGroupName = 1024

// group renders the concurrency group: the flow name by default, else the
// template over the trigger and vars.
func (s *starter) group(ctx context.Context, f *spec.Flow, set *specrun.Settings, req StartRequest, limits RunLimits) (string, error) {
	if set.Concurrency.Group == "" {
		return req.Flow, nil
	}
	env, err := cel.EnvForFlow(f, cel.WithLimits(limits.Expr))
	if err != nil {
		return "", Wrap(CodeInternal, err)
	}
	tmpl, err := env.CompileTemplate(set.Concurrency.Group)
	if err != nil {
		return "", Wrap(CodeInvalidFlow, err)
	}
	trig := map[string]any{"kind": string(req.Trigger.Kind), "at": req.Trigger.At.UTC().Format(time.RFC3339)}
	for k, v := range req.Trigger.Payload {
		trig[k] = v
	}
	out, err := tmpl.RenderContext(ctx, cel.BindVars(cel.Activation{"trigger": trig}, req.Vars))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err() //nolint:wrapcheck // the caller's own cancellation
		}
		return "", CELFailure(CodeEvalError, fmt.Errorf("concurrency.group: %w", err))
	}
	g := fmt.Sprint(out)
	if len(g) > MaxGroupName {
		return "", Errorf(CodeExpressionLimit, "concurrency.group: longer than %d bytes", MaxGroupName)
	}
	if g == "" {
		return req.Flow, nil
	}
	return g, nil
}

func (s *starter) emit(ctx context.Context, run Run, topic bus.Topic) {
	ev := NewEvent(s.Clock, s.IDs, topic, run.Tenant, run.ID, RunEvent{
		Tenant: run.Tenant, Run: run.ID, Flow: run.Flow.Name, Version: run.Flow.Version,
		Hash: run.Flow.Hash, Status: run.Status, Trigger: run.Trigger.Kind,
	})
	_ = s.RunLog.Emit(ctx, run.Tenant, run.ID, ev)
}

// repeat answers a strict start whose key already has a run: that run when the
// inputs are the same, idempotency_key_reused when they are not. A run stored
// but never queued (the queue failed after the store) is queued again.
func (s *starter) repeat(ctx context.Context, req StartRequest, run Run) (StartResult, error) {
	if err := CheckRepeat(req, run); err != nil {
		return StartResult{}, err
	}
	if run.Status == RunQueued && run.Admitted {
		if _, err := s.Jobs.Enqueue(ctx, AdvanceJob(run.Tenant, run.ID, nil)); err != nil {
			return StartResult{}, err //nolint:wrapcheck // port error passes through
		}
	}
	return StartResult{Run: run}, nil
}

// CheckRepeat refuses (idempotency_key_reused) a request whose key belongs to
// a run made with other inputs.
func CheckRepeat(req StartRequest, run Run) error {
	same, err := sameInputs(req, run)
	if err != nil || same {
		return err
	}
	return Errorf(CodeKeyReused, "key %q already started %s with other inputs", req.IdemKey, run.ID).
		WithDetail("run", string(run.ID)).WithSuggestion("use a new idempotency key for new inputs")
}

// sameInputs compares what the caller gave with what the run was made of:
// the named vars, the trigger's kind, event id and payload. What was left out
// is not compared, so a repeat of the key alone finds its run. The version is
// not an input (a repeat after the flow changed is still a repeat), nor is the
// time.
func sameInputs(req StartRequest, run Run) (bool, error) {
	same := func(given, had any) (bool, error) {
		var out [2][]byte
		for i, v := range []any{given, had} {
			n, err := NormalizeJSON(v)
			if err != nil {
				return false, Wrap(CodeInputInvalid, err)
			}
			if out[i], err = json.Marshal(n); err != nil {
				return false, Wrap(CodeInputInvalid, err)
			}
		}
		return bytes.Equal(out[0], out[1]), nil
	}
	if !req.AnyKind && req.Trigger.Kind != run.Trigger.Kind {
		return false, nil
	}
	if req.Trigger.EventID != "" && req.Trigger.EventID != run.Trigger.EventID {
		return false, nil
	}
	if req.Trigger.Payload != nil {
		if len(req.Trigger.Payload) != len(run.Trigger.Payload) {
			return false, nil
		}
		if len(req.Trigger.Payload) > 0 {
			if ok, err := same(req.Trigger.Payload, run.Trigger.Payload); err != nil || !ok {
				return ok, err
			}
		}
	}
	for k, v := range req.Vars {
		had, ok := run.Vars[k]
		if !ok {
			return false, nil
		}
		if eq, err := same(v, had); err != nil || !eq {
			return eq, err
		}
	}
	return true, nil
}

// keyLocks is a lock per key, dropped when nobody holds or waits for it.
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	sync.Mutex
	users int
}

// lock takes the lock of key and returns its release.
func (k *keyLocks) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyLock{}
	}
	l := k.m[key]
	if l == nil {
		l = &keyLock{}
		k.m[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.users--; l.users == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
