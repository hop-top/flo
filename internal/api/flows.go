package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
	"hop.top/flo/spec"
	specrun "hop.top/flo/spec/run"
)

const (
	maxDocument = 256 << 10
	maxFlowName = 128
	maxNames    = 50
	// flowPage is the default and the largest page of the flow list.
	flowPage = 50
	flowTag  = "f1:"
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
}

func (s *Server) applyFlow(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	var in struct {
		Document string `json:"document"`
	}
	if err := decode(r, &in, false); err != nil {
		return 0, nil, err
	}
	if in.Document == "" || len(in.Document) > maxDocument {
		return 0, nil, core.Errorf(core.CodeUsage, "document: want 1 to %d bytes", maxDocument)
	}
	// A single document: no bundle, so nothing is read from the server's disk.
	src := serve.Source{File: "flow.yaml", Data: []byte(in.Document)}
	if f, err := spec.ParseFlow(bytes.NewReader(src.Data), src.File); err == nil && len(f.Name) > maxFlowName {
		return 0, nil, core.Errorf(core.CodeUsage, "flow name: at most %d characters", maxFlowName)
	}
	res, err := s.eng.Flows.Apply(ctx, t, s.eng.Config.Engine, src)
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

// flow builds the summary of one flow from its versions, newest first.
func flow(name string, vs []core.FlowVersion) flowView {
	out := flowView{Name: name, State: "draft", Latest: viewVersion(vs[0]), Triggers: []string{}, Actions: []string{}}
	shown := vs[0]
	live := slices.IndexFunc(vs, func(v core.FlowVersion) bool { return v.State == core.FlowActive })
	if live < 0 {
		live = slices.IndexFunc(vs, func(v core.FlowVersion) bool { return v.State == core.FlowPaused })
	}
	if live >= 0 {
		shown = vs[live]
		v := viewVersion(shown)
		out.Live, out.State = &v, string(shown.State)
	}
	f, err := spec.ParseFlow(bytes.NewReader(shown.Source), name+".yaml")
	if err != nil {
		return out // a stored version that no longer parses has no parts to show
	}
	if set, err := specrun.Decode(f); err == nil {
		for _, tr := range set.Triggers {
			if k := string(tr.Kind); !slices.Contains(out.Triggers, k) {
				out.Triggers = append(out.Triggers, k)
			}
		}
	}
	var walk func([]spec.Step)
	walk = func(ss []spec.Step) {
		for i := range ss {
			if u := ss[i].Uses; u != "" && !slices.Contains(out.Actions, u) {
				out.Actions = append(out.Actions, u)
			}
			walk(ss[i].Steps)
		}
	}
	walk(f.Steps)
	return out
}

func (s *Server) flowSummary(ctx context.Context, t core.TenantID, name string) (flowView, error) {
	vs, err := s.eng.Services.Flows.ListVersions(ctx, t, name)
	if err != nil {
		return flowView{}, err //nolint:wrapcheck // *core.Error
	}
	return flow(name, vs), nil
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
	all, err := s.eng.Services.Flows.ListFlows(ctx, t)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // *core.Error
	}
	var names []string
	for _, f := range all {
		if f.Name > after {
			names = append(names, f.Name)
		}
	}
	slices.Sort(names)
	if len(names) <= limit {
		return names, nil, nil
	}
	names = names[:limit]
	c := base64.RawURLEncoding.EncodeToString([]byte(flowTag + names[limit-1]))
	return names, &c, nil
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
