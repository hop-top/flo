package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

const (
	maxFlowName = 128
	maxVersion  = 64
	maxNames    = 50
	// flowPage is the default and the largest page of the flow list.
	flowPage = 50
	flowTag  = "f1:"
	fireTag  = "e1:"
)

type versionView struct {
	Hash      string         `json:"hash"`
	Version   string         `json:"version"`
	State     core.FlowState `json:"state"`
	CreatedAt time.Time      `json:"created_at"`
}

func viewVersion(v core.FlowVersion) versionView {
	return versionView{Hash: v.Hash, Version: v.Version, State: v.State, CreatedAt: v.CreatedAt.UTC()}
}

type flowView struct {
	Name     string       `json:"name"`
	State    string       `json:"state"`
	Latest   versionView  `json:"latest"`
	Live     *versionView `json:"live"`
	Triggers []string     `json:"triggers"`
	Actions  []string     `json:"actions"`
	// Installed: the version shown is an installed template; else it does
	// not run.
	Installed bool `json:"installed"`
}

// applyFlow takes a template by name: a service tenant's flows are the
// installed ones, and it gives values only.
func (s *Server) applyFlow(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	var in struct {
		Template string         `json:"template"`
		Version  string         `json:"version"`
		Values   map[string]any `json:"values"`
	}
	if err := decode(r, &in, false); err != nil {
		return 0, nil, err
	}
	if in.Template == "" || len(in.Template) > maxFlowName || in.Version == "" || len(in.Version) > maxVersion {
		return 0, nil, core.New(core.CodeUsage, "template and version are required")
	}
	res, err := s.eng.ApplyTemplate(ctx, t, in.Template, in.Version, in.Values)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	warnings := []serve.Issue{}
	warnings = append(warnings, res.Report.Issues...)
	return status, map[string]any{
		"flow": res.Version.Name, "version": viewVersion(res.Version), "created": res.Created, "warnings": warnings,
	}, nil
}

// flowSummary is one flow's summary. No stored document is read for it.
func (s *Server) flowSummary(ctx context.Context, t core.TenantID, name string) (flowView, error) {
	vs, err := s.eng.Store.VersionsWithoutDocuments(ctx, t, name)
	if err != nil {
		return flowView{}, err //nolint:wrapcheck // *core.Error
	}
	shown, _ := core.ChooseVersion(vs, "")
	out := flowView{Name: name, State: "draft", Latest: viewVersion(shown)}
	live := slices.IndexFunc(vs, func(v core.FlowVersion) bool { return v.State == core.FlowActive })
	if live < 0 {
		live = slices.IndexFunc(vs, func(v core.FlowVersion) bool { return v.State == core.FlowPaused })
	}
	if live >= 0 {
		shown = vs[live]
		v := viewVersion(shown)
		out.Live, out.State = &v, string(shown.State)
	}
	d, err := s.eng.Describe(t, shown)
	if err != nil {
		return flowView{}, err //nolint:wrapcheck // *core.Error
	}
	out.Installed, out.Triggers, out.Actions = d.Installed, d.Triggers, d.Actions
	return out, nil
}

func (s *Server) listFlows(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	names := r.URL.Query()["name"]
	if len(names) > maxNames {
		return 0, nil, core.Errorf(core.CodeUsage, "name: at most %d", maxNames)
	}
	var next *string
	if len(names) == 0 {
		page, cursor, err := s.pageFlows(ctx, r, t)
		if err != nil {
			return 0, nil, err
		}
		names, next = page, cursor
	}
	flows, missing := []flowView{}, []string{}
	for _, n := range names {
		v, err := s.flowSummary(ctx, t, n)
		switch {
		case core.IsCode(err, core.CodeFlowNotFound):
			missing = append(missing, n)
		case err != nil:
			return 0, nil, err
		default:
			flows = append(flows, v)
		}
	}
	return http.StatusOK, map[string]any{"flows": flows, "missing": missing, "next_cursor": next}, nil
}

// pageFlows is one page of the tenant's flow names, in name order, and the
// cursor of the next, nil on the last.
func (s *Server) pageFlows(ctx context.Context, r *http.Request, t core.TenantID) ([]string, *string, error) {
	q := r.URL.Query()
	limit := flowPage
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > flowPage {
			return nil, nil, core.Errorf(core.CodeUsage, "limit: want 1 to %d", flowPage)
		}
		limit = n
	}
	after := ""
	if c := q.Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		rest, ok := strings.CutPrefix(string(b), flowTag)
		if err != nil || !ok || rest == "" {
			return nil, nil, core.New(core.CodeUsage, "cursor: not a cursor of this API")
		}
		after = rest
	}
	names, err := s.eng.Store.FlowNames(ctx, t, after, limit+1)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // *core.Error
	}
	if len(names) <= limit {
		return names, nil, nil
	}
	names = names[:limit]
	c := base64.RawURLEncoding.EncodeToString([]byte(flowTag + names[limit-1]))
	return names, &c, nil
}

type fireView struct {
	At         time.Time        `json:"at"`
	RecordedAt time.Time        `json:"recorded_at"`
	Outcome    core.FireOutcome `json:"outcome"`
	Reason     string           `json:"reason,omitempty"`
	Run        core.RunID       `json:"run,omitempty"`
}

// listFires tells what came of a flow's scheduled fires, newest first: those
// that started nothing too.
func (s *Server) listFires(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	name := r.PathValue("flow")
	limit := defaultPage
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > maxPage {
			return 0, nil, core.Errorf(core.CodeUsage, "limit: want 1 to %d", maxPage)
		}
		limit = n
	}
	before, err := decodePosition(fireTag, r.URL.Query().Get("cursor"))
	if err != nil {
		return 0, nil, err
	}
	if _, err := s.eng.Store.VersionsWithoutDocuments(ctx, t, name); err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	fires, next, err := s.eng.Store.PageFires(ctx, t, name, before, limit)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	out := []fireView{}
	for _, f := range fires {
		out = append(out, fireView{At: f.At.UTC(), RecordedAt: f.RecordedAt.UTC(), Outcome: f.Outcome, Reason: f.Reason, Run: f.Run})
	}
	return http.StatusOK, map[string]any{"fires": out, "next_cursor": encodePosition(fireTag, next)}, nil
}

type versionRef struct {
	Version string `json:"version"`
}

func (s *Server) activateFlow(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	return s.setState(ctx, r, t, core.FlowActive)
}

func (s *Server) pauseFlow(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	return s.setState(ctx, r, t, core.FlowPaused)
}

func (s *Server) setState(ctx context.Context, r *http.Request, t core.TenantID, state core.FlowState) (int, any, error) {
	var in versionRef
	if err := decode(r, &in, true); err != nil {
		return 0, nil, err
	}
	name := r.PathValue("flow")
	if state == core.FlowPaused && in.Version != "" {
		// Pausing a version that is not the live one would stop the live
		// version's triggers while leaving it active.
		act, err := s.eng.Services.Flows.Active(ctx, t, name)
		switch {
		case core.IsCode(err, core.CodeFlowNotActive):
		case err != nil:
			return 0, nil, err //nolint:wrapcheck // *core.Error
		case act.Hash != in.Version && act.Version != in.Version:
			return 0, nil, core.Errorf(core.CodeFlowVersionConflict, "flow %s: another version is active", name)
		default:
			in.Version = act.Hash
		}
	}
	res, err := s.eng.Flows.SetState(ctx, t, s.eng.Config.Engine, name, in.Version, state)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	v, err := s.flowSummary(ctx, t, name)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]any{"flow": v, "changed": res.Changed}, nil
}

func (s *Server) deleteFlow(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	return http.StatusNoContent, nil, s.eng.Flows.Delete(ctx, t, r.PathValue("flow"))
}
