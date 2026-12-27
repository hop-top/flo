//go:build !windows

package api_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// form is a template "s" whose step holds one field of the given expression.
func form(field, expr string) string {
	step := "  - id: a\n    uses: platform/notify@1\n"
	switch field {
	case "with":
		step += "    with:\n      lead: |-\n        {{ " + expr + " }}\n"
	default:
		step += "    with: { lead: x }\n    " + field + ": |-\n      {{ " + expr + " }}\n"
	}
	return "flow: s\nversion: 1.0.0\nsteps:\n" + step
}

// The nodes a service tenant's flow can reach are held to the same forms.
func TestPackNodeFormsAreChecked(t *testing.T) {
	node := func(name, extra string) string {
		return "node: platform/" + name + "@1\nkind: http\nrequest: { method: POST, url: \"{{ config.platform.url }}/x\", json: { a: \"{{ in.a }}\" } }\n" +
			"inputs: { a: { type: string } }\n" + extra + "side_effect: read\nprivacy: local\ncapabilities: [lead.read]\n"
	}
	outputs := "outputs: { from: body, schema: {} }\n"
	for name, c := range map[string]struct{ node, expr string }{
		"map":       {node("n", "outputs: { from: body, schema: {}, map: '{{ out.ids.map(i, out.ids.reverse()).size() }}' }\n"), "out.ids.map(i, out.ids.reverse()).size()"},
		"bare map":  {node("n", "outputs: { from: body, schema: {}, map: 'out.ids.reverse()' }\n"), "out.ids.reverse()"},
		"fail_when": {node("n", "outputs: { from: body, schema: {}, fail_when: 'out.s.matches(\"a\")' }\n"), "out.s.matches"},
		"request":   {strings.Replace(node("n", outputs), "{{ in.a }}", "{{ in.a.split('/') }}", 1), "in.a.split"},
		"key":       {strings.Replace(node("n", outputs+"idempotency_key: \"{{ in.a.replace('a', 'b') }}\"\n"), "side_effect: read", "side_effect: write-shared", 1), "in.a.replace"},
		"dry_run":   {node("n", "outputs: { from: body, schema: {}, dry_run: { b: '{{ in.a.indexOf(\"a\") }}' } }\n"), "in.a.indexOf"},
	} {
		t.Run(name, func(t *testing.T) {
			err := openPack(t, c.node)
			if err == nil || !strings.Contains(err.Error(), "bad.yaml") || !strings.Contains(err.Error(), c.expr) {
				t.Fatalf("%v", err)
			}
		})
	}
	if err := openPack(t, node("n", "outputs: { from: body, schema: {}, map: '{{ out.a + \"x\" }}', fail_when: 'has(out.error)' }\n")); err != nil {
		t.Fatal(err)
	}
	// a node no service flow can reach keeps the whole language
	command := "node: platform/n@1\nkind: command\nargv: [echo, \"{{ in.a.split(',') }}\"]\ninputs: { a: { type: string } }\noutputs: { schema: {} }\ncapabilities: [lead.read]\nside_effect: read\nprivacy: local\n"
	if err := openPack(t, command); err != nil {
		t.Fatal(err)
	}
}

// openPack is what `flo api serve` does before it serves, with this node
// added to the platform pack as nodes/bad.yaml.
func openPack(t *testing.T, node string) error {
	t.Helper()
	root := t.TempDir()
	pack := filepath.Join(root, "packs", "platform")
	if err := os.CopyFS(pack, os.DirFS(filepath.Join("..", "..", "testdata", "packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(pack, "pack.yaml")) //nolint:gosec // the test's own copy
	if err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"pack.yaml": string(manifest) + "  - nodes/bad.yaml\n", "nodes/bad.yaml": node} {
		if err := os.WriteFile(filepath.Join(pack, filepath.FromSlash(file)), []byte(body), 0o600); err != nil { //nolint:gosec // the test's own copy
			t.Fatal(err)
		}
	}
	eng, err := serve.Open(context.Background(), serve.Config{Root: root, NoSync: true, Platform: "platform", ActivationGate: serve.GateValidated})
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(context.Background()) }()
	return eng.CheckPlatform()
}

// A template uses a short list of forms; what could make outside data cost
// more than its size is refused at start, naming the file and the expression.
func TestTemplateFormsAreRefused(t *testing.T) {
	for name, expr := range map[string]string{
		"the reported allocation": `trigger.ids.map(i, trigger.ids.reverse()).size()`,
		"set difference":          `trigger.new.filter(x, !(x in trigger.seen)).size() > 0`,
		"indexOf":                 `trigger.s.indexOf(trigger.sub)`,
		"all":                     `trigger.ids.all(x, x > 0)`,
		"exists":                  `trigger.ids.exists(x, x > 0)`,
		"exists_one":              `trigger.ids.exists_one(x, x > 0)`,
		"reverse":                 `trigger.ids.reverse()`,
		"range":                   `lists.range(10)`,
		"sort":                    `trigger.ids.sort()`,
		"flatten":                 `trigger.ids.flatten()`,
		"matches":                 `trigger.s.matches("a+")`,
		"replace":                 `trigger.s.replace("a", "b")`,
		"split":                   `trigger.s.split(",")`,
		"join":                    `trigger.ids.join(",")`,
		"format":                  `"%s".format([trigger.s])`,
		"in outside data":         `"a" in trigger.ids`,
		"in a list of reads":      `"a" in [trigger.s]`,
		"list literal":            `[trigger.s]`,
		"map literal":             `{"a": trigger.s}`,
		"list concatenation":      `trigger.a + trigger.b`,
		"dyn":                     `dyn(trigger.s)`,
		"computed index":          `trigger.ids[trigger.i]`,
		"contains a read":         `trigger.s.contains(trigger.sub)`,
		"unknown function":        `timestamp(trigger.s)`,
	} {
		t.Run(name, func(t *testing.T) {
			for _, field := range []string{"with", "when"} {
				err := openWith(t, map[string]string{"bad.yaml": form(field, expr)})
				if err == nil || !strings.Contains(err.Error(), "bad.yaml") || !strings.Contains(err.Error(), expr) {
					t.Fatalf("%s: %v", field, err)
				}
			}
		})
	}
	// every place an expression can stand
	step := "steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: x }\n"
	bad := "{{ trigger.ids.reverse() }}"
	for name, doc := range map[string]string{
		"for_each": step + "    for_each: '" + bad + "'\n",
		"returns":  step + "returns:\n  a: '" + bad + "'\n",
		"group":    "concurrency: { group: '" + bad + "' }\n" + step,
		"state":    "state: { k: { default: \"\" } }\n" + step + "    outputs: { state: { k: '" + bad + "' } }\n",
		"repeat":   "steps:\n  - id: r\n    repeat: 2\n    steps:\n      - id: a\n        uses: platform/notify@1\n        with: { lead: '" + bad + "' }\n",
		"event":    "on:\n  - event: { source: x, when: 'trigger.ids.all(i, true)' }\n" + step,
	} {
		t.Run(name, func(t *testing.T) {
			err := openWith(t, map[string]string{"bad.yaml": "flow: s\nversion: 1.0.0\n" + doc})
			if err == nil || !strings.Contains(err.Error(), "bad.yaml") {
				t.Fatalf("%v", err)
			}
		})
	}
}

// The listed forms work.
func TestListedTemplateForms(t *testing.T) {
	r := newRig(t)
	r.install("acme", flowOf("x-values: { who: { max_length: 20 } }\nvars:\n  who: { type: string, default: ann }\n"+
		"concurrency: { max: 4, group: 'g-{{ trigger.lead }}-{{ who }}' }\n"+
		"state: { last: { default: \"\" } }\n"+
		"steps:\n  - id: a\n    uses: platform/notify@1\n    for_each: '{{ trigger.leads }}'\n"+
		"    when: >-\n      has(trigger.lead) && !(trigger.lead == \"no\") && trigger.n * 2 - 1 > 2 && -trigger.n < 0 &&\n"+
		"      trigger.lead in [\"l1\", \"l2\"] && (trigger.lead.startsWith(\"l\") || trigger.lead.endsWith(\"x\")) &&\n"+
		"      trigger.lead.contains(\"1\") && string(trigger.n) == \"2\" && int(trigger.n) + 1 >= 3 && trigger.n % 2 == 0 &&\n"+
		"      size(trigger.leads) == 2 && trigger.leads.size() < 3 && size(trigger.lead + \"x\") == 3 &&\n"+
		"      trigger.leads[0] == \"l1\" && trigger[\"lead\"] != vars.who && state.last == \"\"\n"+
		"    with: { lead: '{{ \"p-\" + item + \"-\" + string(index) }}-{{ trigger.n > 1 ? trigger.lead : \"z\" }}' }\n"+
		"    outputs: { state: { last: '{{ item }}' } }\n"+
		"  - id: b\n    uses: platform/notify@1\n    depends_on: [a]\n    when: 'results[\"a\"][0].ok == true'\n    with: { lead: '{{ string(results.a[1].ok) }}' }\n"+
		"returns:\n  first: '{{ results.a[0] }}'\n"))
	x := r.finish("acme", r.beginWith("acme", "k", map[string]any{"lead": "l1", "n": 2, "leads": []any{"l1", "l2"}}))
	if x.str("status") != "succeeded" || r.plat.calledBy("acme") != 3 {
		t.Fatalf("run = %s, %d calls", x.Raw, r.plat.calledBy("acme"))
	}
}

// What a trigger brings is bounded, before anything is stored.
func TestPayloadOfAServiceTenantIsBounded(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	// {"lead":"…"} is 11 bytes around the text
	r.want(201, "POST", base+"/flows/greet/runs", start("fits", strings.Repeat("x", 64<<10-11)))
	x := r.do("POST", base+"/flows/greet/runs", start("over", strings.Repeat("x", 64<<10-10)))
	if x.Status != 413 || x.code() != "payload_too_large" {
		t.Fatalf("over = %d %.200s", x.Status, x.Raw)
	}
	if l := r.want(200, "GET", base+"/runs", nil); len(l.list("runs")) != 1 {
		t.Fatalf("runs = %d", len(l.list("runs")))
	}
}

// openRuns runs templates of one name whose bytes change between restarts.
func (r *rig) rewrite(file, body string) {
	r.t.Helper()
	r.stop()
	writeTemplate(r.t, r.cfg.Root, file, body)
	r.start()
}

// What was applied last is what activate takes, the exact bytes first.
func TestActivateTakesWhatWasAppliedLast(t *testing.T) {
	v2 := strings.Replace(greet, "version: 1.0.0", "version: 2.0.0", 1)
	r := templates(t, greet, v2)
	base := r.tenant("acme")
	values := map[string]any{"count": 1}
	apply := func(status int, version string) string {
		return r.want(status, "POST", base+"/flows", map[string]any{"template": "greet", "version": version, "values": values}).str("version", "hash")
	}
	live := func(body any, want string) {
		t.Helper()
		x := r.want(200, "POST", base+"/flows/greet/activate", body)
		if x.str("flow", "live", "hash") != want {
			t.Fatalf("activate %v: live %s, want %s", body, x.str("flow", "live", "hash"), want)
		}
	}
	// edited and put back
	a := apply(201, "1.0.0")
	r.rewrite("a.yaml", greet+"# edited\n")
	apply(201, "1.0.0")
	r.rewrite("a.yaml", greet)
	if apply(200, "1.0.0") != a {
		t.Fatal("another hash for the same bytes")
	}
	l := r.want(200, "GET", base+"/flows", nil)
	if l.str("flows", 0, "latest", "hash") != a {
		t.Fatalf("latest: %s", l.Raw)
	}
	live(nil, a)
	live(map[string]any{"version": "1.0.0"}, a)
	// an older version applied after a newer one
	b := apply(201, "2.0.0")
	live(nil, b)
	apply(200, "1.0.0")
	live(nil, a)
}

func TestTamperedRowIsListedAsNotInstalled(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	a := r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(204, "DELETE", base+"/flows/greet", nil)
	r.stored("acme", "greet", a.str("version", "hash"), greet+"# changed\n")
	l := r.want(200, "GET", base+"/flows", nil)
	if l.at("flows", 0, "installed") != false || len(l.list("flows", 0, "actions")) != 0 {
		t.Fatalf("list: %s", l.Raw)
	}
}

// A removed template is the flow's trouble, not the tenant's.
func TestRemovedTemplateDoesNotFailTheTenant(t *testing.T) {
	r := templates(t, daily("FREQ=DAILY", ""), greet)
	base := r.tenant("acme")
	for _, f := range []string{"s", "greet"} {
		values := map[string]any(nil)
		if f == "greet" {
			values = map[string]any{"count": 1}
		}
		r.want(201, "POST", base+"/flows", use(f, values))
		r.want(200, "POST", base+"/flows/"+f+"/activate", nil)
	}
	r.stop()
	for _, f := range []string{"a.yaml", "b.yaml"} {
		if err := os.Remove(filepath.Join(r.cfg.Root, "packs", "platform", "templates", f)); err != nil {
			t.Fatal(err)
		}
	}
	r.start()
	if x := r.want(200, "GET", "/readyz", nil); x.at("failed") != nil {
		t.Fatalf("readyz: %s", x.Raw)
	}
	l := r.want(200, "GET", base+"/flows", nil)
	if l.at("flows", 0, "installed") != false || l.at("flows", 1, "installed") != false {
		t.Fatalf("list: %s", l.Raw)
	}
}

func TestNoBurstIsNoLimit(t *testing.T) {
	r := newRig(t, func(c *serve.Config) {
		writeTemplate(t, c.Root, "a.yaml", greet)
		c.StartRate, c.StartBurst = 1, -1 // what api.start_burst=0 sets
	})
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	for i := range serve.DefaultStartBurst + 2 {
		r.want(201, "POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": pad(i + 1)})
	}
}

// shiftClock is the system clock, moved forward at will.
type shiftClock struct {
	core.SystemClock
	ahead atomic.Int64
}

func (c *shiftClock) Now() time.Time {
	return c.SystemClock.Now().Add(time.Duration(c.ahead.Load()))
}

// due moves the clock past the next fire of the tenant's flow.
func (r *rig) due(c *shiftClock, tenant, flow string) {
	r.t.Helper()
	recs, err := r.eng.Services.Triggers.ListTriggers(context.Background(), core.TenantID(tenant), flow)
	if err != nil || len(recs) != 1 || recs[0].NextAt == nil {
		r.t.Fatalf("triggers: %+v %v", recs, err)
	}
	c.ahead.Store(int64(recs[0].NextAt.Sub(c.SystemClock.Now()) + time.Second))
}

// A scheduled run refused by the start rate or the quota is told, with its
// time and reason.
func TestRefusedScheduledRunIsTold(t *testing.T) {
	for reason, refuse := range map[string]func(r *rig){
		"start_rate_exceeded":    func(r *rig) {},
		"storage_quota_exceeded": func(r *rig) { r.eng.Config.StorageQuota = 1 },
	} {
		t.Run(reason, func(t *testing.T) {
			clock := &shiftClock{}
			r := newRig(t, func(c *serve.Config) {
				writeTemplate(t, c.Root, "a.yaml", daily("FREQ=MINUTELY;INTERVAL=15", ""))
				c.Clock, c.StartRate, c.StartBurst = clock, 1, 1
			})
			base := r.tenant("acme")
			r.want(201, "POST", base+"/flows", use("s", nil))
			r.want(200, "POST", base+"/flows/s/activate", nil)
			if reason == "start_rate_exceeded" {
				// the one token goes to an event
				r.want(201, "POST", base+"/flows/s/runs", map[string]any{"idempotency_key": "event"})
			}
			refuse(r)
			r.due(clock, "acme", "s")
			var x resp
			r.until("the fire", func() bool {
				x = r.want(200, "GET", base+"/flows/s/fires", nil)
				return len(x.list("fires")) == 1
			})
			if x.str("fires", 0, "outcome") != "skipped" || x.str("fires", 0, "reason") != reason ||
				x.str("fires", 0, "at") == "" || x.str("fires", 0, "recorded_at") == "" {
				t.Fatalf("fires: %s", x.Raw)
			}
			if y := r.do("GET", base+"/flows/nope/fires", nil); y.Status != 404 || y.code() != "flow_not_found" {
				t.Errorf("unknown flow: %d %s", y.Status, y.Raw)
			}
		})
	}
}

// A repeat of a key answers its run, whatever the payload bound is now.
func TestRepeatIsAnsweredOverTheBound(t *testing.T) {
	r := templates(t, greet)
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	first := r.want(201, "POST", base+"/flows/greet/runs", start("k", pad(1000)))
	r.eng.Config.MaxPayload = 100 // the operator lowers it
	again := r.want(200, "POST", base+"/flows/greet/runs", start("k", pad(1000)))
	if again.str("run", "id") != first.str("run", "id") {
		t.Fatalf("repeat: %s", again.Raw)
	}
	if x := r.do("POST", base+"/flows/greet/runs", start("new", pad(1000))); x.Status != 413 {
		t.Fatalf("a new start: %d %s", x.Status, x.Raw)
	}
}

// Every fire that is kept can be read, a page at a time.
func TestFiresAreListedInPages(t *testing.T) {
	r := templates(t, daily("FREQ=DAILY", ""))
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("s", nil))
	ctx := context.Background()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 230 {
		f := core.Fire{Tenant: "acme", Flow: "s", Trigger: "trg", Key: pad(i + 1), At: at.Add(time.Duration(i) * time.Hour), Outcome: core.FireSkipped, RecordedAt: at}
		if err := r.eng.Services.Triggers.RecordFire(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	path := base + "/flows/s/fires?limit=100"
	for pages := 0; path != ""; pages++ {
		if pages > 3 {
			t.Fatal("pages without end")
		}
		x := r.want(200, "GET", path, nil)
		for i := range x.list("fires") {
			seen[x.str("fires", i, "at")] = true
		}
		path = ""
		if c := x.str("next_cursor"); c != "" {
			path = base + "/flows/s/fires?limit=100&cursor=" + c
		}
	}
	if len(seen) != 230 {
		t.Fatalf("%d fires read", len(seen))
	}
	if x := r.want(400, "GET", base+"/flows/s/fires?cursor=zz", nil); x.code() != "usage" {
		t.Errorf("bad cursor: %s", x.Raw)
	}
}
