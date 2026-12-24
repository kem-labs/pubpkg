// Package audit records who changed what.
package audit

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Actors that are not users.
const (
	ActorCLI       = "cli"       // the command line, on the server itself
	ActorAnonymous = "anonymous" // a request without credentials
)

// Store is the part of meta.Store the recorder needs.
type Store interface {
	AppendAudit(ctx context.Context, e meta.AuditEvent) error
}

// Recorder writes audit events to the store and to the log.
type Recorder struct {
	Store  Store
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// ActorName is how an actor appears in the log. A nil actor is the command
// line, which is the only caller that acts without one.
func ActorName(a *access.Actor) string {
	if a == nil {
		return ActorCLI
	}
	return a.User.Email
}

// Record stores an event. details must not contain secrets. A failure to
// store it is logged and does not fail the action it describes, which has
// already happened; the log line is then the only record.
func (r *Recorder) Record(ctx context.Context, actor, action, target string, details map[string]any) {
	if r == nil {
		return
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	raw := json.RawMessage("{}")
	if len(details) > 0 {
		if b, err := json.Marshal(details); err == nil {
			raw = b
		}
	}
	e := meta.AuditEvent{
		Time: now, Actor: actor, Action: action, Target: target, Details: raw,
		RequestID: server.RequestID(ctx), RemoteAddr: server.RemoteAddr(ctx),
	}
	attrs := []any{"actor", actor, "action", action, "target", target, "details", string(raw), "request_id", e.RequestID}
	// The event must be kept even if the request that caused it is gone.
	if err := r.Store.AppendAudit(context.WithoutCancel(ctx), e); err != nil {
		r.Logger.ErrorContext(ctx, "audit event could not be stored", append(attrs, "error", err)...)
		return
	}
	r.Logger.InfoContext(ctx, "audit", attrs...)
}
