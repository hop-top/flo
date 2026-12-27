//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const apiToken = "e2e-service-token-0123456789abcdef" //nolint:gosec // a made-up token of the test

var listenRe = regexp.MustCompile(`msg="api serving" listen=(\S+)`)

// service is a running `flo api serve`.
type service struct {
	*engine
	url string
}

func (e *env) startAPI() *service {
	e.t.Helper()
	p := &engine{t: e.t, logs: &syncBuf{}, exit: make(chan struct{})}
	p.cmd = exec.Command(flo, "api", "serve", "--listen", "127.0.0.1:0") //nolint:gosec // the binary this test built
	p.cmd.Env = e.environ()
	p.cmd.Stderr, p.cmd.Stdout = p.logs, p.logs
	if err := p.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() { _ = p.cmd.Wait(); close(p.exit) }()
	e.t.Cleanup(func() { p.kill() })
	s := &service{engine: p}
	eventually(e.t, "the service to be ready", func() bool {
		select {
		case <-p.exit:
			e.t.Fatalf("the service exited\n%s", p.logs.String())
		default:
		}
		m := listenRe.FindStringSubmatch(p.logs.String())
		if m == nil {
			return false
		}
		s.url = "http://" + m[1]
		res, err := http.Get(s.url + "/readyz") //nolint:noctx // a probe in a test
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == 200
	})
	return s
}

func (s *service) do(method, path, body string) (int, map[string]any) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.url+path, strings.NewReader(body)) //nolint:noctx // a test request
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out := map[string]any{}
	b, _ := io.ReadAll(res.Body)
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out
}

// TestKilledServiceFinishesTheRun kills `flo api serve` while an action is in
// flight: the next one finishes the run, repeats no finished step, sends the
// interrupted one again with its key, and still knows the start's key.
func TestKilledServiceFinishesTheRun(t *testing.T) {
	var mu sync.Mutex
	calls := map[string][]string{} // lead -> idempotency keys
	held := make(chan struct{})
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Lead string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls[body.Lead] = append(calls[body.Lead], r.Header.Get("Idempotency-Key"))
		first := len(calls[body.Lead]) == 1
		mu.Unlock()
		if body.Lead == "two" && first {
			<-held
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer platform.Close()
	defer close(held)

	e := newEnv(t, "FLO_ENGINE_CLAIM_TTL=2s", "FLO_API_PACK=platform", "FLO_API_TOKEN="+apiToken,
		"FLO_PACKS_PLATFORM_URL="+platform.URL)
	e.installPack("platform")

	templates := filepath.Join(e.root(), "packs", "platform", "templates")
	if err := os.MkdirAll(templates, 0o750); err != nil {
		t.Fatal(err)
	}
	flow := `flow: chain
version: 1.0.0
steps:
  - id: one
    uses: platform/notify@1
    with: { lead: one }
  - id: two
    uses: platform/notify@1
    with: { lead: two }
    depends_on: [one]
`
	if err := os.WriteFile(filepath.Join(templates, "chain.yaml"), []byte(flow), 0o600); err != nil {
		t.Fatal(err)
	}
	first := e.startAPI()
	for _, c := range [][3]string{
		{"PUT", "/v1/tenants/acme", ""},
		{"PUT", "/v1/tenants/acme/secrets/brand_key", `{"value":"k"}`},
		{"POST", "/v1/tenants/acme/flows", `{"template":"chain","version":"1.0.0"}`},
		{"POST", "/v1/tenants/acme/flows/chain/activate", ""},
	} {
		if status, body := first.do(c[0], c[1], c[2]); status >= 300 {
			t.Fatalf("%s %s = %d %v", c[0], c[1], status, body)
		}
	}
	const start = `{"idempotency_key":"ev-1"}`
	status, body := first.do("POST", "/v1/tenants/acme/flows/chain/runs", start)
	if status != 201 {
		t.Fatalf("start = %d %v", status, body)
	}
	id := body["run"].(map[string]any)["id"].(string)
	eventually(t, "the second action to be in flight", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls["two"]) == 1
	})
	first.kill()
	time.Sleep(2500 * time.Millisecond) // past the claim's life

	second := e.startAPI()
	eventuallyWithin(t, 40*time.Second, "the run to finish", func() bool {
		_, b := second.do("GET", "/v1/tenants/acme/runs/"+id, "")
		return b["status"] == "succeeded"
	})
	status, body = second.do("POST", "/v1/tenants/acme/flows/chain/runs", start)
	if status != 200 || body["created"] != false || body["run"].(map[string]any)["id"] != id {
		t.Fatalf("the same key after the restart = %d %v", status, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls["one"]) != 1 || len(calls["two"]) != 2 || calls["two"][0] != calls["two"][1] || calls["two"][0] == "" {
		t.Fatalf("actions sent: %v", calls)
	}
	_ = second.cmd.Process.Signal(syscall.SIGTERM)
	<-second.exit
	if code := second.cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("exit %d after SIGTERM\n%s", code, second.logs.String())
	}
	if strings.Contains(first.logs.String()+second.logs.String(), apiToken) {
		t.Fatal("the log holds the token")
	}
}

// The command refuses to serve without what it needs, and never shows the
// token.
func TestAPIServeRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		env  []string
		args []string
		want string
	}{
		"no pack":        {[]string{"FLO_API_TOKEN=" + apiToken}, nil, "api.pack"},
		"pack not there": {[]string{"FLO_API_TOKEN=" + apiToken, "FLO_API_PACK=nope"}, nil, "not installed"},
		"no token":       {[]string{"FLO_API_PACK=platform"}, nil, "no service token"},
		"short token":    {[]string{"FLO_API_PACK=platform", "FLO_API_TOKEN=shortsecret"}, nil, "at least 32"},
		"public address": {[]string{"FLO_API_PACK=platform", "FLO_API_TOKEN=" + apiToken}, []string{"--listen", "8.8.8.8:80"}, "private"},
		"every address":  {[]string{"FLO_API_PACK=platform", "FLO_API_TOKEN=" + apiToken}, []string{"--listen", ":0"}, "private"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, c.env...)
			e.installPack("platform")
			r := e.run(append([]string{"api", "serve"}, c.args...)...)
			if r.Exit != 2 || !strings.Contains(r.Stderr+r.Stdout, c.want) {
				t.Fatalf("exit %d, want 2 with %q\n%s%s", r.Exit, c.want, r.Stdout, r.Stderr)
			}
			if all := r.Stdout + r.Stderr; strings.Contains(all, apiToken) || strings.Contains(all, "shortsecret") {
				t.Fatalf("the token is shown:\n%s", all)
			}
		})
	}
	e := newEnv(t, "FLO_API_TOKEN="+apiToken)
	for _, args := range [][]string{{"status"}, {"status", "--format", "json"}} {
		if r := e.run(args...); strings.Contains(r.Stdout+r.Stderr, apiToken) {
			t.Fatalf("flo %v shows the token", args)
		}
	}
}

// The token can come from the secret file under the data root instead.
func TestAPITokenFromSecretFile(t *testing.T) {
	e := newEnv(t, "FLO_API_PACK=platform")
	e.installPack("platform")
	dir := filepath.Join(e.root(), "secrets", "_service")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api_token"), []byte(apiToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := e.startAPI()
	defer s.stop()
	if status, body := s.do("PUT", "/v1/tenants/acme", ""); status != 201 {
		t.Fatalf("PUT = %d %v", status, body)
	}
}

// A run that stops the process is given up after three times: `flo api serve`
// is killed with the action in flight, again and again.
func TestRunThatStopsTheServiceIsGivenUp(t *testing.T) {
	var calls atomic.Int32
	held := make(chan struct{})
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Lead string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Lead == "bad" {
			calls.Add(1)
			<-held
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer platform.Close()
	defer close(held)

	e := newEnv(t, "FLO_ENGINE_CLAIM_TTL=1s", "FLO_API_PACK=platform", "FLO_API_TOKEN="+apiToken,
		"FLO_PACKS_PLATFORM_URL="+platform.URL)
	e.installPack("platform")
	templates := filepath.Join(e.root(), "packs", "platform", "templates")
	if err := os.MkdirAll(templates, 0o750); err != nil {
		t.Fatal(err)
	}
	flow := `flow: one
version: 1.0.0
steps:
  - id: a
    uses: platform/notify@1
    with: { lead: "{{ trigger.lead }}" }
    retry: { max_attempts: 10, backoff: 1s }
`
	if err := os.WriteFile(filepath.Join(templates, "one.yaml"), []byte(flow), 0o600); err != nil {
		t.Fatal(err)
	}
	s := e.startAPI()
	for _, c := range [][3]string{
		{"PUT", "/v1/tenants/acme", ""},
		{"PUT", "/v1/tenants/acme/secrets/brand_key", `{"value":"k"}`},
		{"POST", "/v1/tenants/acme/flows", `{"template":"one","version":"1.0.0"}`},
		{"POST", "/v1/tenants/acme/flows/one/activate", ""},
	} {
		if status, body := s.do(c[0], c[1], c[2]); status >= 300 {
			t.Fatalf("%s %s = %d %v", c[0], c[1], status, body)
		}
	}
	start := func(s *service, lead string) string {
		status, body := s.do("POST", "/v1/tenants/acme/flows/one/runs", `{"idempotency_key":"`+lead+`","trigger":{"payload":{"lead":"`+lead+`"}}}`)
		if status != 201 {
			t.Fatalf("start = %d %v", status, body)
		}
		return body["run"].(map[string]any)["id"].(string)
	}
	id := start(s, "bad")
	for stop := int32(1); stop <= 3; stop++ {
		eventuallyWithin(t, 40*time.Second, "the action to be in flight", func() bool { return calls.Load() == stop })
		s.kill()
		time.Sleep(1500 * time.Millisecond) // past the claim's life
		s = e.startAPI()
	}
	var last map[string]any
	eventuallyWithin(t, 40*time.Second, "the run to end", func() bool {
		_, last = s.do("GET", "/v1/tenants/acme/runs/"+id, "")
		return last["status"] == "failed" || calls.Load() > 3
	})
	failure, _ := last["failure"].(map[string]any)
	if calls.Load() != 3 || last["status"] != "failed" || failure["code"] != "run_abandoned" {
		t.Fatalf("after three stops: %d calls, %v", calls.Load(), last)
	}
	if steps := last["steps"].([]any); steps[0].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("steps: %v", steps)
	}
	other := start(s, "good")
	eventually(t, "another run", func() bool {
		_, b := s.do("GET", "/v1/tenants/acme/runs/"+other, "")
		return b["status"] == "succeeded"
	})
}

// stoppable is a service over a platform whose answers the test decides, with
// one template "flow" installed and active for the tenant.
type stoppable struct {
	t     *testing.T
	e     *env
	s     *service
	mu    sync.Mutex
	calls map[string]int
}

func newStoppable(t *testing.T, steps string, answer func(lead string, nth int, done <-chan struct{})) *stoppable {
	t.Helper()
	x := &stoppable{t: t, calls: map[string]int{}}
	done := make(chan struct{})
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Lead string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		x.mu.Lock()
		x.calls[body.Lead]++
		nth := x.calls[body.Lead]
		x.mu.Unlock()
		answer(body.Lead, nth, done)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(platform.Close)
	t.Cleanup(func() { close(done) })
	x.e = newEnv(t, "FLO_ENGINE_CLAIM_TTL=1s", "FLO_API_PACK=platform", "FLO_API_TOKEN="+apiToken,
		"FLO_PACKS_PLATFORM_URL="+platform.URL)
	x.e.installPack("platform")
	templates := filepath.Join(x.e.root(), "packs", "platform", "templates")
	if err := os.MkdirAll(templates, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templates, "flow.yaml"), []byte("flow: flow\nversion: 1.0.0\nconcurrency: { max: 4 }\n"+steps), 0o600); err != nil {
		t.Fatal(err)
	}
	x.s = x.e.startAPI()
	for _, c := range [][3]string{
		{"PUT", "/v1/tenants/acme", ""},
		{"PUT", "/v1/tenants/acme/secrets/brand_key", `{"value":"k"}`},
		{"POST", "/v1/tenants/acme/flows", `{"template":"flow","version":"1.0.0"}`},
		{"POST", "/v1/tenants/acme/flows/flow/activate", ""},
	} {
		if status, body := x.s.do(c[0], c[1], c[2]); status >= 300 {
			t.Fatalf("%s %s = %d %v", c[0], c[1], status, body)
		}
	}
	return x
}

func (x *stoppable) start(lead string) string {
	x.t.Helper()
	status, body := x.s.do("POST", "/v1/tenants/acme/flows/flow/runs", `{"idempotency_key":"`+lead+`","trigger":{"payload":{"lead":"`+lead+`"}}}`)
	if status != 201 {
		x.t.Fatalf("start = %d %v", status, body)
	}
	return body["run"].(map[string]any)["id"].(string)
}

// called waits until the platform was called n times for lead.
func (x *stoppable) called(lead string, n int) {
	x.t.Helper()
	eventuallyWithin(x.t, 40*time.Second, fmt.Sprintf("call %d of %s", n, lead), func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return x.calls[lead] >= n
	})
}

// stop kills the service and starts it again, past the claim's life.
func (x *stoppable) stop() {
	x.s.kill()
	time.Sleep(1500 * time.Millisecond)
	x.s = x.e.startAPI()
}

func (x *stoppable) ended(run string) (status, code string) {
	x.t.Helper()
	var body map[string]any
	eventuallyWithin(x.t, 60*time.Second, "the run to end", func() bool {
		_, body = x.s.do("GET", "/v1/tenants/acme/runs/"+run, "")
		return body["status"] == "succeeded" || body["status"] == "failed"
	})
	failure, _ := body["failure"].(map[string]any)
	code, _ = failure["code"].(string)
	status, _ = body["status"].(string)
	return status, code
}

// A run that gets further between stops is not given up for their number.
func TestStopsOfARunThatGetsFurtherAreNotAddedUp(t *testing.T) {
	x := newStoppable(t, `steps:
  - id: a
    uses: platform/notify@1
    with: { lead: "{{ trigger.lead }}-a" }
    retry: { max_attempts: 10, backoff: 1s }
  - id: b
    uses: platform/notify@1
    depends_on: [a]
    with: { lead: "{{ trigger.lead }}-b" }
    retry: { max_attempts: 10, backoff: 1s }
`, func(lead string, nth int, done <-chan struct{}) {
		if (lead == "l-a" && nth == 1) || (lead == "l-b" && nth <= 2) {
			<-done
		}
	})
	id := x.start("l")
	x.called("l-a", 1)
	x.stop()
	x.called("l-b", 1) // a got through
	x.stop()
	x.called("l-b", 2)
	x.stop()
	if status, code := x.ended(id); status != "succeeded" {
		t.Fatalf("run = %s %s", status, code)
	}
}

// A run that was only at work beside the one that stops the process is not
// given up for it.
func TestRunBesideTheCulpritIsNotGivenUp(t *testing.T) {
	x := newStoppable(t, `steps:
  - id: a
    uses: platform/notify@1
    with: { lead: "{{ trigger.lead }}" }
    retry: { max_attempts: 10, backoff: 1s }
`, func(lead string, nth int, done <-chan struct{}) {
		if lead == "bad" || nth == 1 {
			<-done // held until the service is killed
			return
		}
		select { // slow: still in flight when the other one stops the process
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	good, bad := x.start("good"), x.start("bad")
	x.called("good", 1)
	for n := 1; n <= 3; n++ {
		x.called("bad", n) // the process stops as soon as this one is at work
		x.stop()
	}
	if status, code := x.ended(bad); status != "failed" || code != "run_abandoned" {
		t.Errorf("the culprit: %s %s", status, code)
	}
	if status, code := x.ended(good); status != "succeeded" {
		t.Errorf("the other: %s %s", status, code)
	}
}
