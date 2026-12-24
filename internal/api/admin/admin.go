// Package admin implements the management API under /api/v1: tokens, users,
// groups, access to packages and the audit log. openapi.yaml describes it.
package admin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

//go:embed openapi.yaml
var openAPI []byte

// Prefix is where the API is served.
const Prefix = "/api/v1"

// maxBody bounds a request body. Every request of this API is small.
const maxBody = 64 << 10

// API holds what the handlers need.
type API struct {
	Manage   *manage.Service
	Identify *auth.Identifier
	Base     *baseurl.Resolver
	Logger   *slog.Logger
}

// route is one operation. Routes returns them all, which is also what the
// OpenAPI description is checked against.
type route struct {
	Method, Path string
	// open routes need no credentials; self routes need any valid
	// credentials; the rest need a session or a token of the admin scope.
	open, self bool
	handle     func(a *API, w http.ResponseWriter, r *http.Request, by *access.Actor)
}

func routes() []route {
	return []route{
		{Method: "GET", Path: "/openapi.yaml", open: true, handle: (*API).spec},
		{Method: "GET", Path: "/me", self: true, handle: (*API).me},
		{Method: "POST", Path: "/device", open: true, handle: (*API).startDevice},
		{Method: "POST", Path: "/device/token", open: true, handle: (*API).deviceToken},
		{Method: "POST", Path: "/me/password", handle: (*API).changePassword},

		{Method: "GET", Path: "/tokens", handle: (*API).listTokens},
		{Method: "POST", Path: "/tokens", handle: (*API).createToken},
		{Method: "DELETE", Path: "/tokens/{id}", handle: (*API).revokeToken},

		{Method: "GET", Path: "/users", handle: (*API).listUsers},
		{Method: "POST", Path: "/users", handle: (*API).createUser},
		{Method: "GET", Path: "/users/{email}", handle: (*API).getUser},
		{Method: "PATCH", Path: "/users/{email}", handle: (*API).updateUser},

		{Method: "GET", Path: "/groups", handle: (*API).listGroups},
		{Method: "POST", Path: "/groups", handle: (*API).createGroup},
		{Method: "DELETE", Path: "/groups/{name}", handle: (*API).deleteGroup},
		{Method: "PUT", Path: "/groups/{name}/members/{email}", handle: (*API).addMember},
		{Method: "DELETE", Path: "/groups/{name}/members/{email}", handle: (*API).removeMember},

		{Method: "GET", Path: "/grants", handle: (*API).listGrants},
		{Method: "POST", Path: "/grants", handle: (*API).putGrant},
		{Method: "DELETE", Path: "/grants/{id}", handle: (*API).deleteGrant},

		{Method: "GET", Path: "/audit", handle: (*API).listAudit},

		{Method: "PUT", Path: "/packages/{name}/versions/{version}/retraction", handle: (*API).retract},
		{Method: "DELETE", Path: "/packages/{name}/versions/{version}/retraction", handle: (*API).restoreVersion},
		{Method: "PUT", Path: "/packages/{name}/discontinuation", handle: (*API).discontinue},
		{Method: "DELETE", Path: "/packages/{name}/discontinuation", handle: (*API).restorePackage},
		{Method: "DELETE", Path: "/packages/{name}/versions/{version}", handle: (*API).deleteVersion},
		{Method: "DELETE", Path: "/packages/{name}", handle: (*API).deletePackage},

		{Method: "GET", Path: "/upstream/packages", handle: (*API).listUpstream},
		{Method: "DELETE", Path: "/upstream/packages/{name}", handle: (*API).evictUpstream},
		{Method: "POST", Path: "/upstream/packages/{name}/refresh", handle: (*API).refreshUpstream},
	}
}

// Routes lists the API's operations as "METHOD /path", relative to Prefix.
func Routes() []string {
	var out []string
	for _, rt := range routes() {
		out = append(out, rt.Method+" "+rt.Path)
	}
	return out
}

// Register adds the API's routes to mux.
func (a *API) Register(mux *http.ServeMux) {
	for _, rt := range routes() {
		mux.HandleFunc(rt.Method+" "+Prefix+rt.Path, func(w http.ResponseWriter, r *http.Request) {
			// Answers describe accounts and access; nothing may keep them.
			w.Header().Set("Cache-Control", "no-store")
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			if rt.open {
				rt.handle(a, w, r, nil)
				return
			}
			by, ok := a.authenticate(w, r, rt.self)
			if !ok {
				return
			}
			rt.handle(a, w, r, by)
		})
	}
	// Unknown paths under the prefix get this API's kind of answer.
	mux.HandleFunc(Prefix+"/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "No such resource. See "+Prefix+"/openapi.yaml.")
	})
}

// ---- responses ----

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var me *manage.Error
	if errors.As(err, &me) {
		writeError(w, me.Status, me.Code, me.Message)
		return
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "The request body is too large.")
		return
	}
	id := server.RequestID(r.Context())
	a.Logger.ErrorContext(r.Context(), "request failed", "error", err, "path", r.URL.Path, "request_id", id)
	writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error. Request ID: "+id)
}

// ---- authentication ----

func unsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

// authenticate identifies the caller. Routes that are not "self" routes
// need the right to manage: a browser session, or a token of the admin
// scope. A request made with a session that changes something must pass the
// CSRF check; a request made with a token cannot be forged by another site,
// because a browser does not attach tokens by itself.
func (a *API) authenticate(w http.ResponseWriter, r *http.Request, self bool) (*access.Actor, bool) {
	by, sess, err := a.Identify.Identify(r)
	switch {
	case errors.Is(err, auth.ErrNoCredentials):
		w.Header().Set("WWW-Authenticate", `Bearer realm="pubpkg"`)
		writeError(w, http.StatusUnauthorized, "missing_authentication",
			"Authentication is required: a token of the admin scope in an Authorization header, or a signed-in browser session.")
		return nil, false
	case errors.Is(err, auth.ErrInvalidToken):
		w.Header().Set("WWW-Authenticate", `Bearer realm="pubpkg"`)
		writeError(w, http.StatusUnauthorized, "invalid_token", "This token is not valid; it may have expired or been revoked.")
		return nil, false
	case err != nil:
		a.fail(w, r, err)
		return nil, false
	}
	if sess != nil && unsafeMethod(r.Method) {
		if err := auth.CheckCSRF(r, *sess, a.Base.Base(r)); err != nil {
			writeError(w, http.StatusForbidden, "csrf",
				"This request must carry the session's CSRF token in an "+auth.CSRFHeader+" header.")
			return nil, false
		}
	}
	if !self && !by.CanManage() {
		writeError(w, http.StatusForbidden, "insufficient_permissions",
			"This token cannot be used to manage the server. Use a token of the admin scope that is not limited to some packages.")
		return nil, false
	}
	return by, true
}

// decode reads a JSON request body into v, refusing unknown fields so that
// a misspelled one is not silently ignored.
func (a *API) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		// Nothing may follow the one JSON value.
		if _, err2 := dec.Token(); err2 != io.EOF {
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.fail(w, r, err)
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "The request body is not the JSON this operation expects: "+err.Error()+".")
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "not_found", "No such resource.")
		return 0, false
	}
	return id, true
}

// ---- JSON shapes ----

func timeJSON(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

type userJSON struct {
	Email       string  `json:"email"`
	Name        string  `json:"name"`
	Role        string  `json:"role"`
	Source      string  `json:"source"`
	Disabled    bool    `json:"disabled"`
	HasPassword bool    `json:"has_password"`
	CreatedAt   *string `json:"created_at"`
	LastLoginAt *string `json:"last_login_at"`
}

func toUserJSON(u meta.User) userJSON {
	return userJSON{
		Email: u.Email, Name: u.Name, Role: u.Role, Source: u.Source, Disabled: u.Disabled,
		HasPassword: u.PasswordHash != "", CreatedAt: timeJSON(u.CreatedAt), LastLoginAt: timeJSON(u.LastLoginAt),
	}
}

type tokenJSON struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	User       string  `json:"user"`
	Scope      string  `json:"scope"`
	Packages   string  `json:"packages"`
	CreatedAt  *string `json:"created_at"`
	ExpiresAt  *string `json:"expires_at"`
	LastUsedAt *string `json:"last_used_at"`
	RevokedAt  *string `json:"revoked_at"`
	// Token is the secret. It is present only in the answer to creating
	// the token.
	Token string `json:"token,omitempty"`
}

func toTokenJSON(t meta.Token) tokenJSON {
	return tokenJSON{
		ID: t.ID, Name: t.Name, User: t.Owner, Scope: t.Scope, Packages: t.Packages,
		CreatedAt: timeJSON(t.CreatedAt), ExpiresAt: timeJSON(t.ExpiresAt),
		LastUsedAt: timeJSON(t.LastUsedAt), RevokedAt: timeJSON(t.RevokedAt),
	}
}

type grantJSON struct {
	ID        int64   `json:"id"`
	Pattern   string  `json:"pattern"`
	User      string  `json:"user,omitempty"`
	Group     string  `json:"group,omitempty"`
	Level     string  `json:"level"`
	CreatedAt *string `json:"created_at"`
	CreatedBy string  `json:"created_by"`
}

func toGrantJSON(g meta.Grant) grantJSON {
	return grantJSON{ID: g.ID, Pattern: g.Pattern, User: g.User, Group: g.Group, Level: g.Level,
		CreatedAt: timeJSON(g.CreatedAt), CreatedBy: g.CreatedBy}
}

func toGrantsJSON(grants []meta.Grant) []grantJSON {
	out := make([]grantJSON, 0, len(grants))
	for _, g := range grants {
		out = append(out, toGrantJSON(g))
	}
	return out
}

// ---- handlers ----

func (a *API) spec(w http.ResponseWriter, _ *http.Request, _ *access.Actor) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Write(openAPI)
}

func (a *API) me(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	account, err := a.Manage.Me(r.Context(), by)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":   toUserJSON(account.User),
		"groups": account.Groups,
		"grants": toGrantsJSON(account.Grants),
	})
}

func (a *API) changePassword(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	if err := a.Manage.ChangeOwnPassword(r.Context(), by, in.Current, in.New); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listTokens(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	tokens, err := a.Manage.ListTokens(r.Context(), by, r.URL.Query().Get("all") == "true")
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := make([]tokenJSON, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, toTokenJSON(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func (a *API) createToken(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Name      string `json:"name"`
		Scope     string `json:"scope"`
		Packages  string `json:"packages"`
		ExpiresIn string `json:"expires_in"`
		User      string `json:"user"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	lifetime, err := manage.ParseLifetime(in.ExpiresIn)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	secret, t, err := a.Manage.CreateToken(r.Context(), by, manage.TokenInput{
		User: in.User, Name: in.Name, Scope: in.Scope, Packages: in.Packages, Lifetime: lifetime,
	})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := toTokenJSON(t)
	out.Token = secret
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) revokeToken(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Manage.RevokeToken(r.Context(), by, id); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listUsers(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	users, err := a.Manage.ListUsers(r.Context(), by)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := make([]userJSON, 0, len(users))
	for _, u := range users {
		out = append(out, toUserJSON(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func (a *API) createUser(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Role     string `json:"role"`
		Password string `json:"password"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	u, err := a.Manage.CreateUser(r.Context(), by, manage.UserInput{Email: in.Email, Name: in.Name, Role: in.Role, Password: in.Password})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toUserJSON(u))
}

func (a *API) getUser(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	u, err := a.Manage.GetUser(r.Context(), by, r.PathValue("email"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toUserJSON(u))
}

func (a *API) updateUser(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Name     *string `json:"name"`
		Role     *string `json:"role"`
		Disabled *bool   `json:"disabled"`
		Password *string `json:"password"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	u, err := a.Manage.UpdateUser(r.Context(), by, r.PathValue("email"),
		manage.UserPatch{Name: in.Name, Role: in.Role, Disabled: in.Disabled, Password: in.Password})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toUserJSON(u))
}

type groupJSON struct {
	Name      string   `json:"name"`
	CreatedAt *string  `json:"created_at"`
	Members   []string `json:"members"`
}

func (a *API) listGroups(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	groups, err := a.Manage.ListGroups(r.Context(), by)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := make([]groupJSON, 0, len(groups))
	for _, g := range groups {
		out = append(out, groupJSON{Name: g.Name, CreatedAt: timeJSON(g.CreatedAt), Members: g.Members})
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": out})
}

func (a *API) createGroup(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Name string `json:"name"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	g, err := a.Manage.CreateGroup(r.Context(), by, in.Name)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, groupJSON{Name: g.Name, CreatedAt: timeJSON(g.CreatedAt), Members: []string{}})
}

func (a *API) deleteGroup(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	if err := a.Manage.DeleteGroup(r.Context(), by, r.PathValue("name")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) addMember(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	a.setMember(w, r, by, true)
}

func (a *API) removeMember(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	a.setMember(w, r, by, false)
}

func (a *API) setMember(w http.ResponseWriter, r *http.Request, by *access.Actor, member bool) {
	if err := a.Manage.SetGroupMember(r.Context(), by, r.PathValue("name"), r.PathValue("email"), member); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listGrants(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	grants, err := a.Manage.ListGrants(r.Context(), by, strings.TrimSpace(r.URL.Query().Get("package")))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": toGrantsJSON(grants)})
}

func (a *API) putGrant(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		Pattern string `json:"pattern"`
		User    string `json:"user"`
		Group   string `json:"group"`
		Level   string `json:"level"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	g, err := a.Manage.PutGrant(r.Context(), by, manage.GrantInput{Pattern: in.Pattern, User: in.User, Group: in.Group, Level: in.Level})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toGrantJSON(g))
}

func (a *API) deleteGrant(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Manage.DeleteGrant(r.Context(), by, id); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type auditJSON struct {
	ID         int64           `json:"id"`
	Time       *string         `json:"time"`
	Actor      string          `json:"actor"`
	Action     string          `json:"action"`
	Target     string          `json:"target"`
	Details    json.RawMessage `json:"details"`
	RequestID  string          `json:"request_id"`
	RemoteAddr string          `json:"remote_addr"`
}

func (a *API) listAudit(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	q := r.URL.Query()
	f := meta.AuditFilter{Actor: q.Get("actor"), Action: q.Get("action"), Target: q.Get("target")}
	for name, dst := range map[string]*int64{"before": &f.Before} {
		if v := q.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "invalid_request", "The "+name+" parameter must be a number.")
				return
			}
			*dst = n
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid_request", "The limit parameter must be a number from 1 to 500.")
			return
		}
		f.Limit = n
	}
	events, err := a.Manage.ListAudit(r.Context(), by, f)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := make([]auditJSON, 0, len(events))
	for _, e := range events {
		out = append(out, auditJSON{ID: e.ID, Time: timeJSON(e.Time), Actor: e.Actor, Action: e.Action, Target: e.Target,
			Details: e.Details, RequestID: e.RequestID, RemoteAddr: e.RemoteAddr})
	}
	body := map[string]any{"events": out}
	limit := f.Limit
	if limit == 0 {
		limit = 100
	}
	// A full page may have more behind it.
	if len(events) == limit {
		body["next_before"] = events[len(events)-1].ID
	}
	writeJSON(w, http.StatusOK, body)
}

// ---- the upstream cache ----

type upstreamPackageJSON struct {
	Name      string    `json:"name"`
	CheckedAt time.Time `json:"checked_at"`
	Archives  int       `json:"archives"`
	Bytes     int64     `json:"bytes"`
}

func (a *API) listUpstream(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	q := r.URL.Query()
	limit, offset := 100, 0
	for name, dst := range map[string]*int{"limit": &limit, "offset": &offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || (name == "limit" && (n < 1 || n > 500)) {
				writeError(w, http.StatusBadRequest, "invalid_request", "The "+name+" parameter is not a number in the allowed range.")
				return
			}
			*dst = n
		}
	}
	cache, err := a.Manage.ListUpstream(r.Context(), by, q.Get("q"), limit, offset)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	packages := make([]upstreamPackageJSON, len(cache.Packages))
	for i, p := range cache.Packages {
		packages[i] = upstreamPackageJSON{Name: p.Name, CheckedAt: p.CheckedAt, Archives: p.Archives, Bytes: p.Bytes}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"packages": packages,
		"total":    cache.Total,
		"cache": map[string]any{
			"packages": cache.Totals.Packages, "archives": cache.Totals.Archives, "bytes": cache.Totals.Bytes,
		},
	})
}

func (a *API) evictUpstream(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	if err := a.Manage.EvictUpstream(r.Context(), by, r.PathValue("name")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) refreshUpstream(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	versions, err := a.Manage.RefreshUpstream(r.Context(), by, r.PathValue("name"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": r.PathValue("name"), "versions": versions})
}

func (a *API) setRetracted(w http.ResponseWriter, r *http.Request, by *access.Actor, retracted bool) {
	if err := a.Manage.SetRetracted(r.Context(), by, r.PathValue("name"), r.PathValue("version"), retracted); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) retract(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	a.setRetracted(w, r, by, true)
}

func (a *API) restoreVersion(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	a.setRetracted(w, r, by, false)
}

func (a *API) discontinue(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	var in struct {
		ReplacedBy string `json:"replaced_by"`
	}
	// The body is optional: a package can be discontinued without naming
	// a replacement.
	if r.ContentLength != 0 && !a.decode(w, r, &in) {
		return
	}
	if err := a.Manage.SetDiscontinued(r.Context(), by, r.PathValue("name"), true, in.ReplacedBy); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) restorePackage(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	if err := a.Manage.SetDiscontinued(r.Context(), by, r.PathValue("name"), false, ""); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) deleteVersion(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	gone, err := a.Manage.DeleteVersion(r.Context(), by, r.PathValue("name"), r.PathValue("version"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"package_deleted": gone})
}

func (a *API) deletePackage(w http.ResponseWriter, r *http.Request, by *access.Actor) {
	n, err := a.Manage.DeletePackage(r.Context(), by, r.PathValue("name"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions_deleted": n})
}

// startDevice begins a sign-in from the command line: the answer has a
// secret for the command to keep and a code for a person to approve in a
// browser.
func (a *API) startDevice(w http.ResponseWriter, r *http.Request, _ *access.Actor) {
	d, err := a.Manage.StartDevice(r.Context(), server.RemoteAddr(r.Context()))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	page := a.Base.Base(r) + "/device"
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code": d.DeviceCode, "user_code": d.UserCode,
		"verification_uri": page, "verification_uri_complete": page + "?code=" + d.UserCode,
		"expires_in": int(manage.DeviceLifetime.Seconds()), "interval": int(manage.DeviceInterval.Seconds()),
	})
}

// deviceToken gives the waiting command its token once the request is
// approved.
func (a *API) deviceToken(w http.ResponseWriter, r *http.Request, _ *access.Actor) {
	var in struct {
		DeviceCode string `json:"device_code"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	token, err := a.Manage.PollDevice(r.Context(), in.DeviceCode)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}
