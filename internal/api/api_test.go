//go:build !windows

package api_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hop.top/flo/internal/api"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// routes are every route that needs the token, with a body it would accept.
func routes(tenant, flow, run string) []struct {
	method, path string
	body         any
} {
	b := "/v1/tenants/" + tenant
	return []struct {
		method, path string
		body         any
	}{
		{"PUT", b, nil},
		{"GET", b, nil},
		{"DELETE", b, nil},
		{"PUT", b + "/secrets/brand_key", map[string]any{"value": "x"}},
		{"DELETE", b + "/secrets/brand_key", nil},
		{"POST", b + "/flows", map[string]any{"document": welcome}},
		{"GET", b + "/flows", nil},
		{"POST", b + "/flows/" + flow + "/activate", nil},
		{"POST", b + "/flows/" + flow + "/pause", nil},
		{"POST", b + "/flows/" + flow + "/runs", start("k", "l1")},
		{"GET", b + "/runs", nil},
		{"GET", b + "/runs/" + run, nil},
		{"POST", b + "/runs/" + run + "/cancel", nil},
	}
}

func TestEveryRouteNeedsTheToken(t *testing.T) {
	r := newRig(t)
	all := routes("acme", "welcome", "run_00000000000000000000000000")
	for _, rt := range all {
		for name, auth := range map[string]string{
			"none": "", "wrong": "Bearer " + strings.Repeat("x", len(token)), "prefix": "Bearer " + token[:len(token)-1],
			"longer": "Bearer " + token + "x", "scheme": "Basic " + token, "bare": token,
		} {
			x := r.raw(rt.method, rt.path, auth, "application/json", `{}`)
			if x.Status != 401 || x.code() != "unauthorized" {
				t.Errorf("%s %s with %s token = %d %s", rt.method, rt.path, name, x.Status, x.Raw)
			}
		}
	}
	// nothing was made by any of them
	r.want(404, "GET", "/v1/tenants/acme", nil)
	if x := r.raw("GET", "/no/such", "", "", ""); x.Status != 401 {
		t.Errorf("unknown route without a token = %d", x.Status)
	}
	if x := r.do("GET", "/no/such", nil); x.Status != 404 || x.code() != "not_found" {
		t.Errorf("unknown route = %d %s", x.Status, x.Raw)
	}
	if x := r.do("PATCH", "/v1/tenants/acme", nil); x.Status != 405 || x.code() != "method_not_allowed" {
		t.Errorf("unknown method = %d %s", x.Status, x.Raw)
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if x := r.raw("GET", p, "", "", ""); x.Status != 200 {
			t.Errorf("%s = %d", p, x.Status)
		}
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("the log holds the token")
	}
}

func TestLifecycle(t *testing.T) {
	r := newRig(t)
	made := r.want(201, "PUT", "/v1/tenants/acme", nil)
	if got := made.list("capabilities"); len(got) != 2 || got[0] != "lead.read" || got[1] != "notify.write" {
		t.Fatalf("capabilities = %v", got)
	}
	r.want(200, "PUT", "/v1/tenants/acme", nil)
	r.want(204, "PUT", "/v1/tenants/acme/secrets/brand_key", map[string]any{"value": "acme-secret-value"})
	applied := r.want(201, "POST", "/v1/tenants/acme/flows", map[string]any{"document": welcome})
	hash := applied.str("version", "hash")
	if applied.str("version", "state") != "draft" || len(hash) != 64 {
		t.Fatalf("applied = %s", applied.Raw)
	}
	r.want(200, "POST", "/v1/tenants/acme/flows", map[string]any{"document": welcome})
	r.want(409, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1"))

	set := r.want(200, "POST", "/v1/tenants/acme/flows/welcome/activate", map[string]any{"version": hash})
	if set.at("changed") != true || set.str("flow", "state") != "active" || set.str("flow", "live", "hash") != hash {
		t.Fatalf("activate = %s", set.Raw)
	}
	sum := r.want(200, "GET", "/v1/tenants/acme/flows?name=welcome&name=nope", nil)
	if sum.str("flows", 0, "actions", 0) != "platform/notify@1" || sum.str("flows", 0, "triggers", 0) != "manual" || sum.str("missing", 0) != "nope" {
		t.Fatalf("summaries = %s", sum.Raw)
	}

	first := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1"))
	id := first.str("run", "id")
	done := r.finish("acme", id)
	if done.str("status") != "succeeded" || done.str("steps", 0, "status") != "succeeded" || done.at("retry_possible") != false {
		t.Fatalf("run = %s", done.Raw)
	}
	calls := r.plat.got()
	if len(calls) != 1 || calls[0].Auth != "Bearer acme-secret-value" || calls[0].Key != "notify/l1" || calls[0].Body != `{"lead":"l1"}` {
		t.Fatalf("platform calls = %+v", calls)
	}
	again := r.want(200, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1"))
	if again.at("created") != false || again.str("run", "id") != id {
		t.Fatalf("repeat = %s", again.Raw)
	}
	if x := r.want(409, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l2")); x.code() != "idempotency_key_reused" {
		t.Fatalf("reuse = %s", x.Raw)
	}

	paused := r.want(200, "POST", "/v1/tenants/acme/flows/welcome/pause", map[string]any{"version": hash})
	if paused.str("flow", "state") != "paused" || paused.str("flow", "live", "hash") != hash {
		t.Fatalf("pause = %s", paused.Raw)
	}
	if x := r.want(409, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e2", "l2")); x.code() != "flow_not_active" {
		t.Fatalf("start when paused = %s", x.Raw)
	}
	// a redelivery of an accepted event is still answered
	r.want(200, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1"))
	if n := len(r.plat.got()); n != 1 {
		t.Fatalf("platform called %d times", n)
	}
	// secrets never come back and never reach the log
	for _, x := range []resp{done, sum, again, r.want(200, "GET", "/v1/tenants/acme", nil)} {
		if strings.Contains(x.Raw, "acme-secret-value") {
			t.Fatalf("secret in %s", x.Raw)
		}
	}
	if strings.Contains(r.logs.String(), "acme-secret-value") {
		t.Fatal("secret in the log")
	}
}

// Two tenants with the same flow name, key and event: nothing of one is
// reachable as the other, through any route.
func TestTenantsDoNotSeeEachOther(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	run := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1")).str("run", "id")
	r.finish("acme", run)

	r.want(201, "PUT", "/v1/tenants/globex", nil)
	for _, c := range []struct {
		method, path string
		body         any
		status       int
	}{
		{"GET", "/v1/tenants/globex/runs/" + run, nil, 404},
		{"POST", "/v1/tenants/globex/runs/" + run + "/cancel", nil, 404},
		{"POST", "/v1/tenants/globex/flows/welcome/activate", nil, 404},
		{"POST", "/v1/tenants/globex/flows/welcome/pause", nil, 404},
		{"POST", "/v1/tenants/globex/flows/welcome/runs", start("e1", "l1"), 404},
	} {
		r.want(c.status, c.method, c.path, c.body)
	}
	if x := r.want(200, "GET", "/v1/tenants/globex/runs", nil); len(x.list("runs")) != 0 {
		t.Fatalf("globex lists %s", x.Raw)
	}
	if x := r.want(200, "GET", "/v1/tenants/globex/flows?name=welcome", nil); len(x.list("flows")) != 0 || x.str("missing", 0) != "welcome" {
		t.Fatalf("globex flows %s", x.Raw)
	}
	// the same flow, key and event in the other tenant is its own run, sent
	// with its own secret
	r.want(204, "PUT", "/v1/tenants/globex/secrets/brand_key", map[string]any{"value": "key-of-globex"})
	r.want(201, "POST", "/v1/tenants/globex/flows", map[string]any{"document": welcome})
	r.want(200, "POST", "/v1/tenants/globex/flows/welcome/activate", nil)
	other := r.want(201, "POST", "/v1/tenants/globex/flows/welcome/runs", start("e1", "l1")).str("run", "id")
	if other == run {
		t.Fatal("one run for two tenants")
	}
	r.finish("globex", other)
	calls := r.plat.got()
	if len(calls) != 2 || calls[0].Auth != "Bearer key-of-acme" || calls[1].Auth != "Bearer key-of-globex" {
		t.Fatalf("calls = %+v", calls)
	}
	// pausing and deleting a secret in one leaves the other
	r.want(200, "POST", "/v1/tenants/globex/flows/welcome/pause", nil)
	r.want(204, "DELETE", "/v1/tenants/globex/secrets/brand_key", nil)
	next := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e2", "l2")).str("run", "id")
	if x := r.finish("acme", next); x.str("status") != "succeeded" {
		t.Fatalf("acme after globex changed: %s", x.Raw)
	}
	// purging one leaves the other
	r.want(204, "DELETE", "/v1/tenants/globex", nil)
	r.want(404, "GET", "/v1/tenants/globex/runs/"+other, nil)
	if x := r.want(200, "GET", "/v1/tenants/acme/runs", nil); len(x.list("runs")) != 2 {
		t.Fatalf("acme runs after the purge: %s", x.Raw)
	}
	// ids that try to leave the tenant
	for _, bad := range []string{"..", "%2e%2e", "acme%2f..%2fglobex", "Acme", "_service"} {
		if x := r.do("GET", "/v1/tenants/"+bad+"/runs", nil); x.Status == 200 {
			t.Errorf("tenant %q = %s", bad, x.Raw)
		}
	}
}

func TestOperatorTenantIsNotServed(t *testing.T) {
	r := newRig(t)
	r.want(404, "GET", "/v1/tenants/default", nil)
	r.want(404, "GET", "/v1/tenants/default/runs", nil)
	for _, m := range []string{"PUT", "DELETE"} {
		if x := r.want(409, m, "/v1/tenants/default", nil); x.code() != "tenant_unmanaged" {
			t.Fatalf("%s default = %s", m, x.Raw)
		}
	}
	r.want(404, "PUT", "/v1/tenants/default/secrets/brand_key", map[string]any{"value": "x"})
}

func TestSameKeyAtOnce(t *testing.T) {
	r := newRig(t)
	// max 1 and skip: the losing start must not be told "skipped"
	r.install("acme", strings.Replace(welcome, "{ max: 4 }", "{ max: 1, on_overlap: skip }", 1))
	block := make(chan struct{})
	r.plat.set(http.StatusOK, block)
	out := make([]resp, 8)
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = r.do("POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1"))
		}()
	}
	wg.Wait()
	close(block)
	created := 0
	for _, x := range out {
		if x.str("run", "id") != out[0].str("run", "id") || x.at("skipped") != false {
			t.Fatalf("starts differ: %s / %s", out[0].Raw, x.Raw)
		}
		if x.Status == 201 {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d runs created", created)
	}
	r.finish("acme", out[0].str("run", "id"))
	if n := len(r.plat.got()); n != 1 {
		t.Fatalf("platform called %d times", n)
	}
}

func TestCursorIsStable(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	var ids []string
	add := func(key string) {
		x := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start(key, key))
		ids = append(ids, x.str("run", "id"))
		r.finish("acme", x.str("run", "id"))
	}
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		add(k)
	}
	page := r.want(200, "GET", "/v1/tenants/acme/runs?limit=2", nil)
	var seen []string
	for {
		for i := range page.list("runs") {
			seen = append(seen, page.str("runs", i, "id"))
		}
		next := page.str("next_cursor")
		if next == "" {
			break
		}
		add("late-" + next) // a run started between two pages
		page = r.want(200, "GET", "/v1/tenants/acme/runs?limit=2&cursor="+next, nil)
	}
	want := []string{ids[4], ids[3], ids[2], ids[1], ids[0]}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Fatalf("seen %v, want %v", seen, want)
	}
	for _, bad := range []string{"cursor=zzz", "cursor=cjE6MA", "limit=0", "limit=101", "status=done"} {
		if x := r.want(400, "GET", "/v1/tenants/acme/runs?"+bad, nil); x.code() != "usage" {
			t.Errorf("%s = %s", bad, x.Raw)
		}
	}
}

func TestFailureAndCancel(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	r.plat.set(http.StatusInternalServerError, nil)
	id := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1")).str("run", "id")
	x := r.finish("acme", id)
	if x.str("status") != "failed" || x.str("failure", "code") != "run_failed" || x.str("failure", "class") != "transient" ||
		x.str("failure", "step") != "notify" || x.str("steps", 0, "failure", "class") != "transient" || x.at("retry_possible") != false {
		t.Fatalf("failed run = %s", x.Raw)
	}
	if got := x.at("steps", 0, "attempts"); got != float64(3) {
		t.Fatalf("attempts = %v", got)
	}
	// a finished run is not changed by a cancel
	if c := r.want(200, "POST", "/v1/tenants/acme/runs/"+id+"/cancel", nil); c.str("status") != "failed" {
		t.Fatalf("cancel of a finished run = %s", c.Raw)
	}
	r.plat.set(http.StatusOK, make(chan struct{}))
	next := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e2", "l2")).str("run", "id")
	r.until("the action to be in flight", func() bool { return len(r.plat.got()) == 4 })
	r.want(200, "POST", "/v1/tenants/acme/runs/"+next+"/cancel", nil)
	if y := r.finish("acme", next); y.str("status") != "cancelled" {
		t.Fatalf("cancelled run = %s", y.Raw)
	}
	if y := r.want(200, "GET", "/v1/tenants/acme/runs?status=cancelled", nil); y.str("runs", 0, "id") != next || len(y.list("runs")) != 1 {
		t.Fatalf("by status = %s", y.Raw)
	}
}

// files holds every file under root that contains the needle.
func files(t *testing.T, root, needle string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // under the test's own root
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.Contains(p, needle) || strings.Contains(string(b), needle) {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPurgeTenant(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	r.plat.set(http.StatusOK, make(chan struct{})) // never answers: the run is in flight
	id := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1")).str("run", "id")
	r.until("the action to be in flight", func() bool { return len(r.plat.got()) == 1 })
	began := time.Now()
	r.want(204, "DELETE", "/v1/tenants/acme", nil)
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("the purge waited %s for a step that never ends", took)
	}
	r.want(204, "DELETE", "/v1/tenants/acme", nil)
	r.want(404, "GET", "/v1/tenants/acme/runs/"+id, nil)
	time.Sleep(200 * time.Millisecond) // nothing may bring it back
	for _, dir := range []string{"tenants/acme", "secrets/acme"} {
		if _, err := os.Stat(filepath.Join(r.eng.Config.Root, dir)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", dir, err)
		}
	}
	jobs, err := r.eng.Queue.List(t.Context(), core.JobFilter{Tenant: "acme"})
	if err != nil || len(jobs) != 0 {
		t.Errorf("jobs left: %+v, %v", jobs, err)
	}
	// jobs.db keeps deleted pages until SQLite reuses them: ids only
	left := slices.DeleteFunc(files(t, r.eng.Config.Root, id), func(p string) bool {
		return strings.HasPrefix(filepath.Base(p), "jobs.db")
	})
	if len(left) != 0 {
		t.Errorf("the run is still named in %v", left)
	}
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	if x := r.want(200, "GET", "/v1/tenants/acme/flows", nil); len(x.list("flows")) != 0 {
		t.Fatalf("flows survived: %s", x.Raw)
	}
}

func TestPurgeOldRuns(t *testing.T) {
	r := newRig(t, func(c *serve.Config) { c.RunsRetention = time.Second })
	r.install("acme", welcome)
	old := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e1", "l1")).str("run", "id")
	r.finish("acme", old)
	block := make(chan struct{})
	r.plat.set(http.StatusOK, block)
	going := r.want(201, "POST", "/v1/tenants/acme/flows/welcome/runs", start("e2", "l2")).str("run", "id")
	r.until("the action to be in flight", func() bool { return len(r.plat.got()) == 2 })
	time.Sleep(1100 * time.Millisecond)
	n, err := r.eng.PurgeRuns(t.Context(), "acme")
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	close(block)
	r.want(404, "GET", "/v1/tenants/acme/runs/"+old, nil)
	if x := r.finish("acme", going); x.str("status") != "succeeded" {
		t.Fatalf("the unfinished run: %s", x.Raw)
	}
	if _, err := os.Stat(filepath.Join(r.eng.Config.Root, "tenants", "acme", "runs", old+".jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the log of the purged run: %v", err)
	}
	// the operator's runs are never purged
	if n, err := r.eng.PurgeRuns(t.Context(), core.DefaultTenant); err != nil || n != 0 {
		t.Fatalf("default: %d, %v", n, err)
	}
}

func TestBoundedInput(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	auth := "Bearer " + token
	for name, c := range map[string]struct {
		body, ct, code string
		status         int
	}{
		"too large":     {`{"document":"` + strings.Repeat("a", api.MaxBody) + `"}`, "application/json", "body_too_large", 413},
		"long document": {`{"document":"` + strings.Repeat("a", 300<<10) + `"}`, "application/json", "usage", 400},
		"unknown field": {`{"document":"x","bundle":"/etc"}`, "application/json", "usage", 400},
		"two values":    {`{"document":"x"}{}`, "application/json", "usage", 400},
		"not json":      {`document: x`, "application/yaml", "unsupported_media_type", 415},
		"no body":       {``, "application/json", "usage", 400},
	} {
		x := r.raw("POST", "/v1/tenants/acme/flows", auth, c.ct, c.body)
		if x.Status != c.status || x.code() != c.code {
			t.Errorf("%s = %d %.300s", name, x.Status, x.Raw)
		}
	}
}

func TestShortTokenIsRefused(t *testing.T) {
	_, err := api.New(nil, "short-token-value", nil)
	if !core.IsCode(err, core.CodeUsage) || strings.Contains(err.Error(), "short-token-value") {
		t.Fatalf("err = %v", err)
	}
}

func TestListenAddress(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:8787": true, "localhost:8787": true, "[::1]:8787": true, "10.1.2.3:80": true, "192.168.1.2:80": true,
		"100.100.0.1:80": true, "0.0.0.0:80": true, "[::]:80": true,
		":8787": false, "8787": false, "8.8.8.8:80": false, "example.com:80": false, "127.0.0.1": false,
	} {
		if err := api.CheckListen(addr); (err == nil) != ok {
			t.Errorf("%s: err = %v", addr, err)
		}
	}
}

// Pausing a version that is not the active one is refused: it would stop the
// active version's triggers and leave it active.
func TestPauseOfAnotherVersion(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	old := r.want(200, "GET", "/v1/tenants/acme/flows", nil).str("flows", 0, "live", "hash")
	r.want(201, "POST", "/v1/tenants/acme/flows", map[string]any{"document": strings.Replace(welcome, "1.0.0", "1.1.0", 1)})
	r.want(200, "POST", "/v1/tenants/acme/flows/welcome/activate", map[string]any{"version": "1.1.0"})
	x := r.want(409, "POST", "/v1/tenants/acme/flows/welcome/pause", map[string]any{"version": old})
	if x.code() != "flow_version_conflict" {
		t.Fatalf("pause = %s", x.Raw)
	}
	sum := r.want(200, "GET", "/v1/tenants/acme/flows", nil)
	if sum.str("flows", 0, "state") != "active" || sum.str("flows", 0, "live", "version") != "1.1.0" {
		t.Fatalf("summary = %s", sum.Raw)
	}
	r.want(200, "POST", "/v1/tenants/acme/flows/welcome/pause", map[string]any{"version": "1.1.0"})
}

// Until the engine has finished starting, nothing of a tenant is touched.
func TestNotServedBeforeReady(t *testing.T) {
	eng, err := serve.Open(t.Context(), serve.Config{Root: t.TempDir(), NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close(t.Context()) }()
	s, err := api.New(eng, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"PUT", "DELETE", "GET"} {
		req := httptest.NewRequest(method, "/v1/tenants/acme", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d %s", method, w.Code, w.Body)
		}
	}
}

func TestLargeIntegersKeepTheirDigits(t *testing.T) {
	r := newRig(t)
	r.install("acme", welcome)
	post := func(n string) resp {
		return r.raw("POST", "/v1/tenants/acme/flows/welcome/runs", "Bearer "+token, "application/json",
			`{"idempotency_key":"e1","trigger":{"payload":{"lead":"l1","n":`+n+`}}}`)
	}
	first := post("9007199254740993")
	if first.Status != 201 {
		t.Fatal(first.Raw)
	}
	if x := post("9007199254740992"); x.Status != 409 {
		t.Fatalf("another number with the key = %d %s", x.Status, x.Raw)
	}
	run, err := r.eng.Services.Runs.GetRun(t.Context(), "acme", core.RunID(first.str("run", "id")))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(run.Trigger.Payload["n"]); got != "9007199254740993" {
		t.Fatalf("stored %s", got)
	}
}

// A version that no longer validates answers 422 with its findings.
func TestActivateInvalidVersion(t *testing.T) {
	r := newRig(t)
	r.want(201, "PUT", "/v1/tenants/acme", nil)
	src := "flow: gone\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: platform/removed@1\n"
	if _, _, err := r.eng.Services.Flows.PutVersion(t.Context(), core.NewFlowVersion{
		Tenant: "acme", Name: "gone", Version: "1.0.0", Hash: strings.Repeat("a", 64), Source: []byte(src),
	}); err != nil {
		t.Fatal(err)
	}
	x := r.want(422, "POST", "/v1/tenants/acme/flows/gone/activate", nil)
	if len(x.list("error", "issues")) == 0 {
		t.Fatalf("no findings: %s", x.Raw)
	}
}
