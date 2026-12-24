package manage_test

import (
	"bytes"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/metatest"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type env struct {
	t     *testing.T
	svc   *manage.Service
	store *sqlstore.Store
	logs  *bytes.Buffer

	root, ada, bob *access.Actor // an administrator and two members, signed in
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	e := &env{t: t, store: store, logs: &bytes.Buffer{}}
	clock := func() time.Time { return now }
	e.svc = &manage.Service{
		Meta:   store,
		Access: &access.Engine{Store: store, Policy: access.Policy{ReadMode: access.ReadPrivate}},
		Audit:  &audit.Recorder{Store: store, Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Now: clock},
		Now:    clock,
	}
	e.root = e.user("root@example.com", meta.RoleAdmin)
	e.ada = e.user("ada@example.com", meta.RoleMember)
	e.bob = e.user("bob@example.com", meta.RoleMember)
	return e
}

func (e *env) user(email, role string) *access.Actor {
	e.t.Helper()
	u, err := e.svc.CreateUser(e.t.Context(), nil, manage.UserInput{Email: email, Role: role})
	if err != nil {
		e.t.Fatal(err)
	}
	return &access.Actor{User: u, Session: true}
}

func (e *env) pkg(name string, owner *access.Actor) {
	e.t.Helper()
	id := "u-" + name
	err := e.store.CreateUpload(e.t.Context(), meta.Upload{ID: id, ArchiveKey: "archives/" + id, Owner: "x", TokenID: 1, Size: 1, SHA256: "aa", CreatedAt: now})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.PublishUpload(e.t.Context(), id, metatest.NewVersion(name, "1.0.0", now), meta.PublishOptions{OwnerUserID: owner.User.ID}); err != nil {
		e.t.Fatal(err)
	}
}

// audited returns the actions recorded so far, oldest first.
func (e *env) audited() []string {
	e.t.Helper()
	events, err := e.store.ListAudit(e.t.Context(), meta.AuditFilter{Limit: 500})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for i := len(events) - 1; i >= 0; i-- {
		out = append(out, events[i].Actor+" "+events[i].Action+" "+events[i].Target)
	}
	return out
}

func wantError(t *testing.T, what string, err error, status int, text string) {
	t.Helper()
	var me *manage.Error
	if !errors.As(err, &me) || me.Status != status || !strings.Contains(me.Message, text) {
		t.Errorf("%s: error = %v, want status %d mentioning %q", what, err, status, text)
	}
}

func TestCreateToken(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()

	secret, tok, err := e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: " laptop ", Scope: "publish", Packages: "acme_*", Lifetime: 48 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Name != "laptop" || tok.UserID != e.ada.User.ID || tok.Owner != "ada@example.com" || tok.Scope != "publish" ||
		tok.Packages != "acme_*" || !tok.ExpiresAt.Equal(now.Add(48*time.Hour)) {
		t.Errorf("token = %+v", tok)
	}
	// Only the hash is stored, and the secret is the key to it.
	if tok.Hash != auth.HashToken(secret) || strings.Contains(e.logs.String(), secret) {
		t.Error("the secret was stored or logged")
	}
	byHash, err := e.store.GetTokenByHash(ctx, auth.HashToken(secret))
	if err != nil || byHash.ID != tok.ID {
		t.Errorf("the secret does not find the token: %v", err)
	}

	// The default scope is the least one.
	_, tok, err = e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: "x"})
	if err != nil || tok.Scope != meta.ScopeRead || !tok.ExpiresAt.IsZero() {
		t.Errorf("default token = %+v, %v", tok, err)
	}

	// For someone else: only an administrator, or the command line.
	_, _, err = e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: "x", User: "bob@example.com"})
	wantError(t, "member creating a token for another user", err, 403, "")
	if _, tok, err = e.svc.CreateToken(ctx, e.root, manage.TokenInput{Name: "ci", User: "Bob@Example.com"}); err != nil || tok.UserID != e.bob.User.ID {
		t.Errorf("administrator creating a token for bob: %+v, %v", tok, err)
	}
	if _, tok, err = e.svc.CreateToken(ctx, nil, manage.TokenInput{Name: "ci", User: "bob@example.com"}); err != nil || tok.UserID != e.bob.User.ID {
		t.Errorf("command line creating a token for bob: %+v, %v", tok, err)
	}
	// Naming yourself is the same as naming nobody.
	if _, tok, err = e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: "x", User: "ADA@example.com"}); err != nil || tok.UserID != e.ada.User.ID {
		t.Errorf("naming yourself: %+v, %v", tok, err)
	}

	bad := map[string]struct {
		in   manage.TokenInput
		by   *access.Actor
		text string
	}{
		"no name":                       {manage.TokenInput{Name: "  "}, e.ada, "token name is empty"},
		"long name":                     {manage.TokenInput{Name: strings.Repeat("n", 101)}, e.ada, "longer than 100"},
		"control character":             {manage.TokenInput{Name: "a\x00b"}, e.ada, "cannot be printed"},
		"bad scope":                     {manage.TokenInput{Name: "x", Scope: "root"}, e.ada, "scope must be"},
		"bad pattern":                   {manage.TokenInput{Name: "x", Packages: "Acme-*"}, e.ada, "package limit"},
		"limited admin token":           {manage.TokenInput{Name: "x", Scope: "admin", Packages: "acme_*"}, e.ada, "cannot be limited"},
		"negative lifetime":             {manage.TokenInput{Name: "x", Lifetime: -time.Hour}, e.ada, "negative"},
		"unknown user":                  {manage.TokenInput{Name: "x", User: "nobody@example.com"}, e.root, "no user"},
		"no user from the command line": {manage.TokenInput{Name: "x"}, nil, "needs a user"},
	}
	before, _ := e.store.ListTokens(ctx)
	for name, c := range bad {
		_, _, err := e.svc.CreateToken(ctx, c.by, c.in)
		var me *manage.Error
		if !errors.As(err, &me) || !strings.Contains(me.Message, c.text) {
			t.Errorf("%s: error = %v, want one mentioning %q", name, err, c.text)
		}
	}
	if after, _ := e.store.ListTokens(ctx); len(after) != len(before) {
		t.Errorf("refused requests created %d tokens", len(after)-len(before))
	}

	// A disabled user gets no new tokens.
	disabled := true
	if _, err := e.svc.UpdateUser(ctx, e.root, "bob@example.com", manage.UserPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.svc.CreateToken(ctx, e.root, manage.TokenInput{Name: "x", User: "bob@example.com"})
	wantError(t, "token for a disabled user", err, 400, "disabled")
}

func TestMaxTokenLifetime(t *testing.T) {
	e := newEnv(t)
	e.svc.MaxTokenLifetime = 90 * 24 * time.Hour
	_, _, err := e.svc.CreateToken(t.Context(), e.ada, manage.TokenInput{Name: "x"})
	wantError(t, "token that never expires", err, 400, "within 90 days")
	_, _, err = e.svc.CreateToken(t.Context(), e.ada, manage.TokenInput{Name: "x", Lifetime: 91 * 24 * time.Hour})
	wantError(t, "token that lives too long", err, 400, "within 90 days")
	// Administrators and the command line are bound by it too.
	_, _, err = e.svc.CreateToken(t.Context(), nil, manage.TokenInput{Name: "x", User: "ada@example.com"})
	wantError(t, "command-line token that never expires", err, 400, "within 90 days")
	if _, _, err := e.svc.CreateToken(t.Context(), e.ada, manage.TokenInput{Name: "x", Lifetime: 90 * 24 * time.Hour}); err != nil {
		t.Errorf("token at the limit: %v", err)
	}
}

func TestListAndRevokeTokens(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	_, adaTok, _ := e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: "a"})
	_, bobTok, _ := e.svc.CreateToken(ctx, e.bob, manage.TokenInput{Name: "b"})

	mine, err := e.svc.ListTokens(ctx, e.ada, false)
	if err != nil || len(mine) != 1 || mine[0].ID != adaTok.ID {
		t.Errorf("ada's tokens = %+v, %v", mine, err)
	}
	if _, err := e.svc.ListTokens(ctx, e.ada, true); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member listing all tokens: %v", err)
	}
	if all, err := e.svc.ListTokens(ctx, e.root, true); err != nil || len(all) != 2 {
		t.Errorf("administrator listing all tokens = %d, %v", len(all), err)
	}

	// Someone else's token looks like one that does not exist.
	wantError(t, "member revoking another's token", e.svc.RevokeToken(ctx, e.ada, bobTok.ID), 404, "no token")
	wantError(t, "revoking an unknown token", e.svc.RevokeToken(ctx, e.root, 9999), 404, "no token")
	if got, _ := e.store.GetToken(ctx, bobTok.ID); !got.RevokedAt.IsZero() {
		t.Fatal("the refused revocation took effect")
	}

	if err := e.svc.RevokeToken(ctx, e.ada, adaTok.ID); err != nil {
		t.Errorf("revoking own token: %v", err)
	}
	if err := e.svc.RevokeToken(ctx, e.root, bobTok.ID); err != nil {
		t.Errorf("administrator revoking a token: %v", err)
	}
	for _, id := range []int64{adaTok.ID, bobTok.ID} {
		if got, _ := e.store.GetToken(ctx, id); !got.RevokedAt.Equal(now) {
			t.Errorf("token %d was not revoked", id)
		}
	}
}

func TestUsers(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()

	u, err := e.svc.CreateUser(ctx, e.root, manage.UserInput{Email: "  New.Person@Example.COM ", Name: "New Person", Password: "long enough password"})
	if err != nil {
		t.Fatal(err)
	}
	if u.Email != "new.person@example.com" || u.Role != meta.RoleMember || u.Source != meta.SourceLocal || !auth.VerifyPassword(u.PasswordHash, "long enough password") {
		t.Errorf("user = %+v", u)
	}
	if strings.Contains(e.logs.String(), "long enough password") {
		t.Error("the password was logged")
	}

	_, err = e.svc.CreateUser(ctx, e.root, manage.UserInput{Email: "NEW.person@example.com"})
	wantError(t, "duplicate user", err, 409, "already exists")
	_, err = e.svc.CreateUser(ctx, e.ada, manage.UserInput{Email: "x@example.com"})
	wantError(t, "member creating a user", err, 403, "")

	for name, in := range map[string]manage.UserInput{
		"no email":         {Email: " "},
		"space in email":   {Email: "a b@example.com"},
		"slash in email":   {Email: "a/b@example.com"},
		"markup in email":  {Email: "<script>@example.com"},
		"newline in email": {Email: "a@example.com\nadmin"},
		"long email":       {Email: strings.Repeat("a", 250) + "@x.io"},
		"bad role":         {Email: "x@example.com", Role: "owner"},
		"short password":   {Email: "x@example.com", Password: "short"},
	} {
		if _, err := e.svc.CreateUser(ctx, e.root, in); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			wantError(t, name, err, 400, "")
		}
	}
	// A service account need not have an email address.
	if _, err := e.svc.CreateUser(ctx, e.root, manage.UserInput{Email: "ci-bot"}); err != nil {
		t.Errorf("service account: %v", err)
	}

	if _, err := e.svc.ListUsers(ctx, e.ada); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member listing users: %v", err)
	}
	if list, err := e.svc.ListUsers(ctx, e.root); err != nil || len(list) != 5 {
		t.Errorf("ListUsers = %d, %v", len(list), err)
	}
	if _, err := e.svc.GetUser(ctx, e.ada, "bob@example.com"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member reading another user: %v", err)
	}
	if got, err := e.svc.GetUser(ctx, e.ada, "ADA@example.com"); err != nil || got.ID != e.ada.User.ID {
		t.Errorf("member reading themselves: %+v, %v", got, err)
	}
	_, err = e.svc.GetUser(ctx, e.root, "nobody@example.com")
	wantError(t, "unknown user", err, 404, "no user")
}

func TestUpdateUser(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	str := func(s string) *string { return &s }
	flag := func(b bool) *bool { return &b }

	if _, err := e.svc.UpdateUser(ctx, e.ada, "bob@example.com", manage.UserPatch{Role: str("admin")}); !errors.Is(err, manage.ErrForbidden) {
		t.Fatalf("member promoting a user: %v", err)
	}
	if _, err := e.svc.UpdateUser(ctx, e.ada, "ada@example.com", manage.UserPatch{Role: str("admin")}); !errors.Is(err, manage.ErrForbidden) {
		t.Fatalf("member promoting themselves: %v", err)
	}

	// Bob is signed in, then an administrator sets his password.
	if err := e.store.CreateSession(ctx, meta.Session{ID: "s1", UserID: e.bob.User.ID, CSRF: "c", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	u, err := e.svc.UpdateUser(ctx, e.root, "bob@example.com", manage.UserPatch{Name: str("Bob"), Role: str("admin"), Password: str("a new long password")})
	if err != nil {
		t.Fatal(err)
	}
	if u.Name != "Bob" || u.Role != meta.RoleAdmin || !auth.VerifyPassword(u.PasswordHash, "a new long password") {
		t.Errorf("updated user = %+v", u)
	}
	if _, err := e.store.GetSession(ctx, "s1"); !errors.Is(err, meta.ErrNotFound) {
		t.Error("a password change left the user's sessions alive")
	}

	// An unchanged patch writes nothing and records nothing.
	before := len(e.audited())
	if _, err := e.svc.UpdateUser(ctx, e.root, "bob@example.com", manage.UserPatch{Name: str("Bob"), Role: str("admin")}); err != nil {
		t.Fatal(err)
	}
	if len(e.audited()) != before {
		t.Error("an update that changed nothing was recorded")
	}

	// Disabling ends sessions; removing a password is possible.
	e.store.CreateSession(ctx, meta.Session{ID: "s2", UserID: e.bob.User.ID, CSRF: "c", CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	u, err = e.svc.UpdateUser(ctx, e.root, "bob@example.com", manage.UserPatch{Disabled: flag(true), Password: str("")})
	if err != nil || !u.Disabled || u.PasswordHash != "" {
		t.Errorf("disabled user = %+v, %v", u, err)
	}
	if _, err := e.store.GetSession(ctx, "s2"); !errors.Is(err, meta.ErrNotFound) {
		t.Error("disabling left the user's sessions alive")
	}

	// An administrator cannot lock themselves out.
	_, err = e.svc.UpdateUser(ctx, e.root, "root@example.com", manage.UserPatch{Role: str("member")})
	wantError(t, "demoting yourself", err, 400, "your own role")
	_, err = e.svc.UpdateUser(ctx, e.root, "root@example.com", manage.UserPatch{Disabled: flag(true)})
	wantError(t, "disabling yourself", err, 400, "your own account")
	if got, _ := e.store.GetUser(ctx, e.root.User.ID); got.Role != meta.RoleAdmin || got.Disabled {
		t.Errorf("the administrator changed: %+v", got)
	}
	// The command line can do both, as the way out of a lock-out.
	if _, err := e.svc.UpdateUser(ctx, nil, "root@example.com", manage.UserPatch{Role: str("member")}); err != nil {
		t.Errorf("command line demoting the administrator: %v", err)
	}

	_, err = e.svc.UpdateUser(ctx, nil, "ada@example.com", manage.UserPatch{Role: str("owner")})
	wantError(t, "bad role", err, 400, "role must be")
	_, err = e.svc.UpdateUser(ctx, nil, "ada@example.com", manage.UserPatch{Password: str("short")})
	wantError(t, "short password", err, 400, "at least")
	_, err = e.svc.UpdateUser(ctx, nil, "nobody@example.com", manage.UserPatch{Name: str("x")})
	wantError(t, "unknown user", err, 404, "no user")
}

func TestChangeOwnPassword(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	pw := "the first password"
	if _, err := e.svc.UpdateUser(ctx, nil, "ada@example.com", manage.UserPatch{Password: &pw}); err != nil {
		t.Fatal(err)
	}

	wantError(t, "wrong current password", e.svc.ChangeOwnPassword(ctx, e.ada, "not it", "the second password"), 400, "not correct")
	wantError(t, "weak new password", e.svc.ChangeOwnPassword(ctx, e.ada, pw, "short"), 400, "at least")
	if u, _ := e.store.GetUser(ctx, e.ada.User.ID); !auth.VerifyPassword(u.PasswordHash, pw) {
		t.Fatal("a refused change altered the password")
	}
	if err := e.svc.ChangeOwnPassword(ctx, e.ada, pw, "the second password"); err != nil {
		t.Fatal(err)
	}
	u, _ := e.store.GetUser(ctx, e.ada.User.ID)
	if !auth.VerifyPassword(u.PasswordHash, "the second password") || auth.VerifyPassword(u.PasswordHash, pw) {
		t.Error("the password was not replaced")
	}
	// An account without a password cannot gain one this way.
	wantError(t, "account without a password", e.svc.ChangeOwnPassword(ctx, e.bob, "", "the second password"), 400, "no password")
}

func TestGroups(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()

	if _, err := e.svc.CreateGroup(ctx, e.ada, "mobile"); !errors.Is(err, manage.ErrForbidden) {
		t.Fatalf("member creating a group: %v", err)
	}
	g, err := e.svc.CreateGroup(ctx, e.root, "  Mobile Team ")
	if err != nil || g.Name != "Mobile Team" {
		t.Fatalf("CreateGroup = %+v, %v", g, err)
	}
	_, err = e.svc.CreateGroup(ctx, e.root, "Mobile Team")
	wantError(t, "duplicate group", err, 409, "already exists")
	for _, name := range []string{"", "  ", "a/b", strings.Repeat("g", 129), "a\tb"} {
		if _, err := e.svc.CreateGroup(ctx, e.root, name); err == nil {
			t.Errorf("group name %q accepted", name)
		}
	}

	if err := e.svc.SetGroupMember(ctx, e.ada, "Mobile Team", "ada@example.com", true); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member adding themselves to a group: %v", err)
	}
	for _, email := range []string{"ada@example.com", "BOB@example.com"} {
		if err := e.svc.SetGroupMember(ctx, e.root, "Mobile Team", email, true); err != nil {
			t.Fatal(err)
		}
	}
	wantError(t, "unknown group", e.svc.SetGroupMember(ctx, e.root, "nope", "ada@example.com", true), 404, "no group")
	wantError(t, "unknown user", e.svc.SetGroupMember(ctx, e.root, "Mobile Team", "nobody@example.com", true), 404, "no user")

	if _, err := e.svc.ListGroups(ctx, e.ada); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member listing groups: %v", err)
	}
	list, err := e.svc.ListGroups(ctx, e.root)
	if err != nil || len(list) != 1 || strings.Join(list[0].Members, ",") != "ada@example.com,bob@example.com" {
		t.Errorf("ListGroups = %+v, %v", list, err)
	}

	if err := e.svc.SetGroupMember(ctx, e.root, "Mobile Team", "bob@example.com", false); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.svc.ListGroups(ctx, e.root); strings.Join(list[0].Members, ",") != "ada@example.com" {
		t.Errorf("after removal: %+v", list)
	}

	if err := e.svc.DeleteGroup(ctx, e.ada, "Mobile Team"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member deleting a group: %v", err)
	}
	if err := e.svc.DeleteGroup(ctx, e.root, "Mobile Team"); err != nil {
		t.Fatal(err)
	}
	wantError(t, "deleting twice", e.svc.DeleteGroup(ctx, e.root, "Mobile Team"), 404, "no group")
}

func TestGrants(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.pkg("acme_core", e.ada) // Ada administers it
	e.pkg("billing", e.root)
	if _, err := e.svc.CreateGroup(ctx, e.root, "mobile"); err != nil {
		t.Fatal(err)
	}

	// An administrator may grant anything, including patterns and names
	// that do not exist yet.
	g, err := e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "acme_*", Group: "mobile", Level: "publish"})
	if err != nil || g.Group != "mobile" || g.CreatedBy != "root@example.com" {
		t.Fatalf("PutGrant = %+v, %v", g, err)
	}

	// The administrator of one package may share that package...
	own, err := e.svc.PutGrant(ctx, e.ada, manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: "publish"})
	if err != nil {
		t.Fatalf("package administrator granting access: %v", err)
	}
	// ...but nothing else.
	for name, in := range map[string]manage.GrantInput{
		"a pattern":                   {Pattern: "acme_*", User: "bob@example.com", Level: "read"},
		"everything":                  {Pattern: "*", User: "ada@example.com", Level: "admin"},
		"another package":             {Pattern: "billing", User: "ada@example.com", Level: "admin"},
		"a package that is not there": {Pattern: "future_pkg", User: "ada@example.com", Level: "admin"},
	} {
		if _, err := e.svc.PutGrant(ctx, e.ada, in); !errors.Is(err, manage.ErrForbidden) {
			t.Errorf("package administrator granting %s: error = %v, want forbidden", name, err)
		}
	}
	// Bob can publish acme_core now but does not administer it.
	if _, err := e.svc.PutGrant(ctx, e.bob, manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: "admin"}); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("publisher raising their own level: %v", err)
	}

	for name, in := range map[string]manage.GrantInput{
		"bad pattern":  {Pattern: "Acme-Core", User: "bob@example.com", Level: "read"},
		"bad level":    {Pattern: "x", User: "bob@example.com", Level: "owner"},
		"no subject":   {Pattern: "x", Level: "read"},
		"two subjects": {Pattern: "x", User: "bob@example.com", Group: "mobile", Level: "read"},
	} {
		_, err := e.svc.PutGrant(ctx, e.root, in)
		wantError(t, name, err, 400, "")
	}
	_, err = e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "x", User: "nobody@example.com", Level: "read"})
	wantError(t, "unknown user", err, 404, "no user")
	_, err = e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "x", Group: "nope", Level: "read"})
	wantError(t, "unknown group", err, 404, "no group")

	// Listing: everything for an administrator; one package for its own.
	if _, err := e.svc.ListGrants(ctx, e.ada, ""); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member listing all grants: %v", err)
	}
	if all, err := e.svc.ListGrants(ctx, e.root, ""); err != nil || len(all) != 4 {
		t.Errorf("all grants = %d, %v; want 4", len(all), err)
	}
	forCore, err := e.svc.ListGrants(ctx, e.ada, "acme_core")
	if err != nil || len(forCore) != 3 { // the pattern, Ada's own, Bob's
		t.Errorf("grants for acme_core = %+v, %v", forCore, err)
	}
	if _, err := e.svc.ListGrants(ctx, e.ada, "billing"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("listing grants of a package one does not administer: %v", err)
	}
	if _, err := e.svc.ListGrants(ctx, e.bob, "acme_core"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("publisher listing grants: %v", err)
	}

	// Deleting.
	wantError(t, "package administrator deleting a pattern grant", e.svc.DeleteGrant(ctx, e.ada, g.ID), 404, "no grant")
	wantError(t, "publisher deleting a grant", e.svc.DeleteGrant(ctx, e.bob, own.ID), 404, "no grant")
	var adaOwn meta.Grant
	for _, gr := range forCore {
		if gr.UserID == e.ada.User.ID {
			adaOwn = gr
		}
	}
	wantError(t, "removing your own access", e.svc.DeleteGrant(ctx, e.ada, adaOwn.ID), 400, "your own access")
	if err := e.svc.DeleteGrant(ctx, e.ada, own.ID); err != nil {
		t.Errorf("package administrator removing a grant: %v", err)
	}
	if err := e.svc.DeleteGrant(ctx, e.root, g.ID); err != nil {
		t.Errorf("administrator removing a pattern grant: %v", err)
	}
	wantError(t, "deleting twice", e.svc.DeleteGrant(ctx, e.root, g.ID), 404, "no grant")
}

// A token's scope limits what it can manage, whoever its user is.
func TestGrantsThroughATokenAreCappedByItsScope(t *testing.T) {
	e := newEnv(t)
	e.pkg("acme_core", e.ada)
	publishToken := &access.Actor{User: e.ada.User, TokenID: 1, Scope: meta.ScopePublish}
	_, err := e.svc.PutGrant(t.Context(), publishToken, manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: "read"})
	if !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("a publish token managed access: %v", err)
	}
	adminToken := &access.Actor{User: e.ada.User, TokenID: 2, Scope: meta.ScopeAdmin}
	if _, err := e.svc.PutGrant(t.Context(), adminToken, manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: "read"}); err != nil {
		t.Errorf("an admin token of the package's administrator: %v", err)
	}
	// An administrator's publish token is not an administrator either.
	rootPublish := &access.Actor{User: e.root.User, TokenID: 3, Scope: meta.ScopePublish}
	if _, err := e.svc.ListUsers(t.Context(), rootPublish); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("an administrator's publish token listed users: %v", err)
	}
}

func TestUploaders(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.pkg("acme_core", e.ada)

	wantError(t, "unknown package", e.svc.AddUploader(ctx, e.root, "nope", "bob@example.com"), 404, "no package")
	if err := e.svc.AddUploader(ctx, e.bob, "acme_core", "bob@example.com"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("a stranger made themselves an uploader: %v", err)
	}
	if err := e.svc.AddUploader(ctx, e.ada, "acme_core", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	// An uploader is a co-owner, as on pub.dev.
	if level, _ := e.svc.Access.Level(ctx, e.bob, "acme_core"); level != access.Admin {
		t.Errorf("new uploader's level = %v", level)
	}

	wantError(t, "removing a non-uploader", e.svc.RemoveUploader(ctx, e.ada, "acme_core", "root@example.com"), 404, "not an uploader")
	wantError(t, "removing yourself", e.svc.RemoveUploader(ctx, e.ada, "acme_core", "ada@example.com"), 400, "your own access")
	if err := e.svc.RemoveUploader(ctx, e.bob, "acme_core", "ada@example.com"); err != nil {
		t.Errorf("an uploader removing another: %v", err)
	}
	if err := e.svc.RemoveUploader(ctx, e.ada, "acme_core", "bob@example.com"); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("a removed uploader still manages the package: %v", err)
	}
}

func TestAuditTrail(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.pkg("acme_core", e.ada)
	_, tok, _ := e.svc.CreateToken(ctx, e.ada, manage.TokenInput{Name: "laptop", Scope: "publish"})
	e.svc.RevokeToken(ctx, e.ada, tok.ID)
	e.svc.CreateGroup(ctx, e.root, "mobile")
	e.svc.SetGroupMember(ctx, e.root, "mobile", "ada@example.com", true)
	g, _ := e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "acme_*", Group: "mobile", Level: "publish"})
	e.svc.DeleteGrant(ctx, e.root, g.ID)
	e.svc.DeleteGroup(ctx, e.root, "mobile")
	// Refused actions leave no trace of having happened.
	e.svc.CreateGroup(ctx, e.ada, "sneaky")
	e.svc.RevokeToken(ctx, e.bob, tok.ID)

	want := []string{
		"cli user.create root@example.com",
		"cli user.create ada@example.com",
		"cli user.create bob@example.com",
		"ada@example.com token.create ada@example.com",
		"ada@example.com token.revoke ada@example.com",
		"root@example.com group.create mobile",
		"root@example.com group.member.add mobile",
		"root@example.com grant.put acme_*",
		"root@example.com grant.delete acme_*",
		"root@example.com group.delete mobile",
	}
	got := e.audited()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit trail:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if _, err := e.svc.ListAudit(ctx, e.ada, meta.AuditFilter{}); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("member reading the audit log: %v", err)
	}
	events, err := e.svc.ListAudit(ctx, e.root, meta.AuditFilter{Action: "grant.put"})
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Details), `"subject":"group:mobile"`) {
		t.Errorf("ListAudit = %+v, %v", events, err)
	}
}

func TestMe(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.pkg("acme_core", e.ada)
	e.svc.CreateGroup(ctx, e.root, "mobile")
	e.svc.SetGroupMember(ctx, e.root, "mobile", "ada@example.com", true)
	e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "ui_*", Group: "mobile", Level: "read"})

	me, err := e.svc.Me(ctx, e.ada)
	if err != nil {
		t.Fatal(err)
	}
	if me.User.Email != "ada@example.com" || strings.Join(me.Groups, ",") != "mobile" || len(me.Grants) != 2 {
		t.Errorf("Me = %+v", me)
	}
	if _, err := e.svc.Me(ctx, nil); !errors.Is(err, manage.ErrForbidden) {
		t.Errorf("Me without an actor: %v", err)
	}
}
