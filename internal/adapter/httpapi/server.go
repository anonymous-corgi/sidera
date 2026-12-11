package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

const maxRequestBodyBytes = 4 * 1024 * 1024

// Principal binds an authenticated HTTP Bearer credential to an actor identity
// and privilege tier so write permissions and attribution derive from the
// credential rather than caller-supplied JSON fields (Arch P1 #3).
type Principal struct {
	Actor   string // Verified actor identity bound to this credential (empty defaults to "http")
	IsAdmin bool   // Permits /v1/resolve and privileged /v1/discover & /v1/reflect operations
	IsHuman bool   // Marks a separately authenticated human credential (required for human_approved write authority)
}

// Options configures the thin HTTP REST adapter.
type Options struct {
	ListenAddr  string
	AuthToken   string               // Required if binding to a non-loopback address (unless Principals is set); protects /v1/*
	WorkerActor string               // Optional actor identity bound to AuthToken for /v1/write (defaults to "http")
	AdminToken  string               // Optional separate admin token required for /v1/resolve and privileged mutations
	AdminActor  string               // Optional actor identity bound to AdminToken (sets IsHuman when matching IsHumanActor)
	Principals  map[string]Principal // Optional per-token principal bindings (worker, permitted-actor, or human credentials)
	Version     string
	Commit      string
	// IsHumanActor reports whether a per-call actor matches configured
	// governance.human_actors. When nil and eng is *engine.CoreEngine,
	// NewHandler falls back to eng.IsHumanActor automatically.
	IsHumanActor func(string) bool
}

// ValidateListenAuth enforces network safety: binding to a non-loopback
// interface requires an explicit AuthToken.
func ValidateListenAuth(listenAddr, authToken string) error {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", listenAddr, err)
	}
	if isLoopbackHost(host) {
		return nil
	}
	if strings.TrimSpace(authToken) == "" {
		return fmt.Errorf("refusing to bind non-loopback address %q without an HTTP auth token (set SIDERA_HTTP_TOKEN)", listenAddr)
	}
	return nil
}

func validateOptionsAuth(opts Options) error {
	if len(opts.Principals) > 0 {
		for tok := range opts.Principals {
			if strings.TrimSpace(tok) != "" {
				return ValidateListenAuth(opts.ListenAddr, tok)
			}
		}
	}
	return ValidateListenAuth(opts.ListenAddr, opts.AuthToken)
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NewHandler returns an http.Handler exposing /healthz and the 6 RPC-style
// POST /v1/{verb} endpoints backed directly by memory.Engine.
func NewHandler(eng memory.Engine, opts Options) http.Handler {
	ver := opts.Version
	if ver == "" {
		ver = "0.5.0"
	}
	commit := strings.TrimSpace(opts.Commit)
	isHumanFn := opts.IsHumanActor
	if isHumanFn == nil {
		if ce, ok := eng.(*engine.CoreEngine); ok {
			isHumanFn = ce.IsHumanActor
		}
	}
	isHumanName := func(actor string) bool {
		a := strings.TrimSpace(actor)
		if a == "" {
			return false
		}
		return strings.EqualFold(a, "human") || (isHumanFn != nil && isHumanFn(a))
	}
	rejectWorkerHumanActor := func(p Principal, actor string) error {
		if p.IsAdmin || p.IsHuman {
			return nil
		}
		if isHumanName(actor) {
			return fmt.Errorf("%w: worker HTTP token cannot impersonate a human operator identity; authenticate with AdminToken or a human credential", memory.ErrForbidden)
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"status":  "ok",
			"service": "sidera",
			"version": ver,
		}
		if commit != "" {
			body["commit"] = commit
		}
		writeJSON(w, http.StatusOK, body)
	})

	mountVerb(mux, "POST /v1/catalog", opts, isHumanFn, false, func(ctx context.Context, _ Principal, req memory.CatalogRequest) (memory.CatalogResponse, error) {
		return eng.Catalog(ctx, req)
	})
	mountVerb(mux, "POST /v1/recall", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.RecallRequest) (memory.RecallResponse, error) {
		if err := rejectWorkerHumanActor(p, req.Actor); err != nil {
			return memory.RecallResponse{}, err
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = defaultPrincipalActor(p)
		}
		return eng.Recall(ctx, req)
	})
	mountVerb(mux, "POST /v1/record", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.RecordRequest) (memory.RecordResponse, error) {
		if err := rejectWorkerHumanActor(p, req.Actor); err != nil {
			return memory.RecordResponse{}, err
		}
		for _, item := range req.Batch {
			if err := rejectWorkerHumanActor(p, item.Actor); err != nil {
				return memory.RecordResponse{}, err
			}
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = defaultPrincipalActor(p)
		}
		return eng.Record(ctx, req)
	})
	mountVerb(mux, "POST /v1/write", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.WriteRequest) (memory.WriteResponse, error) {
		// Arch P1 #3: Always derive write actor identity and privileges from the
		// authenticated HTTP credential, never from caller-supplied JSON fields.
		boundActor := defaultPrincipalActor(p)
		if !p.IsHuman && isHumanName(boundActor) {
			err := fmt.Errorf("%w: credential bound to human identity %q is not authorized as a human credential", memory.ErrForbidden, boundActor)
			return memory.WriteResponse{Outcome: "refused", Reason: err.Error()}, err
		}
		if reqActor := strings.TrimSpace(req.Actor); reqActor != "" && !strings.EqualFold(reqActor, boundActor) {
			err := fmt.Errorf("%w: HTTP write per-call actor %q differs from authenticated credential principal %q", memory.ErrForbidden, reqActor, boundActor)
			return memory.WriteResponse{Outcome: "refused", Reason: err.Error()}, err
		}
		req.Actor = boundActor
		return eng.Write(ctx, req)
	})
	mountVerb(mux, "POST /v1/watch", opts, isHumanFn, false, func(ctx context.Context, _ Principal, req memory.WatchRequest) (memory.WatchResponse, error) {
		if req.TimeoutSeconds <= 0 || req.TimeoutSeconds > 300 {
			req.TimeoutSeconds = 55
		}
		return eng.Watch(ctx, req)
	})
	mountVerb(mux, "POST /v1/discover", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
		if err := rejectWorkerHumanActor(p, req.Actor); err != nil {
			return memory.DiscoverResponse{}, err
		}
		if !p.IsAdmin {
			if strings.EqualFold(strings.TrimSpace(req.Mode), "presaturate") && len(req.RootPaths) > 0 {
				wouldReg := true
				if ce, ok := eng.(*engine.CoreEngine); ok {
					wouldReg = ce.PresaturateWouldRegisterNewRoot(ctx, req.RootPaths)
				}
				if wouldReg {
					return memory.DiscoverResponse{}, fmt.Errorf("%w: registering a new root over HTTP requires AdminToken", memory.ErrForbidden)
				}
			}
			if engine.IsPrivilegedDiscoverRequest(req) {
				if strings.EqualFold(strings.TrimSpace(req.Mode), "register_root") {
					return memory.DiscoverResponse{}, fmt.Errorf("%w: registering a new root over HTTP requires AdminToken", memory.ErrForbidden)
				}
				return memory.DiscoverResponse{}, fmt.Errorf("%w: privileged root lifecycle, promotion_policy, or store marker mutations over HTTP require AdminToken", memory.ErrForbidden)
			}
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = defaultPrincipalActor(p)
		}
		return eng.Discover(ctx, req)
	})
	mountVerb(mux, "POST /v1/reflect", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.ReflectRequest) (memory.ReflectResponse, error) {
		if err := rejectWorkerHumanActor(p, req.Actor); err != nil {
			return memory.ReflectResponse{}, err
		}
		if !p.IsAdmin && engine.IsPrivilegedReflectRequest(req) {
			return memory.ReflectResponse{}, fmt.Errorf("%w: privileged reflect mutations (dismiss, compact_signals) over HTTP require AdminToken", memory.ErrForbidden)
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = defaultPrincipalActor(p)
		}
		return eng.Reflect(ctx, req)
	})

	// #252: Worker-accessible revert endpoint (credential-bound actor, matching /v1/write & MCP sidera_revert).
	mountVerb(mux, "POST /v1/revert", opts, isHumanFn, false, func(ctx context.Context, p Principal, req memory.ResolveRequest) (memory.ResolveResponse, error) {
		boundActor := defaultPrincipalActor(p)
		if !p.IsHuman && isHumanName(boundActor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: credential bound to human identity %q is not authorized as a human credential", memory.ErrForbidden, boundActor)
		}
		if reqActor := strings.TrimSpace(req.Actor); reqActor != "" && !strings.EqualFold(reqActor, boundActor) {
			return memory.ResolveResponse{}, fmt.Errorf("%w: HTTP revert per-call actor %q differs from authenticated credential principal %q", memory.ErrForbidden, reqActor, boundActor)
		}
		req.Mode = "single"
		req.Decision = "revert"
		req.Actor = boundActor
		return eng.Resolve(ctx, req)
	})

	mountVerb(mux, "POST /v1/resolve", opts, isHumanFn, true, func(ctx context.Context, p Principal, req memory.ResolveRequest) (memory.ResolveResponse, error) {
		if bound := strings.TrimSpace(p.Actor); bound != "" {
			if reqActor := strings.TrimSpace(req.Actor); reqActor != "" && !strings.EqualFold(reqActor, bound) {
				return memory.ResolveResponse{}, fmt.Errorf("%w: HTTP resolve per-call actor %q differs from authenticated credential principal %q", memory.ErrForbidden, reqActor, bound)
			}
			req.Actor = bound
		} else if strings.TrimSpace(req.Actor) == "" {
			// #97b: Never default HTTP resolve actor to a privileged name.
			req.Actor = "http"
		}
		return eng.Resolve(ctx, req)
	})

	return mux
}

func defaultPrincipalActor(p Principal) string {
	if a := strings.TrimSpace(p.Actor); a != "" {
		return a
	}
	return "http"
}

func mountVerb[Req, Resp any](
	mux *http.ServeMux,
	pattern string,
	opts Options,
	isHumanFn func(string) bool,
	adminOnly bool,
	fn func(context.Context, Principal, Req) (Resp, error),
) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ok, principal := authPrincipal(r, opts, isHumanFn, adminOnly)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sidera"`)
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "unauthorized: valid Bearer token required",
			})
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
			return
		}

		var req Req
		if len(strings.TrimSpace(string(body))) > 0 {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("invalid JSON: %v", err)})
				return
			}
			var trailing any
			if err := dec.Decode(&trailing); err != io.EOF {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: trailing data after request body"})
				return
			}
		}

		resp, err := fn(r.Context(), principal, req)
		if err != nil {
			writeJSON(w, statusForEngineError(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
}

// statusForEngineError maps typed engine errors to semantic HTTP status codes (#68, #88):
// 403 Forbidden, 404 Not Found, 409 Conflict, 400 Bad Request, or 500 Internal Server Error.
func statusForEngineError(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	if errors.Is(err, memory.ErrForbidden) {
		return http.StatusForbidden
	}
	if errors.Is(err, memory.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound
	}
	if errors.Is(err, memory.ErrConflict) {
		return http.StatusConflict
	}
	if errors.Is(err, memory.ErrInvalidInput) {
		return http.StatusBadRequest
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not found") || strings.Contains(msg, "no rows in result set"):
		return http.StatusNotFound
	case strings.Contains(msg, "conflict") ||
		strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "already \"") ||
		strings.Contains(msg, "concurrent") ||
		strings.Contains(msg, "is no longer open") ||
		strings.Contains(msg, "acquire ") && strings.Contains(msg, "lock") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "needs_rebase"):
		return http.StatusConflict
	case strings.Contains(msg, "sqlite_") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "input/output error") ||
		strings.Contains(msg, "write proposal markdown") ||
		strings.Contains(msg, "write snapshot mirror"):
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

// authPrincipal verifies the Bearer token and binds caller identity & privilege
// to the authenticated credential rather than any self-declared JSON actor string.
func authPrincipal(r *http.Request, opts Options, isHumanFn func(string) bool, adminOnly bool) (ok bool, p Principal) {
	auth := strings.TrimSpace(opts.AuthToken)
	admin := strings.TrimSpace(opts.AdminToken)
	hasPrincipals := false
	for tok, cand := range opts.Principals {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		hasPrincipals = true
		if bearerMatches(r, tok) {
			cand.Actor = strings.TrimSpace(cand.Actor)
			if adminOnly && !cand.IsAdmin {
				return false, Principal{}
			}
			return true, cand
		}
	}

	adminActor := strings.TrimSpace(opts.AdminActor)
	adminIsHuman := adminActor != "" && (strings.EqualFold(adminActor, "human") || (isHumanFn != nil && isHumanFn(adminActor)))
	workerActor := strings.TrimSpace(opts.WorkerActor)

	if adminOnly {
		if admin != "" {
			if bearerMatches(r, admin) {
				return true, Principal{Actor: adminActor, IsAdmin: true, IsHuman: adminIsHuman}
			}
			return false, Principal{}
		}
		if hasPrincipals {
			return false, Principal{}
		}
		if auth == "" {
			return true, Principal{Actor: workerActor, IsAdmin: true, IsHuman: false}
		}
		if bearerMatches(r, auth) {
			return true, Principal{Actor: workerActor, IsAdmin: true, IsHuman: false}
		}
		return false, Principal{}
	}

	if admin != "" && bearerMatches(r, admin) {
		return true, Principal{Actor: adminActor, IsAdmin: true, IsHuman: adminIsHuman}
	}
	if auth == "" && !hasPrincipals {
		return true, Principal{Actor: workerActor, IsAdmin: admin == "", IsHuman: false}
	}
	if auth != "" && bearerMatches(r, auth) {
		return true, Principal{Actor: workerActor, IsAdmin: admin == "" && !hasPrincipals, IsHuman: false}
	}
	return false, Principal{}
}

func bearerMatches(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	provided := strings.TrimSpace(header[len(prefix):])
	if len(provided) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Serve runs the HTTP server until ctx is cancelled.
func Serve(ctx context.Context, eng memory.Engine, opts Options) error {
	if opts.ListenAddr == "" {
		opts.ListenAddr = "127.0.0.1:8765"
	}
	if err := validateOptionsAuth(opts); err != nil {
		return err
	}

	srv := &http.Server{
		Addr:    opts.ListenAddr,
		Handler: NewHandler(eng, opts),
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		_ = srv.Shutdown(context.Background())
		return nil
	case err := <-errCh:
		return err
	}
}
