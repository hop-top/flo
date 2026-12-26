//go:build !windows

package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hop.top/flo/internal/api"
	"hop.top/flo/internal/engine/serve"
)

const token = "test-service-token-0123456789abcdef"

// call is one request the fake platform received.
type call struct {
	Method, Path, Auth, Key, Body string
}

// platform is the fake host platform the actions call.
type platform struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []call
	status int
	// block, when not nil, holds every request until it is closed.
	block chan struct{}
}

func newPlatform(t *testing.T) *platform {
	p := &platform{status: http.StatusOK}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.calls = append(p.calls, call{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), string(body)})
		status, block := p.status, p.block
		p.mu.Unlock()
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *platform) got() []call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]call(nil), p.calls...)
}

func (p *platform) set(status int, block chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.block = status, block
}

type rig struct {
	t    *testing.T
	eng  *serve.Engine
	srv  *httptest.Server
	plat *platform
	logs *lockedBuf
}

type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newRig is a serving engine over a private root with the platform pack, and
// the API over it.
func newRig(t *testing.T, tune ...func(*serve.Config)) *rig {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "packs", "platform"), os.DirFS(filepath.Join("..", "..", "testdata", "packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, plat: newPlatform(t), logs: &lockedBuf{}}
	cfg := serve.Config{
		Root: root, Owner: "op", NoSync: true, Platform: "platform", ActivationGate: serve.GateValidated,
		ExprConfig: map[string]any{"platform": map[string]any{"url": r.plat.URL}},
		Interval:   5 * time.Millisecond, ShutdownGrace: 100 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(r.logs, nil)),
	}
	for _, f := range tune {
		f(&cfg)
	}
	eng, err := serve.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := api.New(eng, token, cfg.Logger)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Serve(ctx) }()
	r.eng, r.srv = eng, httptest.NewServer(s)
	t.Cleanup(func() {
		r.srv.Close()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("engine: %v", err)
		}
		_ = eng.Close(context.Background())
	})
	r.until("the engine to be ready", eng.Ready)
	return r
}

func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s\n%s", what, r.logs.String())
		}
	}
}

type resp struct {
	Status int
	Body   map[string]any
	Raw    string
}

// code is the error code of the response.
func (x resp) code() string {
	e, _ := x.Body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

// at walks the body: keys and list positions.
func (x resp) at(path ...any) any {
	var v any = x.Body
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func (x resp) str(path ...any) string { s, _ := x.at(path...).(string); return s }

func (x resp) list(path ...any) []any { l, _ := x.at(path...).([]any); return l }

func (r *rig) raw(method, path, auth, contentType, body string) resp {
	r.t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := r.srv.Client().Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	out := resp{Status: res.StatusCode, Raw: string(b)}
	_ = json.Unmarshal(b, &out.Body)
	return out
}

// do sends an authenticated request; body is marshalled when not nil.
func (r *rig) do(method, path string, body any) resp {
	r.t.Helper()
	text, ct := "", ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		text, ct = string(b), "application/json"
	}
	return r.raw(method, path, "Bearer "+token, ct, text)
}

func (r *rig) want(status int, method, path string, body any) resp {
	r.t.Helper()
	x := r.do(method, path, body)
	if x.Status != status {
		r.t.Fatalf("%s %s = %d, want %d: %s", method, path, x.Status, status, x.Raw)
	}
	return x
}

// welcome tells the team about the lead of the event.
const welcome = `flow: welcome
version: 1.0.0
on:
  - manual: {}
concurrency: { max: 4 }
steps:
  - id: notify
    uses: platform/notify@1
    with: { lead: "{{ trigger.lead }}" }
`

// install creates the tenant with its key and the flow active.
func (r *rig) install(tenant, document string) {
	r.t.Helper()
	base := "/v1/tenants/" + tenant
	r.want(201, "PUT", base, nil)
	r.want(204, "PUT", base+"/secrets/brand_key", map[string]any{"value": "key-of-" + tenant})
	applied := r.want(201, "POST", base+"/flows", map[string]any{"document": document})
	r.want(200, "POST", base+"/flows/"+applied.str("flow")+"/activate", nil)
}

func start(key, lead string) map[string]any {
	return map[string]any{"idempotency_key": key, "trigger": map[string]any{"payload": map[string]any{"lead": lead}}}
}

// finish waits for the run to end and returns it.
func (r *rig) finish(tenant, run string) resp {
	r.t.Helper()
	var x resp
	r.until("run "+run+" to end", func() bool {
		x = r.want(200, "GET", "/v1/tenants/"+tenant+"/runs/"+run, nil)
		switch x.str("status") {
		case "succeeded", "failed", "cancelled":
			return true
		}
		return false
	})
	return x
}
