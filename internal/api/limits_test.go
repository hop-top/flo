//go:build !windows

package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hop.top/kit/go/core/identity"
	secretlocal "hop.top/kit/go/storage/secret/local"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/api"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// flowOf is a flow "f" of the given steps.
func flowOf(rest string) string { return "flow: f\nversion: 1.0.0\n" + rest }

const notifyStep = "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ trigger.lead }}\" }\n"

// begin starts a run of flow f and returns its id.
func (r *rig) begin(tenant, key, lead string) string {
	r.t.Helper()
	return r.want(201, "POST", "/v1/tenants/"+tenant+"/flows/f/runs", start(key, lead)).str("run", "id")
}

func (r *rig) status(tenant, run string) string {
	r.t.Helper()
	return r.want(200, "GET", "/v1/tenants/"+tenant+"/runs/"+run, nil).str("status")
}

// healthy shows another tenant's run is served within the time given.
func (r *rig) healthy(key string, within time.Duration) {
	r.t.Helper()
	began := time.Now()
	id := r.begin("other", key, "l1")
	r.until("the other tenant's run", func() bool { return r.status("other", id) == "succeeded" })
	if took := time.Since(began); took > within {
		r.t.Errorf("the other tenant's run took %s, want under %s", took, within)
	}
}

func grown(n int) string {
	return `"aaaaaaaaaa"` + strings.Repeat(`.replace("a", "aaaaaaaaaa")`, n)
}

// An expression over the limit is refused at apply, at start or by the run,
// with its own code, and the process serves on.
func TestExpressionLimits(t *testing.T) {
	r := newRig(t)
	r.install("other", flowOf(notifyStep))
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	r.want(204, "PUT", "/v1/tenants/acme/secrets/brand_key", map[string]any{"value": "key-of-acme"})

	constant := flowOf("steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: '{{ " + grown(9) + " }}' }\n")
	if x := r.want(422, "POST", "/v1/tenants/acme/flows", map[string]any{"document": constant}); x.code() != "expression_limit" {
		t.Fatalf("apply = %s", x.Raw)
	}

	// 10 MB: within what the CLI allows, over what a service tenant may
	mine := flowOf("steps:\n  - id: a\n    uses: platform/notify@1\n    when: 'size(" + grown(6) + ") > 0'\n    with: { lead: l1 }\n")
	if x := r.want(422, "POST", "/v1/tenants/acme/flows", map[string]any{"document": mine}); x.code() != "expression_limit" {
		t.Fatalf("apply over the service limit = %s", x.Raw)
	}

	// read from the trigger, it can only be told when it runs
	times := func(n int) string { return `trigger.lead` + strings.Repeat(`.replace("a", "aaaaaaaaaa")`, n) }
	grow := times(9)
	at := map[string]string{
		"when":    "    when: 'size(" + times(6) + ") > 0'\n    with: { lead: l1 }\n",
		"with":    "    with: { lead: '{{ " + grow + " }}' }\n",
		"items":   "    for_each: '{{ lists.range(size(" + grow + ")) }}'\n    with: { lead: l1 }\n",
		"cpu":     "    when: 'lists.range(20000).all(i, lists.range(20000).all(j, i + j >= size(trigger.lead) - 10000000))'\n    with: { lead: l1 }\n",
		"many":    "    with: { lead: '{{ lists.range(10000).map(i, " + times(3) + ").join(\"\") }}' }\n",
		"returns": "    with: { lead: l1 }\nreturns:\n  big: '{{ " + grow + " }}'\n",
	}
	for name, step := range at {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(flowOf("steps:\n  - id: a\n    uses: platform/notify@1\n"+step), "version: 1.0.0", "version: "+name, 1)
			applied := r.want(201, "POST", "/v1/tenants/acme/flows", map[string]any{"document": doc})
			r.want(200, "POST", "/v1/tenants/acme/flows/f/activate", map[string]any{"version": applied.str("version", "hash")})
			x := r.finish("acme", r.begin("acme", name, strings.Repeat("a", 10)))
			if x.str("status") != "failed" || x.str("failure", "code") != "expression_limit" {
				t.Fatalf("run = %s", x.Raw)
			}
		})
	}

	group := flowOf("concurrency: { group: '{{ " + grow + " }}' }\n" + notifyStep)
	applied := r.want(201, "POST", "/v1/tenants/acme/flows", map[string]any{"document": strings.Replace(group, "1.0.0", "group", 1)})
	r.want(200, "POST", "/v1/tenants/acme/flows/f/activate", map[string]any{"version": applied.str("version", "hash")})
	x := r.want(422, "POST", "/v1/tenants/acme/flows/f/runs", start("g", strings.Repeat("a", 10)))
	if x.code() != "expression_limit" {
		t.Fatalf("start = %s", x.Raw)
	}
	r.healthy("o1", 5*time.Second)
	// the stored runs cannot take a new engine down
	r.restart()
	r.healthy("o2", 5*time.Second)
}

// A retry's wait gives the worker back, and the run goes on after it, also
// across a restart.
func TestRetryWaitsWithoutAWorker(t *testing.T) {
	r := newRig(t, func(c *serve.Config) { c.Pollers = 1 })
	r.install("acme", flowOf(notifyStep+"    retry: { max_attempts: 3, backoff: 2s }\n"))
	r.install("other", flowOf(notifyStep))
	r.plat.tenant("acme", http.StatusServiceUnavailable, nil)
	id := r.begin("acme", "k", "l1")
	r.until("the first attempt", func() bool { return r.plat.calledBy("acme") == 1 })
	// the only worker is free while the retry waits
	r.healthy("o1", 1500*time.Millisecond)
	x := r.want(200, "GET", "/v1/tenants/acme/runs/"+id, nil)
	if x.str("status") != "running" || x.str("steps", 0, "status") != "waiting" || x.str("steps", 0, "reason") != "retry_backoff" {
		t.Fatalf("waiting run = %s", x.Raw)
	}
	r.restart()
	r.plat.tenant("acme", http.StatusOK, nil)
	done := r.finish("acme", id)
	if done.str("status") != "succeeded" || done.at("steps", 0, "attempts") != float64(2) {
		t.Fatalf("run = %s", done.Raw)
	}
}

func TestCancelDuringARetryWait(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf(notifyStep+"    retry: { max_attempts: 3, backoff: 1h }\n"))
	r.plat.tenant("acme", http.StatusServiceUnavailable, nil)
	id := r.begin("acme", "k", "l1")
	r.until("the retry wait", func() bool {
		return r.want(200, "GET", "/v1/tenants/acme/runs/"+id, nil).str("steps", 0, "reason") == "retry_backoff"
	})
	r.want(200, "POST", "/v1/tenants/acme/runs/"+id+"/cancel", nil)
	x := r.finish("acme", id)
	if x.str("status") != "cancelled" || x.str("steps", 0, "status") != "cancelled" {
		t.Fatalf("run = %s", x.Raw)
	}
}

// One tenant filling everything it can never keeps another's new run waiting.
func TestOneTenantCannotTakeEveryWorker(t *testing.T) {
	for name, fill := range map[string]func(r *rig) int{
		"failing with long retries": func(r *rig) int {
			r.plat.tenant("acme", http.StatusServiceUnavailable, nil)
			return 20
		},
		"slow": func(r *rig) int {
			r.plat.tenant("acme", http.StatusOK, make(chan struct{}))
			return 20
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.install("acme", flowOf("concurrency: { max: 50 }\n"+notifyStep+"    retry: { max_attempts: 10, backoff: 1h }\n"))
			r.install("other", flowOf(notifyStep))
			for i := range fill(r) {
				r.begin("acme", fmt.Sprint(i), "l1")
			}
			r.until("acme's first call", func() bool { return r.plat.calledBy("acme") > 0 })
			r.healthy("o1", 5*time.Second)
		})
	}
}

func TestRetryAndTimeoutBounds(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	for name, extra := range map[string]string{
		"attempts": "    retry: { max_attempts: 11 }\n",
		"backoff":  "    retry: { max_attempts: 2, backoff: 2h }\n",
		"timeout":  "    timeout: 3m\n",
	} {
		x := r.want(422, "POST", "/v1/tenants/acme/flows", map[string]any{"document": flowOf(notifyStep + extra)})
		if x.code() != "flow_restricted" {
			t.Errorf("%s = %s", name, x.Raw)
		}
	}
}

func items(n int) string {
	return fmt.Sprintf("    for_each: '{{ lists.range(%d) }}'\n    with: { lead: l1 }\n", n)
}

// for_each counts towards the run's step limit, and has a limit of its own.
func TestForEachIsBounded(t *testing.T) {
	r := newRig(t)
	step := func(id string, n int) string {
		return "  - id: " + id + "\n    uses: platform/notify@1\n" + items(n)
	}
	for name, c := range map[string]struct {
		steps string
		calls int
	}{
		"too many items":   {step("a", 101), 0},
		"too many records": {step("a", 100) + step("b", 100), 100},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := strings.ReplaceAll(name, " ", "-")
			doc := "steps:\n" + c.steps
			if c.calls > 0 {
				doc = strings.Replace(doc, "  - id: b\n", "  - id: b\n    depends_on: [a]\n", 1)
			}
			r.install(tenant, flowOf(doc))
			x := r.finish(tenant, r.begin(tenant, "k", "l1"))
			if x.str("status") != "failed" || x.str("failure", "code") != "run_limit" {
				t.Fatalf("run = %s %s", x.str("status"), x.str("failure", "message"))
			}
			if got := r.plat.calledBy(tenant); got != c.calls {
				t.Errorf("%d calls, want %d", got, c.calls)
			}
		})
	}
}

// What a run holds of inputs and outputs is bounded.
func TestRunDataIsBounded(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("steps:\n  - id: a\n    uses: platform/notify@1\n    for_each: '{{ lists.range(40) }}'\n    with: { lead: '{{ trigger.lead }}' }\n"))
	// 40 elements of 900 KiB: over 32 MiB
	x := r.finish("acme", r.begin("acme", "k", strings.Repeat("a", 900<<10)))
	if x.str("failure", "code") != "run_limit" {
		t.Fatalf("run = %s %s", x.str("status"), x.str("failure", "message"))
	}
	if n := r.plat.calledBy("acme"); n >= 40 {
		t.Errorf("%d calls", n)
	}
}

func TestFlowsAndVersionsAreBounded(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	apply := func(name string, version, status int) resp {
		doc := fmt.Sprintf("flow: %s\nversion: %d.0.0\n%s", name, version, notifyStep)
		return r.want(status, "POST", "/v1/tenants/acme/flows", map[string]any{"document": doc})
	}
	for i := range restrict.MaxVersions {
		apply("f", i, 201)
	}
	if x := apply("f", restrict.MaxVersions, 409); x.code() != "too_many" {
		t.Fatalf("version over the limit = %s", x.Raw)
	}
	apply("f", 0, 200) // one it holds is still answered
	for i := range restrict.MaxFlows - 1 {
		apply(fmt.Sprintf("g%03d", i), 1, 201)
	}
	if x := apply("h", 1, 409); x.code() != "too_many" {
		t.Fatalf("flow over the limit = %s", x.Raw)
	}
	var names []string
	page := r.want(200, "GET", "/v1/tenants/acme/flows", nil)
	for pages := 1; ; pages++ {
		if len(page.list("flows")) > 50 || pages > 3 {
			t.Fatalf("page %d of %d flows", pages, len(page.list("flows")))
		}
		for i := range page.list("flows") {
			names = append(names, page.str("flows", i, "name"))
		}
		if page.str("next_cursor") == "" {
			break
		}
		page = r.want(200, "GET", "/v1/tenants/acme/flows?cursor="+page.str("next_cursor"), nil)
	}
	if len(names) != restrict.MaxFlows || names[0] != "f" || names[99] != "g098" {
		t.Fatalf("%d names, first %v", len(names), names[0])
	}
	if x := r.want(200, "GET", "/v1/tenants/acme/flows?limit=2", nil); len(x.list("flows")) != 2 || x.str("next_cursor") == "" {
		t.Fatalf("limit=2: %s", x.Raw)
	}
	for _, bad := range []string{"limit=51", "limit=0", "cursor=zz"} {
		if x := r.want(400, "GET", "/v1/tenants/acme/flows?"+bad, nil); x.code() != "usage" {
			t.Errorf("%s = %s", bad, x.Raw)
		}
	}
}

// A value put into an action's path stays one segment, in a query one value.
func TestValuesCannotChangeTheEndpoint(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("steps:\n  - id: a\n    uses: platform/lead@1\n    with: { lead: \"{{ trigger.lead }}\" }\n"))
	for i, c := range []struct{ lead, uri string }{
		{"a/b", "/leads/a%2Fb"},
		{"a?all=1", "/leads/a%3Fall%3D1"},
		{"a#x", "/leads/a%23x"},
		{"a;x", "/leads/a%3Bx"},
		{"%2e%2e", "/leads/%252e%252e"},
		{"a b", "/leads/a%20b"},
		{"l1", "/leads/l1"},
		// refused: what a server or proxy could read as another path
		{"..", ""},
		{".", ""},
		{"", ""},
		{"../admin/brands?all=1", ""},
		{"a/..", ""},
		{`..\admin`, ""},
	} {
		before := len(r.plat.got())
		x := r.finish("acme", r.begin("acme", fmt.Sprint(i), c.lead))
		calls := r.plat.got()[before:]
		if c.uri == "" {
			if x.str("status") != "failed" || x.str("failure", "code") != "input_invalid" || len(calls) != 0 {
				t.Errorf("%q: %s %s, %d calls %+v", c.lead, x.str("status"), x.str("failure", "code"), len(calls), calls)
			}
			continue
		}
		if len(calls) != 1 || calls[0].URI != c.uri {
			t.Errorf("%q called %+v, want %s", c.lead, calls, c.uri)
		}
	}
}

// A group that cannot be rendered is refused at apply where it can be told,
// else by the start, never as a fault of the server.
func TestGroupExpression(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	bad := flowOf("concurrency: { group: '{{ results.a }}' }\n" + notifyStep)
	if x := r.want(422, "POST", "/v1/tenants/acme/flows", map[string]any{"document": bad}); x.code() != "invalid_flow" {
		t.Fatalf("apply = %s", x.Raw)
	}
	r.install("globex", flowOf("concurrency: { group: '{{ trigger.nope }}' }\n"+notifyStep))
	x := r.want(422, "POST", "/v1/tenants/globex/flows/f/runs", start("k", "l1"))
	if x.code() != "unresolved_ref" {
		t.Fatalf("start = %s", x.Raw)
	}
}

func TestInvalidAndRefusedFlows(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	for name, c := range map[string]struct{ doc, code string }{
		"unknown trigger key": {flowOf("on:\n  - schedule: { cron: '0 * * * *' }\n" + notifyStep), "invalid_flow"},
		"unknown node":        {flowOf("steps:\n  - id: a\n    uses: platform/nope@1\n"), "node_not_found"},
		"exec":                {flowOf("steps:\n  - id: a\n    kind: exec\n    exec: { argv: [id] }\n"), "flow_restricted"},
		"built-in":            {flowOf("steps:\n  - id: a\n    uses: flo/dedupe@1\n    with: { items: [], key: '{{ item }}' }\n"), "flow_restricted"},
	} {
		x := r.want(422, "POST", "/v1/tenants/acme/flows", map[string]any{"document": c.doc})
		if x.code() != c.code {
			t.Errorf("%s = %s, want %s: %s", name, x.code(), c.code, x.Raw)
		}
	}
}

// A repeat that leaves inputs out is answered with its run.
func TestRepeatWithoutInputs(t *testing.T) {
	r := newRig(t)
	doc := flowOf("vars:\n  who: { type: string, required: true }\n  n: { type: integer, default: 2 }\n" + notifyStep)
	r.install("acme", doc)
	body := start("k", "l1")
	body["vars"] = map[string]any{"who": "ann"}
	body["trigger"].(map[string]any)["kind"] = "event"
	body["trigger"].(map[string]any)["event_id"] = "e1"
	id := r.want(201, "POST", "/v1/tenants/acme/flows/f/runs", body).str("run", "id")
	for name, again := range map[string]map[string]any{
		"the key alone":   {"idempotency_key": "k"},
		"the same vars":   {"idempotency_key": "k", "vars": map[string]any{"who": "ann"}},
		"a default given": {"idempotency_key": "k", "vars": map[string]any{"n": 2}},
		"all of it":       body,
	} {
		x := r.do("POST", "/v1/tenants/acme/flows/f/runs", again)
		if x.Status != 200 || x.str("run", "id") != id {
			t.Errorf("%s = %d %s", name, x.Status, x.Raw)
		}
	}
	for name, again := range map[string]map[string]any{
		"another var":     {"idempotency_key": "k", "vars": map[string]any{"who": "bob"}},
		"another default": {"idempotency_key": "k", "vars": map[string]any{"n": 3}},
		"another kind":    {"idempotency_key": "k", "trigger": map[string]any{"kind": "manual"}},
		"another event":   {"idempotency_key": "k", "trigger": map[string]any{"event_id": "e2"}},
		"another payload": {"idempotency_key": "k", "trigger": map[string]any{"payload": map[string]any{}}},
	} {
		x := r.do("POST", "/v1/tenants/acme/flows/f/runs", again)
		if x.Status != 409 || x.code() != "idempotency_key_reused" {
			t.Errorf("%s = %d %s", name, x.Status, x.Raw)
		}
	}
}

// A process killed between storing a run's end and freeing its slot strands
// no queued run.
func TestQueuedRunSurvivesACrashBeforeRelease(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("concurrency: { max: 1 }\n"+notifyStep))
	r.plat.tenant("acme", http.StatusOK, make(chan struct{}))
	first := r.begin("acme", "a", "l1")
	r.until("the first run in flight", func() bool { return r.plat.calledBy("acme") == 1 })
	second := r.begin("acme", "b", "l2")
	r.stop()
	eng, err := serve.Open(t.Context(), r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Services.State.FinishRun(t.Context(), "acme", core.RunID(first), core.RunFinish{Status: core.RunSucceeded, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// its job is gone with it
	if err := eng.Queue.DeleteRuns(t.Context(), "acme", []core.RunID{core.RunID(first)}); err != nil {
		t.Fatal(err)
	}
	_ = eng.Close(t.Context())
	r.plat.tenant("acme", http.StatusOK, nil)
	r.start()
	r.until("the queued run", func() bool { return r.status("acme", second) == "succeeded" })
}

// With a key, a service tenant's secrets are not readable in the data root.
func TestSecretsEncryptedAtRest(t *testing.T) {
	kp, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, func(c *serve.Config) { c.SecretsKeeper = secretlocal.NewKeeper(kp) })
	r.install("acme", flowOf(notifyStep))
	r.finish("acme", r.begin("acme", "k", "l1"))
	if r.plat.calledBy("acme") != 1 {
		t.Fatalf("calls = %+v", r.plat.got())
	}
	if found := files(t, r.cfg.Root, "key-of-acme"); len(found) != 0 {
		t.Fatalf("the secret is readable in %v", found)
	}
	if _, err := os.Stat(filepath.Join(r.cfg.Root, "secrets", "acme", "flo", "brand_key")); err != nil {
		t.Fatal(err)
	}
}

// Requests in flight are bounded, for one tenant below what the server takes,
// so that it never holds them all.
func TestRequestsInFlightAreBounded(t *testing.T) {
	r := newRig(t)
	tenants := []string{"a", "b", "c", "d", "e"}
	for _, x := range tenants {
		r.want(201, "PUT", "/v1/tenants/"+x, nil)
	}
	var bodies []*io.PipeWriter
	var wg sync.WaitGroup
	// hold opens a request whose body never ends.
	hold := func(tenant string) {
		pr, pw := io.Pipe()
		bodies = append(bodies, pw)
		req, err := http.NewRequest("POST", r.srv.URL+"/v1/tenants/"+tenant+"/flows", pr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := r.srv.Client().Do(req); err == nil {
				_ = res.Body.Close()
			}
		}()
		if _, err := pw.Write([]byte("{")); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, b := range bodies {
			_ = b.CloseWithError(io.ErrUnexpectedEOF)
		}
		wg.Wait()
	}()
	for range 16 {
		hold("a")
	}
	r.until("a to be full", func() bool { return r.do("GET", "/v1/tenants/a", nil).Status == 503 })
	if x := r.do("GET", "/v1/tenants/b", nil); x.Status != 200 {
		t.Fatalf("another tenant with one full = %d %s", x.Status, x.Raw)
	}
	for _, x := range []string{"b", "c", "d"} {
		for range 16 {
			hold(x)
		}
	}
	r.until("the server to be full", func() bool { return r.do("GET", "/v1/tenants/e", nil).Status == 503 })
}

// A run that finished a moment ago is kept, however long ago it was made.
func TestPurgeKeepsALongRunJustFinished(t *testing.T) {
	r := newRig(t, func(c *serve.Config) { c.RunsRetention = time.Second })
	r.install("acme", flowOf(notifyStep))
	block := make(chan struct{})
	r.plat.set(http.StatusOK, block)
	id := r.begin("acme", "k", "l1")
	r.until("the action in flight", func() bool { return len(r.plat.got()) == 1 })
	time.Sleep(1100 * time.Millisecond)
	close(block)
	r.finish("acme", id)
	if n, err := r.eng.PurgeRuns(t.Context(), "acme"); err != nil || n != 0 {
		t.Fatalf("purged %d, %v", n, err)
	}
	r.want(200, "GET", "/v1/tenants/acme/runs/"+id, nil)
	time.Sleep(1100 * time.Millisecond)
	if n, err := r.eng.PurgeRuns(t.Context(), "acme"); err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	jobs, err := r.eng.Queue.List(t.Context(), core.JobFilter{Tenant: "acme", Key: id})
	if err != nil || len(jobs) != 0 {
		t.Errorf("jobs of the purged run: %+v, %v", jobs, err)
	}
}

// A DELETE whose caller gives up still finishes the purge.
func TestPurgeSurvivesItsCaller(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	_, release, err := r.eng.Use(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, "DELETE", "/v1/tenants/acme", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	s, err := api.New(r.eng, token, r.cfg.Logger)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(w, req)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	time.Sleep(100 * time.Millisecond)
	release()
	<-done
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	r.want(404, "GET", "/v1/tenants/acme", nil)
}
