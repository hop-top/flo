//go:build !windows

package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	// URI is the path and query as they arrived, escapes and all.
	URI string
}

// platform is the fake host platform the actions call.
type platform struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []call
	status int
	// block, when not nil, holds every request until it is closed.
	block chan struct{}
	// of and held are status and block for one tenant's key alone.
	of   map[string]int
	held map[string]chan struct{}
	// reply is the body answered; bodies answers requests holding a text.
	reply  string
	bodies map[string]struct {
		status int
		after  time.Duration
	}
}

func newPlatform(t *testing.T) *platform {
	p := &platform{status: http.StatusOK, of: map[string]int{}, held: map[string]chan struct{}{}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		auth := r.Header.Get("Authorization")
		p.calls = append(p.calls, call{r.Method, r.URL.Path, auth, r.Header.Get("Idempotency-Key"), string(body), r.RequestURI})
		status, block := p.status, p.block
		if s, ok := p.of[auth]; ok {
			status = s
		}
		if b, ok := p.held[auth]; ok {
			block = b
		}
		reply := p.reply
		var after time.Duration
		for text, a := range p.bodies {
			if strings.Contains(string(body), text) {
				status, after = a.status, a.after
			}
		}
		p.mu.Unlock()
		time.Sleep(after)
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if reply == "" {
			reply = `{"ok":true}`
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *platform) got() []call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]call(nil), p.calls...)
}

// answer sets the body of every answer.
func (p *platform) answer(body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reply = body
}

// body sets how a request holding text is answered, and after how long.
func (p *platform) body(text string, status int, after time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bodies == nil {
		p.bodies = map[string]struct {
			status int
			after  time.Duration
		}{}
	}
	p.bodies[text] = struct {
		status int
		after  time.Duration
	}{status, after}
}

// timeout is a context that ends after d.
func timeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// tenant sets how the platform answers one tenant's key.
func (p *platform) tenant(name string, status int, block chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.of["Bearer key-of-"+name], p.held["Bearer key-of-"+name] = status, block
}

// calledBy counts the calls made with one tenant's key.
func (p *platform) calledBy(name string) int {
	n := 0
	for _, c := range p.got() {
		if c.Auth == "Bearer key-of-"+name {
			n++
		}
	}
	return n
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
	cfg  serve.Config
	stop func()
	// installed are the templates the rig wrote, by name@version.
	installed map[string]string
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
	r.cfg = cfg
	r.start()
	t.Cleanup(func() { r.stop() })
	return r
}

// start opens the engine on the rig's data root and serves it.
func (r *rig) start() {
	t, cfg := r.t, r.cfg
	t.Helper()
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
	srv := r.srv
	var once sync.Once
	r.stop = func() {
		once.Do(func() {
			srv.Close()
			cancel()
			if err := <-done; err != nil {
				t.Errorf("engine: %v", err)
			}
			_ = eng.Close(context.Background())
		})
	}
	r.until("the engine to be ready", eng.Ready)
}

// restart stops the engine and opens a new one on the same data root.
func (r *rig) restart() {
	r.t.Helper()
	r.stop()
	r.start()
}

func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(90 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) { // the race detector on a busy host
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

var flowHead = regexp.MustCompile(`(?s)^.*?\bflow: (\S+)\nversion: (\S+)\n`)

// template installs document as a template and returns its name and version:
// the document's own, unless another document holds that one. Templates are
// read at start, so the engine is restarted for a new one.
func (r *rig) template(document string) (name, version string) {
	r.t.Helper()
	m := flowHead.FindStringSubmatch(document)
	if m == nil {
		r.t.Fatalf("no flow and version: %s", document)
	}
	name, version = m[1], m[2]
	if held, ok := r.installed[name+"@"+version]; ok && held != document {
		sum := sha256.Sum256([]byte(document))
		version += "-" + hex.EncodeToString(sum[:4])
		document = strings.Replace(document, "version: "+m[2]+"\n", "version: "+version+"\n", 1)
	}
	if r.installed == nil {
		r.installed = map[string]string{}
	}
	if r.installed[name+"@"+version] != document {
		r.installed[name+"@"+version] = document
		writeTemplate(r.t, r.cfg.Root, name+"-"+version+".yaml", document)
		r.restart()
	}
	return name, version
}

// apply applies document, installed as a template, for a tenant.
func (r *rig) apply(tenant string, status int, document string) resp {
	r.t.Helper()
	name, version := r.template(document)
	return r.want(status, "POST", "/v1/tenants/"+tenant+"/flows", map[string]any{"template": name, "version": version})
}

// use applies and activates document.
func (r *rig) use(tenant, document string) {
	r.t.Helper()
	name, version := r.template(document)
	applied := r.do("POST", "/v1/tenants/"+tenant+"/flows", map[string]any{"template": name, "version": version})
	if applied.Status != 200 && applied.Status != 201 {
		r.t.Fatalf("apply = %s", applied.Raw)
	}
	r.want(200, "POST", "/v1/tenants/"+tenant+"/flows/"+name+"/activate", map[string]any{"version": applied.str("version", "hash")})
}

// install creates the tenant with its key and the flow active.
func (r *rig) install(tenant, document string) {
	r.t.Helper()
	r.template(document)
	r.tenant(tenant)
	r.use(tenant, document)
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
