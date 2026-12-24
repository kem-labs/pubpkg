// Package server is pubpkg's HTTP server: routing, middleware and lifecycle.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Checker is a dependency whose health decides readiness.
type Checker interface {
	Ping(ctx context.Context) error
}

// Options configures the handler.
type Options struct {
	Logger *slog.Logger
	// Checks are the dependencies /readyz reports on, by name.
	Checks map[string]Checker
	// Register, when set, adds further routes to the server's mux.
	Register func(mux *http.ServeMux)
	// Rewrite, when set, wraps routing. It is where a path prefix is removed,
	// inside the logging middleware so that logs show the path as requested.
	Rewrite func(http.Handler) http.Handler
	// ClientAddr, when set, returns the address of the client that made a
	// request, which behind a reverse proxy is not the connection's. It is
	// what RemoteAddr reports, the audit log records and limits count by.
	ClientAddr func(*http.Request) string
	// RateLimit, when set, bounds the requests of each client.
	RateLimit *RateLimit
	// Observer, when set, is told about every answered request.
	Observer Observer
}

// Observer receives measurements of the requests served.
type Observer interface {
	// Request reports one answered request. route is the pattern that
	// matched it, such as "GET /api/packages/{package}".
	Request(method, route string, code int, took time.Duration)
	// InFlight reports a request starting (1) or ending (-1).
	InFlight(delta float64)
	// RateLimited reports a request refused by the rate limit.
	RateLimited()
}

// NewHandler returns the root handler with all middleware applied.
func NewHandler(o Options) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.Handle("GET /readyz", readyzHandler(o))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "No such resource.")
	})

	if o.Register != nil {
		o.Register(mux)
	}

	var h http.Handler = mux
	if o.Observer != nil {
		h = noteRoute(mux)
	}
	if o.Rewrite != nil {
		h = o.Rewrite(h)
	}
	h = recoverPanics(o.Logger, h)
	if o.RateLimit != nil && o.RateLimit.PerMinute > 0 {
		var limited func()
		if o.Observer != nil {
			limited = o.Observer.RateLimited
		}
		h = rateLimit(o.RateLimit, limited, h)
	}
	if o.Observer != nil {
		h = observe(o.Observer, h)
	}
	h = accessLog(o.Logger, h)
	h = requestID(o.ClientAddr, h)
	return h
}

// handleHealthz answers liveness probes: the process is up and serving.
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readyCheckTimeout bounds each dependency check.
const readyCheckTimeout = 5 * time.Second

// readyzHandler answers readiness probes: every dependency is usable. Failure
// details go to the log, not to the response, which is unauthenticated.
func readyzHandler(o Options) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
		defer cancel()

		status := http.StatusOK
		checks := make(map[string]string, len(o.Checks))
		for name, c := range o.Checks {
			checks[name] = "ok"
			if err := c.Ping(ctx); err != nil {
				checks[name] = "failed"
				status = http.StatusServiceUnavailable
				o.Logger.ErrorContext(r.Context(), "readiness check failed", "check", name, "error", err)
			}
		}

		overall := "ok"
		if status != http.StatusOK {
			overall = "unavailable"
		}
		writeJSON(w, status, map[string]any{"status": overall, "checks": checks})
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// writeError writes an error in the shape the pub repository specification
// defines, which the dart client knows how to display.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// Serve accepts connections on ln until ctx is cancelled, then shuts down
// gracefully, giving in-flight requests up to shutdownTimeout to finish.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, shutdownTimeout time.Duration, logger *slog.Logger) error {
	srv := &http.Server{
		Handler: h,
		// Bounds how long a client may take to send its headers, which stops
		// idle connections from piling up. Bodies and responses are not
		// bounded here because archive transfers can legitimately be slow.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down", "timeout", shutdownTimeout.String())
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		srv.Close()
		return errors.Join(errors.New("shutdown did not complete in time"), err)
	}
	return nil
}
