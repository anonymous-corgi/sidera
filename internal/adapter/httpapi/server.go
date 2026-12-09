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

// Options configures the thin HTTP REST adapter.
type Options struct {
	ListenAddr string
	AuthToken  string // Required if binding to a non-loopback address; protects /v1/*
	AdminToken string // Optional separate admin token required for /v1/resolve and privileged mutations
	Version    string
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
		ver = "0.1.0"
	}
	isHumanFn := opts.IsHumanActor
	if isHumanFn == nil {
		if ce, ok := eng.(*engine.CoreEngine); ok {
			isHumanFn = ce.IsHumanActor
		}
	}
	rejectWorkerHumanActor := func(isAdmin bool, actor string) error {
		if isAdmin {
			return nil
		}
		a := strings.TrimSpace(actor)
		if a == "" {
			return nil
		}
		if strings.EqualFold(a, "human") || (isHumanFn != nil && isHumanFn(a)) {
			return fmt.Errorf("%w: worker HTTP token cannot impersonate a human operator identity; authenticate with AdminToken for human/admin operations", memory.ErrForbidden)
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"service": "sidera",
			"version": ver,
		})
	})

	mountVerb(mux, "POST /v1/catalog", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, _ bool, req memory.CatalogRequest) (memory.CatalogResponse, error) {
		return eng.Catalog(ctx, req)
	})
	mountVerb(mux, "POST /v1/recall", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, isAdmin bool, req memory.RecallRequest) (memory.RecallResponse, error) {
		if err := rejectWorkerHumanActor(isAdmin, req.Actor); err != nil {
			return memory.RecallResponse{}, err
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Recall(ctx, req)
	})
	mountVerb(mux, "POST /v1/record", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, isAdmin bool, req memory.RecordRequest) (memory.RecordResponse, error) {
		if err := rejectWorkerHumanActor(isAdmin, req.Actor); err != nil {
			return memory.RecordResponse{}, err
		}
		for _, item := range req.Batch {
			if err := rejectWorkerHumanActor(isAdmin, item.Actor); err != nil {
				return memory.RecordResponse{}, err
			}
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Record(ctx, req)
	})
	mountVerb(mux, "POST /v1/write", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, isAdmin bool, req memory.WriteRequest) (memory.WriteResponse, error) {
		if err := rejectWorkerHumanActor(isAdmin, req.Actor); err != nil {
			return memory.WriteResponse{Outcome: "refused", Reason: err.Error()}, err
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Write(ctx, req)
	})
	mountVerb(mux, "POST /v1/watch", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, _ bool, req memory.WatchRequest) (memory.WatchResponse, error) {
		if req.TimeoutSeconds <= 0 || req.TimeoutSeconds > 300 {
			req.TimeoutSeconds = 55
		}
		return eng.Watch(ctx, req)
	})
	mountVerb(mux, "POST /v1/discover", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, isAdmin bool, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
		if err := rejectWorkerHumanActor(isAdmin, req.Actor); err != nil {
			return memory.DiscoverResponse{}, err
		}
		if !isAdmin {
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
				return memory.DiscoverResponse{}, fmt.Errorf("%w: target curation and root/metadata mutations over HTTP require AdminToken", memory.ErrForbidden)
			}
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Discover(ctx, req)
	})
	mountVerb(mux, "POST /v1/reflect", opts.AuthToken, opts.AdminToken, false, func(ctx context.Context, isAdmin bool, req memory.ReflectRequest) (memory.ReflectResponse, error) {
		if err := rejectWorkerHumanActor(isAdmin, req.Actor); err != nil {
			return memory.ReflectResponse{}, err
		}
		if !isAdmin && engine.IsPrivilegedReflectRequest(req) {
			return memory.ReflectResponse{}, fmt.Errorf("%w: privileged reflect mutations (dismiss, verified, clear_misleading) over HTTP require AdminToken", memory.ErrForbidden)
		}
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Reflect(ctx, req)
	})

	mountVerb(mux, "POST /v1/resolve", opts.AuthToken, opts.AdminToken, true, func(ctx context.Context, _ bool, req memory.ResolveRequest) (memory.ResolveResponse, error) {
		// #97b: Never default HTTP resolve actor to a privileged name.
		if strings.TrimSpace(req.Actor) == "" {
			req.Actor = "http"
		}
		return eng.Resolve(ctx, req)
	})

	return mux
}

func mountVerb[Req, Resp any](
	mux *http.ServeMux,
	pattern string,
	authToken string,
	adminToken string,
	adminOnly bool,
	fn func(context.Context, bool, Req) (Resp, error),
) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ok, isAdmin := authCaller(r, authToken, adminToken, adminOnly)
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

		resp, err := fn(r.Context(), isAdmin, req)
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

// authCaller verifies the Bearer token and binds caller privilege to the
// authenticated credential rather than any self-declared JSON actor string.
// When AdminToken is configured:
//   - AdminToken is accepted on all /v1/* endpoints with isAdmin=true.
//   - AuthToken is accepted on non-admin endpoints with isAdmin=false (blocked
//     from /v1/resolve and from privileged /v1/discover & /v1/reflect mutations
//     and human actor impersonation).
//
// When AdminToken is empty, single-token (or loopback no-token) mode preserves
// backwards compatibility with isAdmin=true once AuthToken passes.
func authCaller(r *http.Request, authToken, adminToken string, adminOnly bool) (ok bool, isAdmin bool) {
	auth := strings.TrimSpace(authToken)
	admin := strings.TrimSpace(adminToken)

	if adminOnly {
		required := auth
		if admin != "" {
			required = admin
		}
		if required == "" {
			return true, true
		}
		if bearerMatches(r, required) {
			return true, true
		}
		return false, false
	}

	if admin != "" && bearerMatches(r, admin) {
		return true, true
	}
	if auth == "" {
		return true, admin == ""
	}
	if bearerMatches(r, auth) {
		return true, admin == ""
	}
	return false, false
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
	if err := ValidateListenAuth(opts.ListenAddr, opts.AuthToken); err != nil {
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
