//go:build !windows

package api_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// greet takes a few values, each with its bound.
const greet = `flow: greet
version: 1.0.0
x-values:
  greeting: { max_length: 40 }
  count: { min: 1, max: 5 }
  tags: { max_items: 2, max_length: 8 }
vars:
  greeting: { type: string, default: hello }
  count: { type: integer, required: true }
  tags: { type: list, default: [] }
  loud: { type: boolean, default: false }
concurrency: { max: 4 }
steps:
  - id: notify
    uses: platform/notify@1
    with: { lead: "{{ vars.greeting }}-{{ vars.count }}" }
`

// writeTemplate installs a template in the platform pack of a data root.
func writeTemplate(t *testing.T, root, file, body string) {
	t.Helper()
	dir := filepath.Join(root, "packs", "platform", "templates")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// templates is a rig with these installed as <n>.yaml.
func templates(t *testing.T, docs ...string) *rig {
	t.Helper()
	return newRig(t, func(c *serve.Config) {
		for i, d := range docs {
			writeTemplate(t, c.Root, string(rune('a'+i))+".yaml", d)
		}
	})
}

func (r *rig) tenant(name string) string {
	r.t.Helper()
	base := "/v1/tenants/" + name
	r.want(201, "PUT", base, nil)
	r.want(204, "PUT", base+"/secrets/brand_key", map[string]any{"value": "key-of-" + name})
	return base
}

func use(name string, values map[string]any) map[string]any {
	m := map[string]any{"template": name, "version": "1.0.0"}
	if values != nil {
		m["values"] = values
	}
	return m
}

func (r *rig) run(base, flow, key string) resp {
	r.t.Helper()
	x := r.want(201, "POST", base+"/flows/"+flow+"/runs", map[string]any{"idempotency_key": key})
	return r.finish(strings.TrimPrefix(base, "/v1/tenants/"), x.str("run", "id"))
}

func TestTemplateIsAppliedWithValues(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	a := r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 3, "greeting": "{{ 1+1 }}", "tags": []any{"a"}}))
	r.want(200, "POST", base+"/flows/greet/activate", map[string]any{"version": a.str("version", "hash")})
	if x := r.run(base, "greet", "k1"); x.str("status") != "succeeded" {
		t.Fatalf("run: %s", x.Raw)
	}
	// A value is data: the text of an expression arrives as written.
	if c := r.plat.got(); len(c) != 1 || !strings.Contains(c[0].Body, `"{{ 1+1 }}-3"`) {
		t.Fatalf("calls: %+v", c)
	}
	// The same version with other values replaces them.
	b := r.want(200, "POST", base+"/flows", use("greet", map[string]any{"count": 5}))
	if b.str("version", "hash") != a.str("version", "hash") {
		t.Fatalf("another version: %s", b.Raw)
	}
	r.run(base, "greet", "k2")
	if c := r.plat.got(); !strings.Contains(c[len(c)-1].Body, `"hello-5"`) {
		t.Fatalf("calls: %+v", c)
	}
	l := r.want(200, "GET", base+"/flows", nil)
	if l.at("flows", 0, "installed") != true || l.str("flows", 0, "actions", 0) != "platform/notify@1" {
		t.Fatalf("list: %s", l.Raw)
	}
}

func TestDocumentsAreNotAccepted(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	for _, body := range []map[string]any{
		{"document": welcome},
		{"document": greet},
		{"template": "greet", "version": "1.0.0", "document": welcome},
	} {
		if x := r.do("POST", base+"/flows", body); x.Status != 400 {
			t.Errorf("%v: %d %s", body, x.Status, x.Raw)
		}
	}
	for _, body := range []map[string]any{use("nope", nil), {"template": "greet", "version": "9.0.0"}} {
		if x := r.do("POST", base+"/flows", body); x.Status != 404 || x.code() != "template_not_found" {
			t.Errorf("%v: %d %s", body, x.Status, x.Raw)
		}
	}
}

func TestValuesAreBounded(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	for name, values := range map[string]map[string]any{
		"missing required": {},
		"unknown":          {"count": 1, "other": "x"},
		"too long":         {"count": 1, "greeting": strings.Repeat("x", 41)},
		"too long bytes":   {"count": 1, "greeting": strings.Repeat("é", 21)},
		"low":              {"count": 0},
		"high":             {"count": 6},
		"not whole":        {"count": 1.5},
		"text for number":  {"count": "1"},
		"number for text":  {"count": 1, "greeting": 2},
		"null":             {"count": nil},
		"map":              {"count": 1, "greeting": map[string]any{"a": "b"}},
		"list too long":    {"count": 1, "tags": []any{"a", "b", "c"}},
		"item too long":    {"count": 1, "tags": []any{"123456789"}},
		"nested list":      {"count": 1, "tags": []any{[]any{"a"}}},
		"text for list":    {"count": 1, "tags": `["a"]`},
		"text for boolean": {"count": 1, "loud": "true"},
	} {
		if x := r.do("POST", base+"/flows", use("greet", values)); x.Status != 400 || x.code() != "invalid_var" {
			t.Errorf("%s: %d %s", name, x.Status, x.Raw)
		}
	}
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1, "greeting": strings.Repeat("é", 20)}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	// Values are given when a template is applied, not by a start.
	x := r.do("POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": "k", "vars": map[string]any{"count": 2}})
	if x.Status != 400 {
		t.Errorf("start with vars: %d %s", x.Status, x.Raw)
	}
}

// A value put into an address is one escaped segment of it.
func TestValueStaysInItsPlaceInAnAddress(t *testing.T) {
	r := templates(t, `flow: read
version: 1.0.0
x-values: { lead: { max_length: 100 } }
vars: { lead: { type: string, required: true } }
steps:
  - id: read
    uses: platform/lead@1
    with: { lead: "{{ vars.lead }}" }
`)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("read", map[string]any{"lead": "a/b?x=1"}))
	r.want(200, "POST", base+"/flows/read/activate", nil)
	r.run(base, "read", "k1")
	if c := r.plat.got(); len(c) != 1 || c[0].URI != "/leads/a%2Fb%3Fx%3D1" {
		t.Fatalf("calls: %+v", c)
	}
	r.want(200, "POST", base+"/flows", use("read", map[string]any{"lead": "../admin"}))
	if x := r.run(base, "read", "k2"); x.str("status") != "failed" || x.str("failure", "code") != "input_invalid" {
		t.Fatalf("run: %s", x.Raw)
	}
	if n := len(r.plat.got()); n != 1 {
		t.Fatalf("%d calls", n)
	}
}

// Upgrading is a step of its own: the new version is applied and activated,
// and what is under way finishes on the one it began with.
func TestTemplateUpgrade(t *testing.T) {
	v2 := strings.Replace(strings.Replace(greet, "version: 1.0.0", "version: 2.0.0", 1), `-{{ vars.count }}`, `+{{ vars.count }}`, 1)
	r := templates(t, greet, v2)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	hold := make(chan struct{})
	r.plat.set(200, hold)
	first := r.want(201, "POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": "k1"})
	r.until("the first call", func() bool { return len(r.plat.got()) == 1 })
	up := r.want(201, "POST", base+"/flows", map[string]any{"template": "greet", "version": "2.0.0", "values": map[string]any{"count": 2}})
	// applied, not yet active
	l := r.want(200, "GET", base+"/flows", nil)
	if l.str("flows", 0, "live", "version") != "1.0.0" || l.str("flows", 0, "latest", "version") != "2.0.0" {
		t.Fatalf("list: %s", l.Raw)
	}
	r.want(200, "POST", base+"/flows/greet/activate", map[string]any{"version": up.str("version", "hash")})
	close(hold)
	r.plat.set(200, nil)
	if x := r.finish("acme", first.str("run", "id")); x.str("status") != "succeeded" || x.str("flow", "version") != "1.0.0" {
		t.Fatalf("first: %s", x.Raw)
	}
	if x := r.run(base, "greet", "k2"); x.str("flow", "version") != "2.0.0" {
		t.Fatalf("second: %s", x.Raw)
	}
	if c := r.plat.got(); !strings.Contains(c[len(c)-1].Body, `"hello+2"`) {
		t.Fatalf("calls: %+v", c)
	}
}

// stored puts a version on record as an earlier service, or a hand on the
// database, would have.
func (r *rig) stored(tenant core.TenantID, name, hash, doc string) {
	r.t.Helper()
	ctx := context.Background()
	if _, _, err := r.eng.Services.Flows.PutVersion(ctx, core.NewFlowVersion{Tenant: tenant, Name: name, Version: "1.0.0", Hash: hash, Source: []byte(doc)}); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.eng.Services.Flows.SetState(ctx, tenant, name, hash, core.FlowActive, r.eng.Config.Clock.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func TestStoredFlowThatIsNotATemplateDoesNotRun(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	hash := strings.Repeat("ab", 32)
	r.stored("acme", "welcome", hash, welcome)
	x := r.do("POST", base+"/flows/welcome/runs", start("k", "l"))
	if x.Status != 422 || x.code() != "flow_restricted" || !strings.Contains(x.Raw, "not an installed template") {
		t.Errorf("start: %d %s", x.Status, x.Raw)
	}
	l := r.want(200, "GET", base+"/flows", nil)
	if l.at("flows", 0, "installed") != false || len(l.list("flows", 0, "actions")) != 0 {
		t.Errorf("list: %s", l.Raw)
	}
	r.want(200, "POST", base+"/flows/welcome/pause", nil)
	if x := r.do("POST", base+"/flows/welcome/activate", nil); x.Status != 422 || x.code() != "flow_restricted" {
		t.Errorf("activate: %d %s", x.Status, x.Raw)
	}
	r.want(204, "DELETE", base+"/flows/welcome", nil)
}

// The bytes stored under a template's hash are what is checked: another text
// there is not run.
func TestTamperedTemplateDoesNotRun(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	a := r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	hash := a.str("version", "hash")
	r.want(204, "DELETE", base+"/flows/greet", nil)
	r.stored("acme", "greet", hash, strings.Replace(greet, "vars.greeting", "vars.count", 1))
	x := r.do("POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": "k"})
	if x.Status != 422 || x.code() != "flow_restricted" {
		t.Fatalf("start: %d %s", x.Status, x.Raw)
	}
	if n := len(r.plat.got()); n != 0 {
		t.Fatalf("%d calls", n)
	}
}

// A template taken off the disk stops running and says so; the service starts.
func TestRemovedTemplateDoesNotRun(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	r.stop()
	if err := os.Remove(filepath.Join(r.cfg.Root, "packs", "platform", "templates", "a.yaml")); err != nil {
		t.Fatal(err)
	}
	r.start()
	x := r.do("POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": "k"})
	if x.Status != 422 || x.code() != "flow_restricted" {
		t.Fatalf("start: %d %s", x.Status, x.Raw)
	}
}

func daily(rrule, extra string) string {
	return "flow: s\nversion: 1.0.0\non:\n  - schedule: {rrule: \"" + rrule + "\"" + extra + "}\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n"
}

// An unreasonable template stops the service from starting and is named.
func TestUnreasonableTemplateIsRefusedAtStart(t *testing.T) {
	list := func(v string, n int) string { return strings.TrimSuffix(strings.Repeat(v+",", n), ",") }
	step := "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n"
	head := "flow: s\nversion: 1.0.0\n"
	many := head + "on:\n" + strings.Repeat("  - schedule: {rrule: \"FREQ=DAILY\"}\n", 6) + step
	for name, doc := range map[string]string{
		"never occurs":     daily("FREQ=DAILY;BYMONTH=2;BYMONTHDAY=30", ""),
		"every second":     daily("FREQ=SECONDLY", ""),
		"every minute":     daily("FREQ=MINUTELY", ""),
		"every ten":        daily("FREQ=MINUTELY;INTERVAL=10", ""),
		"uneven minutes":   daily("FREQ=MINUTELY;INTERVAL=1000", ""),
		"close minutes":    daily("FREQ=HOURLY;BYMINUTE=0,5", ""),
		"across the hour":  daily("FREQ=HOURLY;BYMINUTE=0,55", ""),
		"close in a day":   daily("FREQ=DAILY;BYHOUR=1;BYMINUTE=0,1", ""),
		"seconds":          daily("FREQ=DAILY;BYSECOND=0,30", ""),
		"huge period":      daily("FREQ=DAILY;BYHOUR="+list("0", 800)+";BYMINUTE="+list("0", 800)+";BYSECOND="+list("0", 800), ""),
		"jitter a week":    daily("FREQ=DAILY", ", jitter: 1w"),
		"jitter negative":  daily("FREQ=DAILY", ", jitter: -1d"),
		"jitter long":      daily("FREQ=DAILY", ", jitter: 1h"),
		"many schedules":   many,
		"alias":            head + "vars:\n  big:\n    type: list\n    default: [&a \"x\", *a, *a]\nx-values: { big: { max_items: 5, max_length: 5 } }\n" + step,
		"costly":           head + "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: '{{ lists.range(10000000).map(i, i) }}' }\n",
		"costly of values": head + "x-values: { n: { min: 1, max: 10000000 } }\nvars: { n: { type: integer, default: 1 } }\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: '{{ lists.range(vars.n).map(i, i) }}' }\n",
		"no bound":         head + "vars: { s: { type: string, default: a } }\n" + step,
		"bound too wide":   head + "x-values: { s: { max_length: 1000000 } }\nvars: { s: { type: string } }\n" + step,
		"bound of nothing": head + "x-values: { s: { max_length: 5 } }\n" + step,
		"map value":        head + "x-values: { m: { max_items: 2 } }\nvars: { m: { type: map } }\n" + step,
		"default over":     head + "x-values: { s: { max_length: 2 } }\nvars: { s: { type: string, default: abc } }\n" + step,
		"exec":             head + "steps:\n  - id: x\n    kind: exec\n    exec: { argv: [echo] }\n",
		"command node":     head + "steps:\n  - id: x\n    uses: platform/shell@1\n",
		"include":          head + "steps:\n  - id: x\n    include: /etc/hosts\n",
		"wide repeat":      head + "steps:\n  - id: r\n    repeat: 500\n    steps:\n      - id: a\n        uses: platform/notify@1\n        with: { lead: x }\n",
		"long retry":       head + "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n    retry: { max_attempts: 99 }\n",
		"calendar":         head + "on:\n  - calendar: { source: calendar/events@1, calendar: w }\n" + step,
		"invalid":          "flow: s\nsteps: 3\n",
		"long timeout":     head + "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n    timeout: 3m\n",
		"long backoff":     head + "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n    retry: { max_attempts: 2, backoff: 2h }\n",
		"unknown node":     head + "steps:\n  - id: a\n    uses: platform/nope@1\n",
		"built-in node":    head + "steps:\n  - id: a\n    uses: flo/dedupe@1\n    with: { items: [], key: '{{ item }}' }\n",
		"too large":        "# " + strings.Repeat("p", 300_000) + "\n" + head + step,
	} {
		t.Run(name, func(t *testing.T) {
			err := openWith(t, map[string]string{"bad.yaml": doc})
			if err == nil || !strings.Contains(err.Error(), "bad.yaml") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("same name and version twice", func(t *testing.T) {
		if err := openWith(t, map[string]string{"a.yaml": greet, "b.yaml": greet + "# other\n"}); err == nil || !strings.Contains(err.Error(), "b.yaml") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("reasonable", func(t *testing.T) {
		docs := map[string]string{"greet.yaml": greet}
		for i, rr := range []string{"FREQ=DAILY", "FREQ=MINUTELY;INTERVAL=15", "FREQ=HOURLY;BYMINUTE=0,30", "FREQ=WEEKLY;BYDAY=MO,FR;BYHOUR=9", "FREQ=MONTHLY;BYMONTHDAY=1", "FREQ=DAILY;UNTIL=20200101T000000Z"} {
			docs[string(rune('a'+i))+".yaml"] = strings.Replace(daily(rr, ", jitter: 5m"), "flow: s", "flow: s"+string(rune('a'+i)), 1)
		}
		if err := openWith(t, docs); err != nil {
			t.Fatal(err)
		}
	})
}

// openWith is what `flo api serve` does before it serves, with these
// templates installed.
func openWith(t *testing.T, docs map[string]string) error {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "packs", "platform"), os.DirFS(filepath.Join("..", "..", "testdata", "packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	for f, d := range docs {
		writeTemplate(t, root, f, d)
	}
	eng, err := serve.Open(context.Background(), serve.Config{Root: root, NoSync: true, Platform: "platform", ActivationGate: serve.GateValidated})
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(context.Background()) }()
	return eng.CheckPlatform()
}

func TestPayloadIsBounded(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	x := r.do("POST", base+"/flows/greet/runs", start("k", strings.Repeat("x", 1<<20)))
	if x.Status != 413 {
		t.Fatalf("payload: %d %s", x.Status, x.Raw[:min(len(x.Raw), 200)])
	}
}

// One tenant's broken data does not keep the service from starting, nor
// another tenant from being served; it is reported and tried again.
func TestBrokenTenantDoesNotStopTheService(t *testing.T) {
	r := templates(t, greet)
	bad := r.tenant("broken")
	good := r.tenant("fine")
	r.want(201, "POST", good+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", good+"/flows/greet/activate", nil)
	r.stop()
	db := filepath.Join(r.cfg.Root, "tenants", "broken", "flo.db")
	kept, err := os.ReadFile(db) //nolint:gosec // the test's own database
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{db + "-wal", db + "-shm"} {
		_ = os.Remove(f)
	}
	if err := os.WriteFile(db, []byte(strings.Repeat("not a database", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	r.cfg.TenantRetry = 20 * 1e6 // 20ms
	r.start()
	if x := r.run(good, "greet", "k"); x.str("status") != "succeeded" {
		t.Fatalf("run: %s", x.Raw)
	}
	failed := func() string {
		b, err := json.Marshal(r.want(200, "GET", "/readyz", nil).at("failed_tenants"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := failed(); !strings.Contains(got, `"broken"`) || strings.Contains(got, `"fine"`) {
		t.Fatalf("failed tenants: %s", got)
	}
	// Without the token only the count is told.
	x := r.raw("GET", "/readyz", "", "", "")
	if x.Status != 200 || strings.Contains(x.Raw, "broken") || x.at("failed") != float64(1) {
		t.Fatalf("readyz without a token: %d %s", x.Status, x.Raw)
	}
	_ = bad
	if err := os.WriteFile(db, kept, 0o600); err != nil { //nolint:gosec // the test's own database
		t.Fatal(err)
	}
	r.until("the tenant to be taken up again", func() bool { return failed() == "null" })
}

func TestDeletingAFlowRemovesItsTriggers(t *testing.T) {
	r := templates(t, daily("FREQ=DAILY", ""))
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("s", nil))
	r.want(200, "POST", base+"/flows/s/activate", nil)
	r.want(200, "POST", base+"/flows/s/pause", nil)
	r.want(204, "DELETE", base+"/flows/s", nil)
	recs, err := r.eng.Services.Triggers.ListTriggers(context.Background(), "acme", "s")
	if err != nil || len(recs) != 0 {
		t.Fatalf("triggers: %+v %v", recs, err)
	}
}
