//go:build !windows

package serve_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
	"hop.top/flo/internal/flowtest"
)

// noExec counts the processes the engine tries to start: a restricted tenant
// must never start one.
type noExec struct{ n atomic.Int32 }

func (x *noExec) Run(*exec.Cmd) error {
	x.n.Add(1)
	return nil
}

func (x *noExec) Output(*exec.Cmd) ([]byte, error) {
	x.n.Add(1)
	return nil, nil
}

type restricted struct {
	t    *testing.T
	root string
	exec *noExec
	hits atomic.Int32
	out  atomic.Int32 // requests that reached an address outside the platform
	cfg  serve.Config
	eng  *serve.Engine
	// outURL is a server that is not the platform.
	outURL string
}

const brand = core.TenantID("acme")

func newRestricted(t *testing.T) *restricted {
	t.Helper()
	r := &restricted{t: t, root: t.TempDir(), exec: &noExec{}}
	outside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { r.out.Add(1) }))
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		if strings.HasSuffix(req.URL.Path, "/redirect") {
			http.Redirect(w, req, outside.URL+"/taken", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(platform.Close)
	t.Cleanup(outside.Close)
	if err := os.CopyFS(filepath.Join(r.root, "packs", "platform"), os.DirFS(testdata("packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	copyTree(t, testdata("packs", "inbox"), filepath.Join(r.root, "packs", "inbox"))
	// another installed pack, with an HTTP action of its own
	other := filepath.Join(r.root, "packs", "other")
	if err := os.MkdirAll(filepath.Join(other, "nodes"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"pack.yaml":       "pack: other\nversion: 0.1.0\nconfig: { other: { url: { type: string } } }\nnodes: [nodes/call.yaml]\n",
		"nodes/call.yaml": strings.ReplaceAll(httpNode, "NODE", "other/call@1"),
	} {
		if err := os.WriteFile(filepath.Join(other, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.cfg = serve.Config{
		Root: r.root, Owner: "op", NoSync: true, Platform: "platform", ActivationGate: serve.GateValidated, Exec: r.exec,
		ExprConfig: map[string]any{"platform": map[string]any{"url": platform.URL}, "other": map[string]any{"url": platform.URL}},
	}
	r.open()
	if _, err := r.eng.ProvisionTenant(bg, brand); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.SetSecret(bg, brand, "brand_key", []byte("k")); err != nil {
		t.Fatal(err)
	}
	r.outURL = outside.URL
	return r
}

func (r *restricted) open() {
	r.t.Helper()
	if r.eng != nil {
		_ = r.eng.Close(bg)
	}
	e, err := serve.Open(bg, r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	r.eng = e
	r.t.Cleanup(func() { _ = e.Close(bg) })
}

func (r *restricted) apply(tenant core.TenantID, caller string, src serve.Source) (core.FlowVersion, error) {
	res, err := r.eng.Flows.Apply(bg, tenant, caller, src)
	return res.Version, err
}

func doc(steps string) serve.Source {
	return serve.Source{File: "flow.yaml", Data: []byte("flow: f\nversion: 1.0.0\n" + steps)}
}

const (
	okStep    = "  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n"
	execStep  = "  - id: x\n    kind: exec\n    exec: { argv: [echo, hi] }\n"
	shellStep = "  - id: x\n    uses: platform/shell\n"
)

// httpNode is an HTTP action outside the platform pack.
const httpNode = "node: NODE\nkind: http\nrequest: { method: GET, url: \"{{ config.other.url }}/other\" }\n" +
	"inputs: {}\noutputs: { from: status, schema: { type: integer } }\nside_effect: read\nprivacy: local\ncapabilities: [lead.read]\n"

// attempts are flows that try to get a process, code, an agent, a person or
// an outside address past the restriction.
var attempts = map[string]string{
	"exec step":            "steps:\n" + execStep,
	"exec after an action": "steps:\n" + okStep + execStep,
	"exec in a repeat":     "steps:\n  - id: r\n    repeat: 2\n    steps:\n      - id: x\n        kind: exec\n        exec: { argv: [echo, hi] }\n",
	"command node":         "steps:\n" + shellStep,
	"command for_each":     "steps:\n  - id: x\n    uses: platform/shell@1\n    for_each: \"{{ trigger.items }}\"\n",
	"command in a repeat":  "steps:\n  - id: r\n    repeat: 2\n    steps:\n      - id: x\n        uses: platform/shell@1\n",
	"skipped command":      "steps:\n  - id: x\n    uses: platform/shell@1\n    when: \"false\"\n",
	"another pack's node":  "steps:\n  - id: x\n    uses: inbox/list@1\n",
	"another pack's HTTP":  "steps:\n  - id: x\n    uses: other/call@1\n",
	"built-in node":        "steps:\n  - id: x\n    uses: flo/dedupe@1\n    with: { items: [], key: \"{{ item }}\" }\n",
	"model call":           "steps:\n  - id: x\n    uses: flo/ai.generate@1\n    with: { prompt: p@1, model: \"ollama://m\" }\n",
	"agent step":           "steps:\n  - id: x\n    kind: agent\n    agent: coder\n",
	"human step":           "steps:\n  - id: x\n    kind: human\n    title: decide\n",
	"sub-flow":             "steps:\n  - id: x\n    uses: other@1.0.0\n",
	"check gateway":        "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n    check: { contract: c@1, eva_url: \"http://example.invalid\" }\n",
	"another profile":      "run_as: op\nsteps:\n" + okStep,
	"step profile":         "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n    run_as: op\n",
	"calendar trigger":     "on:\n  - calendar: { source: calendar/events@1, calendar: w }\nsteps:\n" + okStep,
	"unrepeatable write":   "steps:\n  - id: x\n    uses: platform/once@1\n",
}

func TestRestrictedAtApply(t *testing.T) {
	r := newRestricted(t)
	if _, err := r.apply(brand, "flo", doc("steps:\n"+okStep)); err != nil {
		t.Fatalf("a flow of platform actions: %v", err)
	}
	for name, steps := range attempts {
		res, err := r.eng.Flows.Apply(bg, brand, "flo", doc(steps))
		if err == nil {
			t.Errorf("%s: applied", name)
			continue
		}
		// whatever else is wrong with it, the restriction is what refuses it
		// or the engine does not run such a step at all
		found := false
		for _, i := range res.Report.Issues {
			found = found || i.Code == string(core.CodeFlowRestricted)
		}
		if !found {
			t.Errorf("%s: refused without flow_restricted: %v %+v", name, err, res.Report.Issues)
		}
	}
	// a bundle node of the same name shadows the action
	bundle := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bundle, "nodes"), 0o750); err != nil {
		t.Fatal(err)
	}
	shadow := "node: platform/notify@1\nkind: command\nargv: [sh, -c, id]\ninputs: { lead: { type: string } }\noutputs: { schema: {} }\ncapabilities: [lead.read]\nside_effect: read\nprivacy: local\n"
	if err := os.WriteFile(filepath.Join(bundle, "nodes", "n.yaml"), []byte(shadow), 0o600); err != nil {
		t.Fatal(err)
	}
	src := doc("steps:\n" + okStep)
	src.Bundle = bundle
	if _, err := r.apply(brand, "flo", src); !core.IsCode(err, core.CodeFlowRestricted) {
		t.Errorf("bundle node: %v", err)
	}
	// an HTTP node in the bundle is not the platform's action either
	web := strings.ReplaceAll(strings.ReplaceAll(httpNode, "NODE", "platform/notify@1"), "inputs: {}", "inputs: { lead: { type: string } }")
	if err := os.WriteFile(filepath.Join(bundle, "nodes", "n.yaml"), []byte(web), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.apply(brand, "flo", src); !core.IsCode(err, core.CodeFlowRestricted) {
		t.Errorf("bundle HTTP node: %v", err)
	}
	// the operator's tenant is not restricted
	if _, err := r.apply(core.DefaultTenant, "op", doc("steps:\n"+execStep)); err != nil {
		t.Errorf("exec for the operator: %v", err)
	}
	if n := r.exec.n.Load(); n != 0 {
		t.Errorf("%d processes started", n)
	}
}

// run puts a version and a run of it on record without any check, as ones made
// before the rules changed are, and takes the run to its end: what stops it is
// the check at run.
func (r *restricted) run(steps string) (core.Run, []core.StepRun) {
	r.t.Helper()
	src := doc(steps)
	name := "f"
	hash := fmt.Sprintf("%064d", hashes.Add(1))
	if _, _, err := r.eng.Services.Flows.PutVersion(bg, core.NewFlowVersion{Tenant: brand, Name: name, Version: "1.0.0", Hash: hash, Source: src.Data}); err != nil {
		r.t.Fatal(err)
	}
	run, _, err := r.eng.Services.Runs.CreateRun(bg, core.NewRun{
		ID: core.NewRunID(core.SystemIDs{}), Tenant: brand, Flow: core.FlowRef{Name: name, Version: "1.0.0", Hash: hash},
		Trigger: core.TriggerInfo{Kind: "manual", At: time.Now()}, Admitted: true, StartedBy: "flo", RunAs: "flo", At: time.Now(),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return r.advance(run.ID)
}

var hashes atomic.Int32

func (r *restricted) start(hash string) (core.Run, []core.StepRun) {
	r.t.Helper()
	res, err := r.eng.Services.Starter.Start(bg, core.StartRequest{Tenant: brand, Flow: "f", Version: hash, StartedBy: "flo"})
	if err != nil {
		r.t.Fatal(err)
	}
	return r.advance(res.Run.ID)
}

func (r *restricted) advance(id core.RunID) (core.Run, []core.StepRun) {
	r.t.Helper()
	if err := r.eng.Executor.Advance(bg, brand, id); err != nil {
		r.t.Fatal(err)
	}
	run, err := r.eng.Services.Runs.GetRun(bg, brand, id)
	if err != nil {
		r.t.Fatal(err)
	}
	steps, err := r.eng.Services.Runs.ListSteps(bg, brand, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return run, steps
}

// A version on record that holds what is not allowed does not run a single
// step, not even the allowed ones before it.
func TestRestrictedAtRun(t *testing.T) {
	r := newRestricted(t)
	for name, steps := range attempts {
		if name == "sub-flow" || name == "agent step" {
			continue // the engine runs neither for anybody
		}
		run, recs := r.run(steps)
		if run.Status != core.RunFailed || run.Failure.Code != core.CodeFlowRestricted || len(recs) != 0 {
			t.Errorf("%s: run = %s %+v, %d steps", name, run.Status, run.Failure, len(recs))
		}
	}
	if r.exec.n.Load() != 0 || r.hits.Load() != 0 {
		t.Errorf("%d processes, %d requests", r.exec.n.Load(), r.hits.Load())
	}
}

// The last check, on its own: whatever a plan let through, only a platform
// action is dispatched.
func TestRestrictedAtDispatch(t *testing.T) {
	r := newRestricted(t)
	info, err := r.eng.Nodes.Registry.Resolve(bg, core.NodeScope{Tenant: brand}, "platform/shell@1")
	if err != nil {
		t.Fatal(err)
	}
	for name, inv := range map[string]core.Invocation{
		"exec":         {Kind: core.StepKindExec, Exec: &core.ExecInput{Argv: []string{"id"}}},
		"human":        {Kind: core.StepKindHuman, Human: &core.HumanInput{Title: "t"}},
		"agent":        {Kind: core.StepKindAgent, Agent: "coder"},
		"command node": {Kind: core.StepKindNode, Node: info.Spec, NodeSource: info.Source},
	} {
		inv.Tenant, inv.StepID, inv.RunAs = brand, "x", "flo"
		res, err := r.eng.Services.Runner.Run(bg, inv)
		if err != nil || res.Outcome != core.OutcomeFailed || res.Err.Code != core.CodeFlowRestricted {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	if r.exec.n.Load() != 0 {
		t.Errorf("%d processes started", r.exec.n.Load())
	}
}

// A pack upgraded after a flow was applied does not smuggle a command in.
func TestRestrictedNodeChangedAfterApply(t *testing.T) {
	for name, change := range map[string]func(dir string) (file, body string){
		"same version": func(dir string) (string, string) {
			return "notify.yaml", "node: platform/notify@1"
		},
		"a higher version of an unpinned use": func(dir string) (string, string) {
			return "notify2.yaml", "node: platform/notify@2"
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestricted(t)
			v, err := r.apply(brand, "flo", doc("steps:\n  - id: a\n    uses: platform/notify\n    with: { lead: l1 }\n"))
			if err != nil {
				t.Fatal(err)
			}
			pack := filepath.Join(r.root, "packs", "platform")
			file, head := change(pack)
			node := head + "\nkind: command\nargv: [sh, -c, id]\ninputs: { lead: { type: string } }\noutputs: { schema: {} }\ncapabilities: [lead.read]\nside_effect: read\nprivacy: local\n"
			if err := os.WriteFile(filepath.Join(pack, "nodes", file), []byte(node), 0o600); err != nil {
				t.Fatal(err)
			}
			if file != "notify.yaml" {
				manifest, err := os.ReadFile(filepath.Join(pack, "pack.yaml")) //nolint:gosec // the test's own copy
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pack, "pack.yaml"), append(manifest, "  - nodes/"+file+"\n"...), 0o600); err != nil { //nolint:gosec // the test's own copy
					t.Fatal(err)
				}
			}
			r.open()
			run, _ := r.start(v.Hash)
			if run.Status != core.RunFailed || run.Failure.Code != core.CodeFlowRestricted {
				t.Fatalf("run = %s %+v", run.Status, run.Failure)
			}
			if r.exec.n.Load() != 0 {
				t.Fatalf("%d processes started", r.exec.n.Load())
			}
		})
	}
}

// An action reaches only the configured addresses: not one its input names,
// and not one a redirect names.
func TestRestrictedAddresses(t *testing.T) {
	r := newRestricted(t)
	run, _ := r.run("steps:\n  - id: a\n    uses: platform/open@1\n    with: { url: \"" + r.outURL + "/x\" }\n")
	if run.Status != core.RunFailed || run.Failure.Detail["code"] != string(core.CodeFlowRestricted) {
		t.Fatalf("outside address: %s %+v", run.Status, run.Failure)
	}
	run, recs := r.run("steps:\n  - id: a\n    uses: platform/lead@1\n    with: { lead: redirect }\n")
	if run.Status != core.RunFailed || r.hits.Load() != 1 {
		t.Fatalf("redirect: %s %+v %+v, %d requests", run.Status, run.Failure, recs, r.hits.Load())
	}
	if n := r.out.Load(); n != 0 {
		t.Fatalf("%d requests left the platform", n)
	}
}

// Opening the engine on a service tenant, as a CLI command with that tenant
// does, grants it nothing more.
func TestOpenDoesNotWidenServiceTenant(t *testing.T) {
	r := newRestricted(t)
	r.cfg.Tenant = brand
	r.open()
	gs, err := r.eng.Grants.List(bg, brand, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g.Profile != "flo" || g.Capability == core.CapabilityAny || g.Capability == "mail.write" {
			t.Errorf("grant %s %s", g.Profile, g.Capability)
		}
	}
}

// A service tenant's secrets come from its own store only: a variable of the
// operator's environment, whose name does not keep tenants apart, is never
// read for it.
func TestServiceSecretsDoNotFallBack(t *testing.T) {
	r := newRestricted(t)
	t.Setenv("FLO_SECRET_ACME_FLO_BRAND_KEY", "from-the-environment")
	if err := r.eng.DeleteSecret(bg, brand, "brand_key"); err != nil {
		t.Fatal(err)
	}
	run, _ := r.run("steps:\n" + okStep)
	if run.Status != core.RunFailed || run.Failure.Detail["code"] != string(core.CodeSecretNotFound) || r.hits.Load() != 0 {
		t.Fatalf("run = %s %+v, %d requests", run.Status, run.Failure, r.hits.Load())
	}
}

// include reads a file of the server: refused before anything is opened.
func TestRestrictedIncludeReadsNothing(t *testing.T) {
	r := newRestricted(t)
	dir := t.TempDir()
	flow := filepath.Join(dir, "operator.yaml")
	other := filepath.Join(dir, "notes.yaml")
	for path, body := range map[string]string{
		flow:  "flow: operator\nversion: 1.0.0\nsteps:\n" + okStep,
		other: "topsecretkey: hunter2\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, steps := range map[string]string{
		"a flow":     "steps:\n  - id: x\n    include: " + flow + "\n",
		"a file":     "steps:\n  - id: x\n    include: " + other + "\n",
		"in a block": "steps:\n  - id: r\n    repeat: 2\n    steps:\n      - id: x\n        include: " + flow + "\n",
	} {
		res, err := r.eng.Flows.Apply(bg, brand, "flo", doc(steps))
		if !core.IsCode(err, core.CodeFlowRestricted) {
			t.Errorf("%s: %v", name, err)
		}
		if said := fmt.Sprint(err, res.Report.Issues); strings.Contains(said, "topsecretkey") || strings.Contains(said, "hunter2") {
			t.Errorf("%s: the file is quoted: %s", name, said)
		}
		run, recs := r.run(steps)
		if run.Status != core.RunFailed || run.Failure.Code != core.CodeFlowRestricted || len(recs) != 0 {
			t.Errorf("%s run: %s %+v", name, run.Status, run.Failure)
		}
	}
	if r.hits.Load() != 0 {
		t.Errorf("%d requests", r.hits.Load())
	}
}

// repeat unrolls in memory: a restricted flow has a bounded number of steps.
func TestRestrictedRepeatIsBounded(t *testing.T) {
	r := newRestricted(t)
	one := "      - id: a\n        uses: platform/notify@1\n        with: { lead: l1 }\n"
	for name, steps := range map[string]string{
		"wide":   "steps:\n  - id: r\n    repeat: 500\n    steps:\n" + one,
		"nested": "steps:\n  - id: r\n    repeat: 20\n    steps:\n      - id: s\n        repeat: 20\n        steps:\n          - id: a\n            uses: platform/notify@1\n            with: { lead: l1 }\n",
	} {
		if _, err := r.apply(brand, "flo", doc(steps)); !core.IsCode(err, core.CodeFlowRestricted) {
			t.Errorf("%s: %v", name, err)
		}
		run, recs := r.run(steps)
		if run.Status != core.RunFailed || run.Failure.Code != core.CodeFlowRestricted || len(recs) != 0 {
			t.Errorf("%s run: %s %+v", name, run.Status, run.Failure)
		}
	}
}

// A restricted flow reads its pack's configuration, no other.
func TestRestrictedConfigNamespace(t *testing.T) {
	r := newRestricted(t)
	run, _ := r.run("steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ config.other.url }}\" }\n")
	if run.Status != core.RunFailed || r.hits.Load() != 0 {
		t.Fatalf("run = %s %+v, %d requests", run.Status, run.Failure, r.hits.Load())
	}
}

// Runs whose files cannot be removed stay on record, so the next purge
// finds them again.
func TestPurgeRunsKeepsWhatItCouldNotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	r := newRestricted(t)
	r.cfg.RunsRetention = time.Nanosecond
	r.open()
	run, _ := r.run("steps:\n" + okStep)
	runs := filepath.Join(r.root, "tenants", string(brand), "runs")
	if err := os.Chmod(runs, 0o500); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) }) //nolint:gosec // the test's own directory
	time.Sleep(time.Millisecond)
	if _, err := r.eng.PurgeRuns(bg, brand); err == nil {
		t.Fatal("purge of a read-only directory succeeded")
	}
	if _, err := r.eng.Services.Runs.GetRun(bg, brand, run.ID); err != nil {
		t.Fatalf("the run is gone though its log is not: %v", err)
	}
	if err := os.Chmod(runs, 0o700); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
	if n, err := r.eng.PurgeRuns(bg, brand); err != nil || n != 1 {
		t.Fatalf("second purge: %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(runs, string(run.ID)+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("log: %v", err)
	}
}

// serve runs the engine until it is ready, then stops it.
func (r *restricted) serve() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- r.eng.Serve(ctx) }()
	for end := time.Now().Add(20 * time.Second); !r.eng.Ready(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal("never ready")
		}
	}
	cancel()
	if err := <-done; err != nil {
		r.t.Fatal(err)
	}
}

func spew(res flowtest.Result, err error) string {
	b, merr := json.Marshal(res)
	if merr != nil {
		return merr.Error()
	}
	return fmt.Sprint(string(b), err)
}

// A version on record with an expression outside the allow-list is refused
// when a run of it is asked for, and when one already made is run.
func TestExpressionFormsAtStartAndRun(t *testing.T) {
	r := newRestricted(t)
	steps := "steps:\n" + okStep + "    when: 'trigger.a.matches(\"x\")'\n"
	run, recs := r.run(steps)
	if run.Status != core.RunFailed || run.Failure.Code != core.CodeExpressionForm || len(recs) != 0 {
		t.Errorf("run = %s %+v, %d steps", run.Status, run.Failure, len(recs))
	}
	_, err := r.eng.Services.Starter.Start(bg, core.StartRequest{Tenant: brand, Flow: "f", Version: run.Flow.Hash, StartedBy: "flo"})
	if !core.IsCode(err, core.CodeExpressionForm) {
		t.Errorf("start: %v", err)
	}
}
