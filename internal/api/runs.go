package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/spec"
	specrun "hop.top/flo/spec/run"
)

const (
	defaultPage = 50
	maxPage     = 100
	maxKey      = 200
	cursorTag   = "r1:"
)

type failureView struct {
	Code    string `json:"code"`
	Class   string `json:"class"`
	Message string `json:"message"`
	Step    string `json:"step,omitempty"`
}

// viewFailure names the step's own code: a run that failed with a step is
// stored as run_failed with the step in its detail.
func viewFailure(f *core.Failure, step string) *failureView {
	if f == nil {
		return nil
	}
	out := &failureView{Code: string(f.Code), Class: string(f.Transience), Message: f.Message, Step: step}
	if s, ok := f.Detail["step"].(string); ok {
		out.Step = s
	}
	if c, ok := f.Detail["code"].(string); ok && f.Code == core.CodeRunFailed {
		out.Code = c
	}
	if c, ok := f.Detail["class"].(string); ok {
		out.Class = c
	}
	if out.Class == "" {
		out.Class = string(core.TransienceUnknown)
	}
	return out
}

type flowRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Hash    string `json:"hash"`
}

type triggerView struct {
	Kind    string    `json:"kind"`
	EventID string    `json:"event_id,omitempty"`
	At      time.Time `json:"at"`
}

type runView struct {
	ID              core.RunID     `json:"id"`
	Flow            flowRef        `json:"flow"`
	Status          core.RunStatus `json:"status"`
	Trigger         triggerView    `json:"trigger"`
	IdemKey         string         `json:"idempotency_key,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
	StartedAt       *time.Time     `json:"started_at"`
	FinishedAt      *time.Time     `json:"finished_at"`
	CancelRequested bool           `json:"cancel_requested"`
	Failure         *failureView   `json:"failure"`
	// RetryPossible is false: flo does not retry a finished run.
	RetryPossible bool `json:"retry_possible"`
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func viewRun(r core.Run) runView {
	return runView{
		ID: r.ID, Flow: flowRef{Name: r.Flow.Name, Version: r.Flow.Version, Hash: r.Flow.Hash}, Status: r.Status,
		Trigger: triggerView{Kind: string(r.Trigger.Kind), EventID: r.Trigger.EventID, At: r.Trigger.At.UTC()},
		IdemKey: r.IdemKey, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
		StartedAt: utc(r.StartedAt), FinishedAt: utc(r.FinishedAt), CancelRequested: r.CancelRequested,
		Failure: viewFailure(r.Failure, ""),
	}
}

type stepView struct {
	ID         core.StepRunID  `json:"id"`
	Step       string          `json:"step"`
	Index      *int            `json:"index,omitempty"`
	Action     string          `json:"action,omitempty"`
	Status     core.StepStatus `json:"status"`
	Reason     core.StepReason `json:"reason,omitempty"`
	Attempts   int             `json:"attempts"`
	StartedAt  *time.Time      `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	Failure    *failureView    `json:"failure"`
}

type startBody struct {
	IdemKey string                     `json:"idempotency_key"`
	Vars    map[string]json.RawMessage `json:"vars"`
	Trigger struct {
		Kind    string         `json:"kind"`
		EventID string         `json:"event_id"`
		Payload map[string]any `json:"payload"`
	} `json:"trigger"`
}

type started struct {
	Run     *runView `json:"run"`
	Created bool     `json:"created"`
	Skipped bool     `json:"skipped"`
}

func (s *Server) startRun(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	var in startBody
	if err := decode(r, &in, false); err != nil {
		return 0, nil, err
	}
	if in.IdemKey == "" || len(in.IdemKey) > maxKey || len(in.Trigger.EventID) > maxKey {
		return 0, nil, core.Errorf(core.CodeUsage, "idempotency_key is required; it and trigger.event_id have at most %d bytes", maxKey)
	}
	kind := specrun.TriggerKind(in.Trigger.Kind)
	anyKind := kind == ""
	switch kind {
	case "":
		kind = specrun.TriggerManual
	case specrun.TriggerManual, specrun.TriggerEvent:
	default:
		return 0, nil, core.New(core.CodeUsage, "trigger.kind: want manual or event")
	}
	name := r.PathValue("flow")
	vars, bound, err := s.bindVars(ctx, t, name, in)
	if err != nil {
		return 0, nil, err
	}
	payload := in.Trigger.Payload
	if payload != nil {
		v, err := core.NormalizeJSON(payload)
		if err != nil {
			return 0, nil, core.Wrap(core.CodeInputInvalid, err)
		}
		payload, _ = v.(map[string]any)
	}
	res, err := s.eng.Services.Starter.Start(ctx, core.StartRequest{
		Tenant: t, Flow: name, Expect: bound, Vars: vars, IdemKey: in.IdemKey, StrictKey: true, StartedBy: s.eng.Config.Engine, AnyKind: anyKind,
		Trigger: core.TriggerInfo{Kind: kind, EventID: in.Trigger.EventID, Payload: payload},
	})
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	out := started{Created: res.Created, Skipped: res.Skipped}
	if !res.Skipped {
		v := viewRun(res.Run)
		out.Run = &v
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	return status, out, nil
}

// bindVars types the vars by the version the run has, or will have: the run
// the key already made, else the active one. Without either it binds nothing
// and the start says why.
func (s *Server) bindVars(ctx context.Context, t core.TenantID, name string, in startBody) (vars map[string]any, hash string, err error) {
	var v core.FlowVersion
	run, ok, err := s.eng.Services.Runs.LookupIdem(ctx, t, name, in.IdemKey)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // *core.Error
	}
	if ok {
		v, err = s.eng.Services.Flows.GetVersion(ctx, t, name, run.Flow.Hash)
	} else {
		v, err = s.eng.Services.Flows.Active(ctx, t, name)
	}
	// The flow of a run on record may have been deleted since: the key alone
	// still finds its run.
	if ok && len(in.Vars) == 0 && core.IsCode(err, core.CodeFlowNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err //nolint:wrapcheck // *core.Error
	}
	f, err := spec.ParseFlow(bytes.NewReader(v.Source), v.Name+".yaml")
	if err != nil {
		return nil, "", core.Wrap(core.CodeInvalidFlow, err)
	}
	text := make(map[string]string, len(in.Vars))
	for k, raw := range in.Vars {
		var str string
		if json.Unmarshal(raw, &str) == nil {
			text[k] = str
		} else {
			text[k] = string(raw)
		}
	}
	if ok {
		// A repeat is compared on what it gives: nothing is filled in.
		vars, err = specrun.CoerceGiven(f, text)
	} else {
		vars, err = specrun.ResolveVars(f, text)
	}
	if err != nil {
		return nil, "", core.Wrap(core.CodeInvalidVar, err)
	}
	return vars, v.Hash, nil
}

func encodeCursor(seq int64) *string {
	if seq == 0 {
		return nil
	}
	c := base64.RawURLEncoding.EncodeToString([]byte(cursorTag + strconv.FormatInt(seq, 10)))
	return &c
}

func decodeCursor(c string) (int64, error) {
	bad := core.New(core.CodeUsage, "cursor: not a cursor of this API")
	if c == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, bad
	}
	rest, ok := strings.CutPrefix(string(b), cursorTag)
	n, err := strconv.ParseInt(rest, 10, 64)
	if !ok || err != nil || n < 1 {
		return 0, bad
	}
	return n, nil
}

func (s *Server) listRuns(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	q := r.URL.Query()
	f := core.RunFilter{Flow: q.Get("flow"), Limit: defaultPage}
	for _, st := range q["status"] {
		if !core.RunStatus(st).Valid() {
			return 0, nil, core.New(core.CodeUsage, "status: not a run status")
		}
		if !slices.Contains(f.Statuses, core.RunStatus(st)) {
			f.Statuses = append(f.Statuses, core.RunStatus(st))
		}
	}
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > maxPage {
			return 0, nil, core.Errorf(core.CodeUsage, "limit: want 1 to %d", maxPage)
		}
		f.Limit = n
	}
	before, err := decodeCursor(q.Get("cursor"))
	if err != nil {
		return 0, nil, err
	}
	runs, next, err := s.eng.Store.PageRuns(ctx, t, f, before)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	out := []runView{}
	for _, run := range runs {
		out = append(out, viewRun(run))
	}
	return http.StatusOK, map[string]any{"runs": out, "next_cursor": encodeCursor(next)}, nil
}

func runID(r *http.Request) (core.RunID, error) {
	id, err := core.ParseRunID(r.PathValue("run"))
	if err != nil {
		return "", core.New(core.CodeRunNotFound, "run not found")
	}
	return id, nil
}

func (s *Server) getRun(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	id, err := runID(r)
	if err != nil {
		return 0, nil, err
	}
	run, err := s.eng.Services.Runs.GetRun(ctx, t, id)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	recs, err := s.eng.Services.Runs.ListSteps(ctx, t, id)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	steps := []stepView{}
	for _, rec := range recs {
		v := stepView{
			ID: rec.ID, Step: rec.StepID, Action: rec.Node, Status: rec.Status, Reason: rec.Reason, Attempts: len(rec.Attempts),
			StartedAt: utc(rec.StartedAt), FinishedAt: utc(rec.FinishedAt), Failure: viewFailure(rec.Failure, rec.StepID),
		}
		if rec.Element != nil {
			v.Index = &rec.Element.Index
		}
		steps = append(steps, v)
	}
	return http.StatusOK, struct {
		runView
		Steps []stepView `json:"steps"`
	}{viewRun(run), steps}, nil
}

func (s *Server) cancelRun(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	id, err := runID(r)
	if err != nil {
		return 0, nil, err
	}
	run, err := s.eng.Services.Runs.GetRun(ctx, t, id)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	if !run.Status.Terminal() {
		if run, err = s.eng.Services.Runs.RequestCancel(ctx, t, id); err != nil {
			return 0, nil, err //nolint:wrapcheck // *core.Error
		}
		if !run.Status.Terminal() {
			if err := s.eng.Services.Resumer.Resume(ctx, t, id); err != nil {
				return 0, nil, err //nolint:wrapcheck // *core.Error
			}
		}
	}
	return http.StatusOK, viewRun(run), nil
}
