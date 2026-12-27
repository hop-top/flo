// Package api is the HTTP API of `flo api serve` (docs/spec/service-api.yaml):
// a host platform manages the flows and runs of its tenants. The engine does
// the work and enforces the restrictions; this package authenticates, bounds
// and translates.
//
// Every route but the health probes needs the service token. A tenant is
// named in the path and every read and write goes through that tenant's own
// store.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// Limits of one server.
const (
	// MinTokenLen is the shortest service token accepted.
	MinTokenLen = 32
	// MaxBody is the largest request body.
	MaxBody = 1 << 20
	// maxInFlight bounds the requests handled at once; more are refused.
	maxInFlight = 64
	// maxPerTenant bounds the requests of one tenant handled at once, so one
	// tenant never holds every slot.
	maxPerTenant = 16
	// requestTimeout bounds the work of one request.
	requestTimeout = 20 * time.Second
	maxHeaderBytes = 16 << 10
)

// Server is the API over one engine.
type Server struct {
	eng   *serve.Engine
	token [sha256.Size]byte
	log   *slog.Logger
	mux   *http.ServeMux
	slots chan struct{}

	mu   sync.Mutex
	busy map[string]int // requests in flight by the tenant named in the path
}

// New returns the server. A token shorter than MinTokenLen is a usage error,
// which never repeats the token.
func New(eng *serve.Engine, token string, log *slog.Logger) (*Server, error) {
	if len(token) < MinTokenLen {
		return nil, core.Errorf(core.CodeUsage, "the service token needs at least %d characters", MinTokenLen)
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Server{eng: eng, token: sha256.Sum256([]byte(token)), log: log, mux: http.NewServeMux(), slots: make(chan struct{}, maxInFlight), busy: map[string]int{}}
	s.routes()
	return s, nil
}

// handler answers a request with a status and a body, or an error.
type handler func(ctx context.Context, r *http.Request) (int, any, error)

func (s *Server) routes() {
	const t = "/v1/tenants/{tenant}"
	// Tenant management takes the tenant's gate itself: a purge closes it.
	s.handle("PUT "+t, s.putTenant)
	s.handle("DELETE "+t, s.deleteTenant)
	for pattern, h := range map[string]func(context.Context, *http.Request, core.TenantID) (int, any, error){
		"GET " + t:                             s.getTenant,
		"PUT " + t + "/secrets/{name}":         s.putSecret,
		"DELETE " + t + "/secrets/{name}":      s.deleteSecret,
		"POST " + t + "/flows":                 s.applyFlow,
		"GET " + t + "/flows":                  s.listFlows,
		"DELETE " + t + "/flows/{flow}":        s.deleteFlow,
		"POST " + t + "/flows/{flow}/activate": s.activateFlow,
		"POST " + t + "/flows/{flow}/pause":    s.pauseFlow,
		"POST " + t + "/flows/{flow}/runs":     s.startRun,
		"GET " + t + "/flows/{flow}/fires":     s.listFires,
		"GET " + t + "/runs":                   s.listRuns,
		"GET " + t + "/runs/{run}":             s.getRun,
		"POST " + t + "/runs/{run}/cancel":     s.cancelRun,
	} {
		s.handle(pattern, s.tenant(h))
	}
}

// tenant resolves the tenant of the path and holds it for the request.
func (s *Server) tenant(h func(context.Context, *http.Request, core.TenantID) (int, any, error)) handler {
	return func(ctx context.Context, r *http.Request) (int, any, error) {
		t, err := core.ParseTenant(r.PathValue("tenant"))
		if err != nil {
			return 0, nil, err //nolint:wrapcheck // *core.Error
		}
		// Before the gate, so a name that is no tenant leaves nothing behind.
		if err := s.eng.ServiceTenant(t); err != nil {
			return 0, nil, err //nolint:wrapcheck // *core.Error
		}
		ctx, release, err := s.eng.Use(ctx, t)
		if err != nil {
			return 0, nil, err //nolint:wrapcheck // *core.Error
		}
		defer release()
		if err := s.eng.ServiceTenant(t); err != nil {
			return 0, nil, err //nolint:wrapcheck // *core.Error
		}
		return h(ctx, r, t)
	}
}

func (s *Server) handle(pattern string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		leave, ok := s.enter(r.PathValue("tenant"))
		if !ok {
			write(w, http.StatusServiceUnavailable, problem("unavailable", "too many requests of this tenant at once", core.TransienceTransient))
			return
		}
		defer leave()
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		status, body, err := h(ctx, r)
		if err != nil {
			status, body = s.failure(err)
			var ce *core.Error
			if errors.As(err, &ce) {
				if after, ok := ce.Detail["retry_after"].(int); ok {
					w.Header().Set("Retry-After", strconv.Itoa(after))
				}
			}
		}
		write(w, status, body)
		// The route and the tenant; never headers, bodies or queries.
		s.log.Info("api", "route", pattern, "tenant", r.PathValue("tenant"), "status", status, "ms", time.Since(start).Milliseconds())
	})
}

// enter counts one request of a tenant in; ok is false when it has too many.
func (s *Server) enter(tenant string) (leave func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[tenant] >= maxPerTenant {
		return nil, false
	}
	s.busy[tenant]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.busy[tenant]--; s.busy[tenant] == 0 {
			delete(s.busy, tenant)
		}
	}, true
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("api: panic", "panic", p)
			write(w, http.StatusInternalServerError, problem("internal", "internal error", core.TransienceUnknown))
		}
	}()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if s.health(w, r) {
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		write(w, http.StatusUnauthorized, problem("unauthorized", "a valid service token is required", core.TransiencePermanent))
		return
	}
	// Start-up walks the tenants without their gates: nothing is served
	// until it is over.
	if !s.eng.Ready() {
		write(w, http.StatusServiceUnavailable, problem("unavailable", "the engine is starting", core.TransienceTransient))
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		write(w, http.StatusServiceUnavailable, problem("unavailable", "too many requests at once", core.TransienceTransient))
		return
	}
	// The mux's own refusals are plain text; answer them as errors of the API.
	if _, pattern := s.mux.Handler(r); pattern == "" {
		if s.otherMethod(r) {
			write(w, http.StatusMethodNotAllowed, problem("method_not_allowed", "the route does not take this method", core.TransiencePermanent))
			return
		}
		write(w, http.StatusNotFound, problem("not_found", "no such route", core.TransiencePermanent))
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) otherMethod(r *http.Request) bool {
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, pattern := s.mux.Handler(probe); pattern != "" {
			return true
		}
	}
	return false
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	ready := false
	switch r.URL.Path {
	case "/healthz":
		write(w, http.StatusOK, probe{Status: "ok"})
		return true
	case "/readyz":
		ready = s.eng.Ready()
	default:
		return false
	}
	if !ready {
		write(w, http.StatusServiceUnavailable, probe{Status: "unavailable"})
		return true
	}
	// A tenant that could not be taken up does not make the service
	// unready. Which tenant is told with the token only.
	out := probe{Status: "ok"}
	failed := s.eng.FailedTenants()
	out.Failed = len(failed)
	if s.authorized(r) {
		out.Tenants = failed
	}
	write(w, http.StatusOK, out)
	return true
}

// probe is the body of a health probe.
type probe struct {
	Status  string                `json:"status"`
	Failed  int                   `json:"failed,omitempty"`
	Tenants []serve.TenantFailure `json:"failed_tenants,omitempty"`
}

// authorized compares digests, so the time taken says nothing of the token.
func (s *Server) authorized(r *http.Request) bool {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	got := sha256.Sum256([]byte(token))
	match := subtle.ConstantTimeCompare(got[:], s.token[:]) == 1
	return ok && strings.EqualFold(scheme, "Bearer") && match
}

// errorBody is the body of every error.
type errorBody struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string        `json:"code"`
	Message string        `json:"message"`
	Class   string        `json:"class"`
	Issues  []serve.Issue `json:"issues,omitempty"`
}

func problem(code, msg string, class core.Transience) errorBody {
	return errorBody{apiError{Code: code, Message: msg, Class: string(class)}}
}

// errStatus answers an error with a status of its own.
type errStatus struct {
	status int
	code   string
	msg    string
}

func (e *errStatus) Error() string { return e.code + ": " + e.msg }

func (s *Server) failure(err error) (int, errorBody) {
	var es *errStatus
	if errors.As(err, &es) {
		return es.status, problem(es.code, es.msg, core.TransiencePermanent)
	}
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return http.StatusRequestEntityTooLarge, problem("body_too_large", "the request body is too large", core.TransiencePermanent)
	}
	var ce *core.Error
	if !errors.As(err, &ce) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return http.StatusServiceUnavailable, problem("unavailable", "the request did not finish in time", core.TransienceTransient)
		}
		s.log.Error("api: failed", "error", err)
		return http.StatusInternalServerError, problem("internal", "internal error", core.TransienceUnknown)
	}
	body := problem(string(ce.Code), ce.Message, ce.Class())
	// A refused flow document carries every finding.
	if issues, ok := ce.Detail["issues"].([]serve.Issue); ok {
		body.Error.Issues = issues
		return http.StatusUnprocessableEntity, body
	}
	switch {
	case ce.Code == core.CodeInternal:
		// The message may name files of the server.
		s.log.Error("api: failed", "error", err)
		return http.StatusInternalServerError, problem("internal", "internal error", core.TransienceUnknown)
	case ce.Code == core.CodePayloadTooLarge:
		return http.StatusRequestEntityTooLarge, body
	case ce.Code == core.CodeStartRate:
		return http.StatusTooManyRequests, body
	case ce.Code == core.CodeStorageQuota:
		return http.StatusInsufficientStorage, body
	case ce.Code == core.CodeFlowRestricted || ce.Code == core.CodeInvalidFlow || unprocessable(ce.Code):
		return http.StatusUnprocessableEntity, body
	case ce.Exit() == core.ExitUsage:
		return http.StatusBadRequest, body
	case ce.Exit() == core.ExitNotFound:
		return http.StatusNotFound, body
	case ce.Exit() == core.ExitConflict:
		return http.StatusConflict, body
	case ce.Exit() == core.ExitPermission:
		return http.StatusForbidden, body
	case ce.Exit() == core.ExitTransient:
		return http.StatusServiceUnavailable, body
	}
	return http.StatusInternalServerError, body
}

// unprocessable are the codes of a request that is well formed and allowed
// but that the flow cannot be run with.
func unprocessable(c core.Code) bool {
	switch c {
	case core.CodeEvalError, core.CodeUnresolvedRef, core.CodeExpressionLimit, core.CodeRunLimit, core.CodeInputInvalid:
		return true
	}
	return false
}

func write(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // the client is gone when this fails
}

// decode reads a JSON body into v. An empty body leaves v alone when optional.
func decode(r *http.Request, v any, optional bool) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err //nolint:wrapcheck // *http.MaxBytesError
	}
	if len(raw) == 0 && optional {
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		return &errStatus{http.StatusUnsupportedMediaType, "unsupported_media_type", "send application/json"}
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	d.UseNumber() // a large integer keeps its digits
	if err := d.Decode(v); err != nil {
		return core.Errorf(core.CodeUsage, "request body: %v", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return core.New(core.CodeUsage, "request body: more than one JSON value")
	}
	return nil
}

// CheckListen refuses a listen address that is not explicitly private: an
// empty host, a name other than localhost, or a public address. 0.0.0.0 and
// :: are accepted when written out, for a container on a private network.
func CheckListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return core.Errorf(core.CodeUsage, "listen address %q: want host:port", addr)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	cgnat := &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}
	if ip == nil || (!ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !cgnat.Contains(ip)) {
		return core.Errorf(core.CodeUsage, "listen address %q: name a loopback or private address", addr).
			WithSuggestion("127.0.0.1:8787")
	}
	return nil
}

// Serve runs the engine and the API on l until ctx is done or either fails.
func Serve(ctx context.Context, s *Server, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hs := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	engine := make(chan error, 1)
	go func() {
		engine <- s.eng.Serve(ctx)
		cancel()
	}()
	served := make(chan error, 1)
	go func() {
		served <- hs.Serve(l)
		cancel()
	}()
	<-ctx.Done()
	stop, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	err := hs.Shutdown(stop)
	if serr := <-served; !errors.Is(serr, http.ErrServerClosed) {
		err = errors.Join(err, serr)
	}
	return errors.Join(<-engine, err)
}
