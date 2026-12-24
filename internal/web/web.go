// Package web serves the pages people use in a browser: the list of
// packages and the search, the page of each package, signing in, the
// account page with its tokens, and the administration pages.
//
// The pages are laid out like pub.dev's. They work without JavaScript, and
// load no script, style or font from another site; images in the text that
// packages bring are the exception.
package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Cookies used before there is a session.
const (
	loginCookie = "pubpkg_login" // ties the sign-in form to the browser that asked for it
	oidcCookie  = "pubpkg_oidc"  // carries an OIDC sign-in from the redirect to the callback
)

// maxForm bounds a posted form.
const maxForm = 16 << 10

// Web holds what the pages need.
type Web struct {
	// Docs, if set, says which versions have uploaded documentation.
	Docs interface {
		Has(ctx context.Context, pkg, version string) bool
	}
	Manage   *manage.Service
	Meta     meta.Store
	Sessions *auth.Sessions
	Base     *baseurl.Resolver
	Audit    *audit.Recorder
	Logger   *slog.Logger

	// Registry, Catalog and Access are what the package pages read from.
	Registry *registry.Service
	Catalog  *catalog.Catalog
	Access   *access.Engine
	// Site is how the pages present this server.
	Site Site
	// UpstreamURL is the repository that packages not hosted here come
	// from, without a trailing slash; empty if there is none to point to.
	UpstreamURL string

	// LocalLogin turns signing in with a password on.
	LocalLogin bool
	// OIDC, if set, offers signing in through an identity provider.
	OIDC *OIDC
	// AdminEmails are made administrators when they sign in.
	AdminEmails []string

	// Accounts and Clients slow down password guessing, per account and
	// per client address.
	Accounts *auth.Limiter
	Clients  *auth.Limiter

	// Now is the clock; nil means time.Now.
	Now func() time.Time

	assets *assets
}

func (w *Web) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Register adds the pages' routes to mux. It panics if Load has not been
// called and fails.
func (w *Web) Register(mux *http.ServeMux) {
	if w.assets == nil {
		if err := w.Load(); err != nil {
			panic(err)
		}
	}
	if w.Accounts == nil {
		w.Accounts = &auth.Limiter{Max: 10, Window: 15 * time.Minute, Now: w.Now, Store: w.Meta}
	}
	if w.Clients == nil {
		w.Clients = &auth.Limiter{Max: 100, Window: 15 * time.Minute, Now: w.Now, Store: w.Meta}
	}

	mux.HandleFunc("GET /static/", w.staticFile)

	page := func(h http.HandlerFunc) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			secure(rw)
			r.Body = http.MaxBytesReader(rw, r.Body, maxForm)
			h(rw, r)
		}
	}
	mux.HandleFunc("GET /{$}", page(w.home))
	mux.HandleFunc("GET /help", page(w.help))
	mux.HandleFunc("GET /login", page(w.loginPage))
	mux.HandleFunc("POST /login", page(w.login))
	mux.HandleFunc("POST /logout", page(w.logout))
	mux.HandleFunc("GET /account", page(w.accountPage))
	mux.HandleFunc("POST /account/tokens", page(w.createToken))
	mux.HandleFunc("POST /account/tokens/{id}/revoke", page(w.revokeToken))
	mux.HandleFunc("POST /account/password", page(w.changePassword))
	mux.HandleFunc("GET /device", page(w.devicePage))
	mux.HandleFunc("POST /device", page(w.decideDevice))
	mux.HandleFunc("GET /auth/oidc/login", page(w.oidcLogin))
	mux.HandleFunc("GET /auth/oidc/callback", page(w.oidcCallback))

	// /packages/<name> and /packages/<name>/versions/<version> lie among
	// the addresses of the pub API, which hands them over: see Pages.
	mux.HandleFunc("GET /packages", page(w.packageList))
	mux.HandleFunc("GET /packages/{name}/{tab}", page(w.packageTab))
	mux.HandleFunc("GET /packages/{name}/versions/{version}/{tab}", page(w.packageTab))
	mux.HandleFunc("POST /packages/{name}/admin/grants", page(w.packageGrant))
	mux.HandleFunc("POST /packages/{name}/admin/grants/{id}/delete", page(w.packageUngrant))
	mux.HandleFunc("POST /packages/{name}/admin/retract", page(w.packageRetract))
	mux.HandleFunc("POST /packages/{name}/admin/discontinue", page(w.packageDiscontinue))
	mux.HandleFunc("POST /packages/{name}/admin/delete-version", page(w.packageDeleteVersion))
	mux.HandleFunc("POST /packages/{name}/admin/delete", page(w.packageDelete))
	mux.HandleFunc("GET /badge/{kind}/{name}", w.badge)

	mux.HandleFunc("GET /admin", page(w.adminHome))
	mux.HandleFunc("GET /admin/{section}", page(w.adminPage))
	mux.HandleFunc("POST /admin/users", page(w.adminCreateUser))
	mux.HandleFunc("POST /admin/users/update", page(w.adminUpdateUser))
	mux.HandleFunc("POST /admin/groups", page(w.adminCreateGroup))
	mux.HandleFunc("POST /admin/groups/delete", page(w.adminDeleteGroup))
	mux.HandleFunc("POST /admin/groups/members", page(w.adminAddMember))
	mux.HandleFunc("POST /admin/groups/members/remove", page(w.adminRemoveMember))
	mux.HandleFunc("POST /admin/access", page(w.adminCreateGrant))
	mux.HandleFunc("POST /admin/access/{id}/delete", page(w.adminDeleteGrant))
	mux.HandleFunc("POST /admin/upstream/evict", page(w.adminEvictUpstream))
	mux.HandleFunc("POST /admin/upstream/refresh", page(w.adminRefreshUpstream))
}

// Pages serves the package pages whose addresses the pub API also matches:
// /packages/<name>, where the API serves <name>.json, and
// /packages/<name>/versions/<version>, where it serves <version>.tar.gz.
// Give it to pub.API.Pages.
func (w *Web) Pages() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		secure(rw)
		name, version := r.PathValue("file"), ""
		if pkg := r.PathValue("package"); pkg != "" {
			name, version = pkg, r.PathValue("file")
		}
		w.packagePage(rw, r, name, version, "readme", http.StatusOK, view{})
	})
}

// secure sets the headers every page gets. The pages show tokens and
// account details, so nothing may cache them, frame them, or run script in
// them.
func secure(rw http.ResponseWriter) {
	h := rw.Header()
	h.Set("Cache-Control", "no-store")
	// Script and style only from this server, and never inline. Images
	// may come from anywhere, because READMEs show them.
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' https: http:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// Other sites are told nothing of where a visitor comes from. Not
	// "no-referrer": with it a browser sends its own site's forms with
	// "Origin: null", which the check on those forms rightly refuses.
	h.Set("Referrer-Policy", "same-origin")
}

// ---- rendering ----

type option struct {
	Value, Label string
	Selected     bool
}

type newToken struct{ Name, Secret string }

type view struct {
	Title  string
	Base   string
	Site   siteView
	User   *meta.User
	CSRF   string
	Error  string
	Notice string
	// Q is what the search box holds. Landing is the start page, which has
	// its own, larger search box. Filters says that the page has search
	// filters to show or hide on a small screen.
	Q       string
	Landing bool
	Filters bool
	// HeaderSearch puts a small search box in the header in place of the
	// band, as on the page of a package.
	HeaderSearch bool
	// D is what the page itself shows; each page has its own type.
	D any

	// Next is where to go after signing in.
	Next string

	// The sign-in page.
	LocalLogin bool
	OIDCName   string
	LoginToken string
	Email      string

	// The account page.
	Account           manage.Account
	Tokens            []meta.Token
	NewToken          *newToken
	Expiries          []option
	CanChangePassword bool
}

func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, name string, v view) {
	v.Base, v.Site = w.Base.Base(r), w.assets.view
	// Render first, so that a failure does not send half a page.
	var buf bytes.Buffer
	if err := w.assets.pages[name].ExecuteTemplate(&buf, "layout", v); err != nil {
		w.fail(rw, r, err)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	rw.Write(buf.Bytes())
}

func (w *Web) fail(rw http.ResponseWriter, r *http.Request, err error) {
	id := server.RequestID(r.Context())
	w.Logger.ErrorContext(r.Context(), "request failed", "error", err, "path", r.URL.Path, "request_id", id)
	http.Error(rw, "Something went wrong on the server. Request ID: "+id, http.StatusInternalServerError)
}

func (w *Web) redirect(rw http.ResponseWriter, r *http.Request, path string) {
	http.Redirect(rw, r, w.Base.Base(r)+path, http.StatusSeeOther)
}

// message is what to tell the person about err, and the status to send. An
// error that is not theirs to fix is not explained.
func message(err error) (string, int, bool) {
	var me *manage.Error
	if errors.As(err, &me) {
		return me.Message, me.Status, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return "The form is too large.", http.StatusRequestEntityTooLarge, true
	}
	return "", 0, false
}

// ---- cookies ----

func (w *Web) setCookie(rw http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	base := w.Base.Base(r)
	http.SetCookie(rw, &http.Cookie{
		Name: name, Value: value, Path: auth.CookiePath(base), MaxAge: maxAge,
		HttpOnly: true, Secure: auth.SecureCookies(base), SameSite: http.SameSiteLaxMode,
	})
}

// ---- signing in and out ----

// safeNext returns next if it is a path on this server, and "" otherwise,
// so that a link to the sign-in page cannot send someone to another site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return ""
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" || u.Scheme != "" {
		return ""
	}
	return next
}

// toLogin sends the browser to the sign-in page, to come back to the page
// it asked for.
func (w *Web) toLogin(rw http.ResponseWriter, r *http.Request) {
	target := "/login"
	if r.Method == http.MethodGet && r.URL.Path != "/account" {
		target += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}
	w.redirect(rw, r, target)
}

func (w *Web) loginView(rw http.ResponseWriter, r *http.Request) view {
	v := view{Title: "Sign in", LocalLogin: w.LocalLogin, Next: safeNext(r.FormValue("next"))}
	if w.OIDC != nil {
		v.OIDCName = w.OIDC.Name
	}
	if w.LocalLogin {
		// The form carries a value that only this browser has, so that
		// another site cannot sign someone in to an account of its choosing.
		if c, err := r.Cookie(loginCookie); err == nil && len(c.Value) == 32 {
			v.LoginToken = c.Value
		} else {
			v.LoginToken = auth.RandomToken(16)
			w.setCookie(rw, r, loginCookie, v.LoginToken, 3600)
		}
	}
	return v
}

func (w *Web) loginPage(rw http.ResponseWriter, r *http.Request) {
	if _, _, err := w.Sessions.Lookup(r); err == nil {
		w.redirect(rw, r, after(safeNext(r.URL.Query().Get("next"))))
		return
	}
	w.render(rw, r, http.StatusOK, "login", w.loginView(rw, r))
}

func (w *Web) loginError(rw http.ResponseWriter, r *http.Request, status int, email, text string) {
	v := w.loginView(rw, r)
	v.Error, v.Email = text, email
	w.render(rw, r, status, "login", v)
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	if !w.LocalLogin {
		w.loginError(rw, r, http.StatusForbidden, "", "Signing in with a password is turned off on this server.")
		return
	}
	if err := r.ParseForm(); err != nil {
		w.loginError(rw, r, http.StatusBadRequest, "", "The form could not be read.")
		return
	}
	email := meta.NormalizeEmail(r.PostForm.Get("email"))
	c, err := r.Cookie(loginCookie)
	if err != nil || len(c.Value) != 32 ||
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.PostForm.Get("login_token"))) != 1 {
		w.loginError(rw, r, http.StatusForbidden, email, "The sign-in form had expired. Try again.")
		return
	}

	account, client := "account:"+email, "client:"+server.RemoteAddr(r.Context())
	if !w.Accounts.Allowed(r.Context(), account) || !w.Clients.Allowed(r.Context(), client) {
		w.loginError(rw, r, http.StatusTooManyRequests, email, "Too many failed attempts to sign in. Wait a few minutes and try again.")
		return
	}

	u, err := w.Meta.GetUserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, meta.ErrNotFound) {
		w.fail(rw, r, err)
		return
	}
	// The password is checked even when there is no such user, so that the
	// time taken does not tell which addresses have accounts.
	ok := auth.VerifyPassword(u.PasswordHash, r.PostForm.Get("password"))
	if err != nil || !ok || u.Disabled {
		w.Accounts.Fail(r.Context(), account)
		w.Clients.Fail(r.Context(), client)
		w.Audit.Record(r.Context(), audit.ActorAnonymous, "login.fail", email, map[string]any{"method": "password"})
		w.loginError(rw, r, http.StatusUnauthorized, email, "The email address or the password is not correct.")
		return
	}
	w.Accounts.Reset(r.Context(), account)
	w.signIn(rw, r, u, "password", safeNext(r.PostForm.Get("next")))
}

// after is where a browser goes once signed in: back to the page that sent
// it to sign in, or to the account page.
func after(next string) string {
	if next == "" {
		return "/account"
	}
	return next
}

// signIn starts a session for a user who has proven who they are.
func (w *Web) signIn(rw http.ResponseWriter, r *http.Request, u meta.User, method, next string) {
	ctx := r.Context()
	if u.Role != meta.RoleAdmin && w.isAdminEmail(u.Email) {
		u.Role = meta.RoleAdmin
		if err := w.Meta.UpdateUser(ctx, u); err != nil {
			w.fail(rw, r, err)
			return
		}
		w.Audit.Record(ctx, u.Email, "user.update", u.Email, map[string]any{"role": u.Role, "reason": "auth.admin_emails"})
	}
	// A session that this browser already has is not reused.
	w.Sessions.End(r)
	cookie, sess, err := w.Sessions.Start(ctx, u.ID)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if err := w.Meta.TouchUserLogin(ctx, u.ID, w.now()); err != nil {
		w.Logger.WarnContext(ctx, "could not record the sign-in time", "error", err)
	}
	w.Sessions.SetCookie(rw, w.Base.Base(r), cookie, sess.ExpiresAt)
	w.setCookie(rw, r, loginCookie, "", -1)
	w.Audit.Record(ctx, u.Email, "login", u.Email, map[string]any{"method": method})
	w.redirect(rw, r, after(next))
}

func (w *Web) isAdminEmail(email string) bool {
	for _, a := range w.AdminEmails {
		if meta.NormalizeEmail(a) == email {
			return true
		}
	}
	return false
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request) {
	by, sess, err := w.Sessions.Lookup(r)
	if errors.Is(err, auth.ErrNoSession) {
		w.redirect(rw, r, "/login")
		return
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if auth.CheckCSRF(r, sess, w.Base.Base(r)) != nil {
		http.Error(rw, "This form had expired. Go back, reload the page and try again.", http.StatusForbidden)
		return
	}
	if err := w.Sessions.End(r); err != nil {
		w.fail(rw, r, err)
		return
	}
	w.Sessions.ClearCookie(rw, w.Base.Base(r))
	w.Audit.Record(r.Context(), by.User.Email, "logout", by.User.Email, nil)
	w.redirect(rw, r, "/login")
}

// ---- the account page ----

// session returns who is signed in, sending the browser to the sign-in page
// if nobody is. For a request that changes something it also checks that
// the form came from this site.
func (w *Web) session(rw http.ResponseWriter, r *http.Request) (*access.Actor, meta.Session, bool) {
	by, sess, err := w.Sessions.Lookup(r)
	if errors.Is(err, auth.ErrNoSession) {
		w.toLogin(rw, r)
		return nil, sess, false
	}
	if err != nil {
		w.fail(rw, r, err)
		return nil, sess, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if auth.CheckCSRF(r, sess, w.Base.Base(r)) != nil {
			http.Error(rw, "This form had expired. Go back, reload the page and try again.", http.StatusForbidden)
			return nil, sess, false
		}
	}
	return by, sess, true
}

// expiries lists the lifetimes offered for a new token: the usual ones the
// server allows, and "never" or, if the server sets a maximum, that.
func (w *Web) expiries() []option {
	const day = 24 * time.Hour
	max := w.Manage.MaxTokenLifetime
	var out []option
	offered := false
	for _, e := range []struct {
		days  int
		label string
	}{{30, "in 30 days"}, {90, "in 90 days"}, {365, "in 1 year"}} {
		d := time.Duration(e.days) * day
		if max > 0 && d > max {
			continue
		}
		offered = offered || d == max
		out = append(out, option{Value: strconv.Itoa(e.days) + "d", Label: e.label, Selected: e.days == 90})
	}
	switch {
	case max == 0:
		out = append(out, option{Value: "", Label: "never"})
	case !offered:
		out = append(out, option{Value: max.String(), Label: "as late as this server allows"})
	}
	if !slices.ContainsFunc(out, func(o option) bool { return o.Selected }) {
		out[len(out)-1].Selected = true
	}
	return out
}

// account renders the account page with what v already holds.
func (w *Web) account(rw http.ResponseWriter, r *http.Request, by *access.Actor, sess meta.Session, status int, v view) {
	account, err := w.Manage.Me(r.Context(), by)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	tokens, err := w.Manage.ListTokens(r.Context(), by, false)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	v.Title, v.User, v.CSRF = "Your account", &account.User, sess.CSRF
	v.Account, v.Expiries = account, w.expiries()
	for _, t := range tokens {
		// Revoked and expired tokens are of no use to anyone here.
		if t.RevokedAt.IsZero() && (t.ExpiresAt.IsZero() || t.ExpiresAt.After(w.now())) {
			v.Tokens = append(v.Tokens, t)
		}
	}
	v.CanChangePassword = w.LocalLogin && account.User.PasswordHash != ""
	w.render(rw, r, status, "account", v)
}

func (w *Web) accountPage(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	v := view{}
	switch r.URL.Query().Get("done") {
	case "revoked":
		v.Notice = "The token is revoked. It stopped working immediately."
	case "password":
		v.Notice = "Your password is changed. Other browsers that were signed in to your account are signed out."
	}
	w.account(rw, r, by, sess, http.StatusOK, v)
}

// problem shows the account page with an error, or fails the request if
// the error is not the person's to fix.
func (w *Web) problem(rw http.ResponseWriter, r *http.Request, by *access.Actor, sess meta.Session, err error) {
	text, status, ok := message(err)
	if !ok {
		w.fail(rw, r, err)
		return
	}
	w.account(rw, r, by, sess, status, view{Error: text})
}

func (w *Web) createToken(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	lifetime, err := manage.ParseLifetime(r.PostFormValue("expires_in"))
	if err != nil {
		w.problem(rw, r, by, sess, err)
		return
	}
	secret, t, err := w.Manage.CreateToken(r.Context(), by, manage.TokenInput{
		Name: r.PostFormValue("name"), Scope: r.PostFormValue("scope"),
		Packages: r.PostFormValue("packages"), Lifetime: lifetime,
	})
	if err != nil {
		w.problem(rw, r, by, sess, err)
		return
	}
	// The secret is shown in this answer and nowhere else, so there is no
	// redirect. Reloading the page asks to send the form again, which the
	// browser warns about.
	w.account(rw, r, by, sess, http.StatusOK, view{NewToken: &newToken{Name: t.Name, Secret: secret}})
}

func (w *Web) revokeToken(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	if err := w.Manage.RevokeToken(r.Context(), by, id); err != nil {
		w.problem(rw, r, by, sess, err)
		return
	}
	w.redirect(rw, r, "/account?done=revoked")
}

func (w *Web) changePassword(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	if !w.LocalLogin {
		w.account(rw, r, by, sess, http.StatusForbidden, view{Error: "Signing in with a password is turned off on this server."})
		return
	}
	if err := w.Manage.ChangeOwnPassword(r.Context(), by, r.PostFormValue("current_password"), r.PostFormValue("new_password")); err != nil {
		w.problem(rw, r, by, sess, err)
		return
	}
	// Changing the password ended every session of the user; this browser
	// gets a new one.
	cookie, fresh, err := w.Sessions.Start(r.Context(), by.User.ID)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	w.Sessions.SetCookie(rw, w.Base.Base(r), cookie, fresh.ExpiresAt)
	w.redirect(rw, r, "/account?done=password")
}
