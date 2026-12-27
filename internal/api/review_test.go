//go:build !windows

package api_test

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"hop.top/kit/go/core/identity"
	secretlocal "hop.top/kit/go/storage/secret/local"

	"hop.top/flo/internal/engine/serve"
)

func payload(key string, p map[string]any) map[string]any {
	return map[string]any{"idempotency_key": key, "trigger": map[string]any{"payload": p}}
}

func (r *rig) beginWith(tenant, key string, p map[string]any) string {
	r.t.Helper()
	return r.want(201, "POST", "/v1/tenants/"+tenant+"/flows/f/runs", payload(key, p)).str("run", "id")
}

// A template is the operator's and uses the whole language, macros and
// regular expressions too.
func TestTemplatesUseTheWholeLanguage(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("x-values: { who: { max_length: 20 } }\nvars:\n  who: { type: string, default: ann }\n"+
		"concurrency: { max: 4, group: 'g-{{ trigger.lead }}-{{ who }}' }\n"+
		"state: { last: { default: \"\" } }\n"+
		"steps:\n  - id: a\n    uses: platform/notify@1\n    for_each: '{{ trigger.leads }}'\n"+
		"    when: >-\n      has(trigger.lead) && !(trigger.lead == \"no\") && trigger.n * 2 > 3 &&\n"+
		"      trigger.lead in [\"l1\", \"l2\"] && (trigger.lead.startsWith(\"l\") || trigger.lead.endsWith(\"x\")) &&\n"+
		"      trigger.lead.contains(\"1\") && string(trigger.n) == \"2\" && int(trigger.n) + 1 == 3 &&\n"+
		"      trigger.leads[0] == \"l1\" && vars.who != \"\" && state.last == \"\" &&\n"+
		"      trigger.leads.all(x, x.matches(\"^l[0-9]$\")) && size(trigger.leads.map(x, x)) == 2\n"+
		"    with: { lead: '{{ item }}-{{ index }}-{{ trigger.n > 1 ? trigger.lead : \"z\" }}' }\n"+
		"    outputs: { state: { last: '{{ item }}' } }\n"+
		"  - id: b\n    uses: platform/notify@1\n    depends_on: [a]\n    when: 'results[\"a\"][0].ok == true'\n    with: { lead: '{{ string(results.a[1].ok) }}' }\n"+
		"returns:\n  first: '{{ results.a[0] }}'\n"))
	x := r.finish("acme", r.beginWith("acme", "k", map[string]any{"lead": "l1", "n": 2, "leads": []any{"l1", "l2"}}))
	if x.str("status") != "succeeded" || r.plat.calledBy("acme") != 3 {
		t.Fatalf("run = %s, %d calls", x.Raw, r.plat.calledBy("acme"))
	}
}

// The flows and pack of a real host apply and run.
func TestHostFlowsRun(t *testing.T) {
	r := newRig(t, func(c *serve.Config) {
		if err := os.CopyFS(filepath.Join(c.Root, "packs", "host"), os.DirFS(filepath.Join("testdata", "host"))); err != nil {
			t.Fatal(err)
		}
		c.Platform = "host"
		c.ExprConfig = map[string]any{"host": map[string]any{"url": c.ExprConfig["platform"].(map[string]any)["url"]}}
	})
	r.plat.answer(`{"outcome":"sent"}`)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	r.want(204, "PUT", "/v1/tenants/acme/secrets/brand_key", map[string]any{"value": "key-of-acme"})
	for _, name := range []string{"welcome", "big-lead"} {
		r.want(201, "POST", "/v1/tenants/acme/flows", map[string]any{"template": name, "version": "1.0.0"})
		r.want(200, "POST", "/v1/tenants/acme/flows/"+name+"/activate", nil)
		id := r.want(201, "POST", "/v1/tenants/acme/flows/"+name+"/runs", payload(name, map[string]any{"subject": "s1"})).str("run", "id")
		if x := r.finish("acme", id); x.str("status") != "succeeded" {
			t.Fatalf("%s = %s", name, x.Raw)
		}
	}
	if n := r.plat.calledBy("acme"); n != 2 {
		t.Fatalf("%d calls", n)
	}
}

// Returns are held against the run's data budget, and their number is
// bounded, as are state keys.
func TestReturnsAndStateAreBounded(t *testing.T) {
	r := newRig(t)
	returns := func(n int) string {
		var b strings.Builder
		b.WriteString("returns:\n")
		for i := range n {
			fmt.Fprintf(&b, "  r%02d: '{{ trigger.big }}'\n", i)
		}
		return b.String()
	}
	r.install("acme", flowOf(notifyStep+returns(50)))
	x := r.finish("acme", r.beginWith("acme", "k", map[string]any{"lead": "l1", "big": strings.Repeat("a", 900<<10)}))
	if x.str("status") != "failed" || x.str("failure", "code") != "run_limit" {
		t.Fatalf("run = %s %s", x.str("status"), x.str("failure", "message"))
	}
	for name, doc := range map[string]string{"51 returns": flowOf(notifyStep + returns(51)), "51 state keys": flowOf(keys(51) + notifyStep)} {
		if err := openWith(t, map[string]string{"bad.yaml": doc}); err == nil || !strings.Contains(err.Error(), "bad.yaml") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func keys(n int) string {
	var b strings.Builder
	b.WriteString("state:\n")
	for i := range n {
		fmt.Fprintf(&b, "  k%02d: { default: \"\" }\n", i)
	}
	return b.String()
}

// writes is a flow whose step stores n state keys of the trigger's value.
func writes(prefix string, n int) string {
	var decl, out strings.Builder
	for i := range n {
		fmt.Fprintf(&decl, "  %s%02d: { default: \"\" }\n", prefix, i)
		fmt.Fprintf(&out, "        %s%02d: '{{ trigger.big }}'\n", prefix, i)
	}
	return flowOf("state:\n" + decl.String() + notifyStep + "    outputs:\n      state:\n" + out.String())
}

// The state of a flow is bounded over all its runs.
func TestFlowStateIsBoundedOverRuns(t *testing.T) {
	r := newRig(t)
	r.install("acme", writes("a", 3))
	big := map[string]any{"lead": "l1", "big": strings.Repeat("a", 900<<10)}
	if x := r.finish("acme", r.beginWith("acme", "k1", big)); x.str("status") != "succeeded" {
		t.Fatalf("first = %s", x.Raw)
	}
	// other keys: 6 of 900 KiB are over 4 MiB
	r.use("acme", writes("b", 3))
	x := r.finish("acme", r.beginWith("acme", "k2", big))
	if x.str("status") != "failed" || x.str("failure", "code") != "state_too_large" {
		t.Fatalf("second = %s %s", x.str("status"), x.str("failure", "message"))
	}
	// rewriting the same keys stays within it
	r.use("acme", strings.Replace(writes("a", 3), "1.0.0", "1.0.1", 1))
	if x := r.finish("acme", r.beginWith("acme", "k3", big)); x.str("status") != "succeeded" {
		t.Fatalf("third = %s %s", x.str("status"), x.str("failure", "message"))
	}
}

// A step's own budget counts over all its attempts, the yielded ones too.
func TestStepBudgetCountsAllAttempts(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf(notifyStep+"    budget: { calls: 2 }\n    retry: { max_attempts: 6, backoff: 20ms }\n"))
	r.plat.tenant("acme", http.StatusServiceUnavailable, nil)
	x := r.finish("acme", r.begin("acme", "k", "l1"))
	if x.str("failure", "code") != "budget_exceeded" || r.plat.calledBy("acme") != 2 {
		t.Fatalf("%d calls: %s", r.plat.calledBy("acme"), x.Raw)
	}
}

// A for_each that fails leaves no element open.
func TestFailedForEachSettlesEveryElement(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("steps:\n  - id: a\n    uses: platform/notify@1\n    for_each: '{{ trigger.leads }}'\n"+
		"    with: { lead: '{{ item }}' }\n    retry: { max_attempts: 3, backoff: 30m }\n"))
	r.plat.body(`"slow"`, http.StatusServiceUnavailable, 0)
	r.plat.body(`"bad"`, http.StatusBadRequest, 200*time.Millisecond)
	x := r.finish("acme", r.beginWith("acme", "k", map[string]any{"leads": []any{"slow", "bad"}}))
	if x.str("status") != "failed" {
		t.Fatalf("run = %s", x.Raw)
	}
	for i, s := range x.list("steps") {
		switch s.(map[string]any)["status"] {
		case "succeeded", "failed", "skipped", "cancelled":
		default:
			t.Errorf("step %d left %v: %s", i, s.(map[string]any)["status"], x.Raw)
		}
	}
}

// A flow that is not active can be deleted.
func TestFlowsAreDeleted(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf(notifyStep))
	r.finish("acme", r.begin("acme", "k", "l1")) // the first version keeps a run
	r.apply("acme", 201, strings.Replace(flowOf(notifyStep), "1.0.0", "2.0.0", 1))
	list := r.want(200, "GET", "/v1/tenants/acme/flows?name=f", nil)
	if list.str("flows", 0, "live", "version") != "1.0.0" || list.str("flows", 0, "latest", "version") != "2.0.0" {
		t.Fatalf("flows = %s", list.Raw)
	}
	// active: not deleted
	if x := r.want(409, "DELETE", "/v1/tenants/acme/flows/f", nil); x.code() != "flow_active" {
		t.Fatalf("delete active = %s", x.Raw)
	}
	r.want(200, "POST", "/v1/tenants/acme/flows/f/pause", nil)
	r.want(204, "DELETE", "/v1/tenants/acme/flows/f", nil)
	r.want(204, "DELETE", "/v1/tenants/acme/flows/f", nil)
	if x := r.want(200, "GET", "/v1/tenants/acme/flows?name=f", nil); len(x.list("missing")) != 1 {
		t.Fatalf("flows = %s", x.Raw)
	}
	// its runs stay, and the key still finds its run
	x := r.want(200, "POST", "/v1/tenants/acme/flows/f/runs", map[string]any{"idempotency_key": "k"})
	if x.str("run", "status") != "succeeded" {
		t.Fatalf("repeat = %s", x.Raw)
	}
}

// A flow with a run still open is not deleted.
func TestDeleteOfAFlowWithOpenRuns(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf(notifyStep))
	block := make(chan struct{})
	r.plat.tenant("acme", http.StatusOK, block)
	id := r.begin("acme", "k", "l1")
	r.want(200, "POST", "/v1/tenants/acme/flows/f/pause", nil)
	if x := r.want(409, "DELETE", "/v1/tenants/acme/flows/f", nil); x.code() != "flow_in_use" {
		t.Fatalf("delete = %s", x.Raw)
	}
	close(block)
	r.finish("acme", id)
	r.want(204, "DELETE", "/v1/tenants/acme/flows/f", nil)
}

// A wrong or missing key stops the start; a key given to plain secrets seals
// them.
func TestSecretsKeyIsCheckedAtStart(t *testing.T) {
	key := func() *secretlocal.Keeper {
		kp, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		return secretlocal.NewKeeper(kp)
	}
	first := key()
	r := newRig(t)
	r.install("acme", flowOf(notifyStep))
	r.cfg.SecretsKeeper = first
	r.restart()
	if found := files(t, r.cfg.Root, "key-of-acme"); len(found) != 0 {
		t.Fatalf("still plain in %v", found)
	}
	r.finish("acme", r.begin("acme", "k", "l1"))
	if r.plat.calledBy("acme") != 1 {
		t.Fatalf("calls = %+v", r.plat.got())
	}
	r.restart() // sealed once
	r.finish("acme", r.begin("acme", "k2", "l1"))
	if r.plat.calledBy("acme") != 2 {
		t.Fatalf("calls = %+v", r.plat.got())
	}
	r.stop()
	for name, keeper := range map[string]*secretlocal.Keeper{"wrong": key(), "none": nil} {
		cfg := r.cfg
		cfg.SecretsKeeper = nil
		if keeper != nil {
			cfg.SecretsKeeper = keeper
		}
		eng, err := serve.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		err = eng.Serve(timeout(t, 3*time.Second))
		if err == nil || !strings.Contains(err.Error(), "FLO_SECRETS_KEY") {
			t.Errorf("%s key: serve = %v", name, err)
		}
		_ = eng.Close(t.Context())
	}
}

// A path value that would still hold a slash or a dot after a decoding is
// refused.
func TestEncodedSlashesAndDotsAreRefused(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("steps:\n  - id: a\n    uses: platform/lead@1\n    with: { lead: \"{{ trigger.lead }}\" }\n"))
	for i, lead := range []string{"..%2fadmin", "%2e%2e", "%2E%2E", "a%2Fb", "a%5cb", "%2e"} {
		x := r.finish("acme", r.begin("acme", fmt.Sprint(i), lead))
		if x.str("failure", "code") != "input_invalid" {
			t.Errorf("%q = %s", lead, x.Raw)
		}
	}
	if got := r.plat.got(); len(got) != 0 {
		t.Errorf("calls: %+v", got)
	}
}

// Nothing of a purged tenant's name stays in the jobs database.
func TestPurgeLeavesNoNameInJobs(t *testing.T) {
	r := newRig(t)
	r.install("zzsecretco", flowOf("concurrency: { max: 100 }\n"+notifyStep+"    retry: { max_attempts: 3, backoff: 10ms }\n"))
	r.install("other", flowOf("concurrency: { max: 100 }\n"+notifyStep))
	r.plat.tenant("zzsecretco", http.StatusServiceUnavailable, nil)
	var ids []string
	for i := range 80 {
		ids = append(ids, r.begin("zzsecretco", fmt.Sprint(i), "l1"))
		r.begin("other", fmt.Sprint(i), "l1")
	}
	for _, id := range ids {
		r.finish("zzsecretco", id)
	}
	r.want(204, "DELETE", "/v1/tenants/zzsecretco", nil)
	for _, name := range []string{"jobs.db", "jobs.db-wal"} {
		b, err := os.ReadFile(filepath.Join(r.cfg.Root, name)) //nolint:gosec // the rig's own file
		if err != nil {
			continue
		}
		if n := bytes.Count(b, []byte("zzsecretco")); n != 0 {
			t.Errorf("%s holds the name %d times", name, n)
		}
	}
}

// The limit on the state keys of a flow, at its edge.
func TestStateKeyEdges(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	// 100 keys over the versions of one flow, not 101
	r.want(204, "PUT", "/v1/tenants/acme/secrets/brand_key", map[string]any{"value": "key-of-acme"})
	small := map[string]any{"lead": "l1", "big": "v"}
	for i, prefix := range []string{"a", "b"} {
		r.use("acme", writes(prefix, 50))
		if x := r.finish("acme", r.beginWith("acme", prefix, small)); x.str("status") != "succeeded" {
			t.Fatalf("run %d = %s", i, x.Raw)
		}
	}
	r.use("acme", writes("c", 1))
	if x := r.finish("acme", r.beginWith("acme", "c", small)); x.str("failure", "code") != "state_too_large" {
		t.Fatalf("101st key = %s", x.Raw)
	}
}

// allocated is what fn allocates, the server's work included.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Lists, a run's detail and the retention purge do not read the values runs
// keep: those are megabytes each, and there are many runs.
func TestReadingRunsLeavesTheirValuesOnDisk(t *testing.T) {
	r := newRig(t, func(c *serve.Config) { c.RunsRetention = time.Hour })
	r.install("acme", flowOf("concurrency: { max: 30 }\n"+notifyStep+"returns:\n  a: '{{ trigger.big }}'\n  b: '{{ trigger.big }}'\n"))
	big := map[string]any{"lead": "l1", "big": strings.Repeat("a", 900<<10)}
	var ids []string
	for i := range 30 {
		ids = append(ids, r.beginWith("acme", fmt.Sprint(i), big))
	}
	for _, id := range ids {
		r.finish("acme", id)
	}
	// 30 runs of 3 MB of values each: reading them is well over 100 MB.
	const most = 30 << 20
	if n := allocated(func() { r.want(200, "GET", "/v1/tenants/acme/runs?limit=100", nil) }); n > most {
		t.Errorf("the list allocated %d MB", n>>20)
	}
	if n := allocated(func() { r.want(200, "GET", "/v1/tenants/acme/runs/"+ids[0], nil) }); n > 8<<20 {
		t.Errorf("one run allocated %d MB", n>>20)
	}
	r.eng.Config.RunsRetention = time.Nanosecond // all of them are old
	if n := allocated(func() {
		if _, err := r.eng.PurgeRuns(t.Context(), "acme"); err != nil {
			t.Error(err)
		}
	}); n > most {
		t.Errorf("the purge allocated %d MB", n>>20)
	}
}

// What a run returns is bounded: it is stored whole with the run.
func TestReturnsOfARunAreBounded(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf(notifyStep+"returns:\n  a: '{{ trigger.big }}'\n  b: '{{ trigger.big }}'\n  c: '{{ trigger.big }}'\n  d: '{{ trigger.big }}'\n  e: '{{ trigger.big }}'\n"))
	x := r.finish("acme", r.beginWith("acme", "k", map[string]any{"lead": "l1", "big": strings.Repeat("a", 900<<10)}))
	if x.str("failure", "code") != "run_limit" {
		t.Fatalf("run = %s %s", x.str("status"), x.str("failure", "message"))
	}
}
