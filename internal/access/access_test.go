package access

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"foo", "foo", true},
		{"foo", "foo_bar", false},
		{"foo", "fo", false},
		{"foo", "", false},
		{"*", "", true},
		{"*", "anything", true},
		{"acme_*", "acme_core", true},
		{"acme_*", "acme_", true},
		{"acme_*", "acme", false},
		{"acme_*", "xacme_core", false},
		{"*_internal", "billing_internal", true},
		{"*_internal", "billing_internal_x", false},
		{"acme_*_ui", "acme_core_ui", true},
		{"acme_*_ui", "acme__ui", true},
		{"acme_*_ui", "acme_ui", false},
		{"a*b*c", "abc", true},
		{"a*b*c", "aXbXc", true},
		{"a*b*c", "aXbXcX", false},
		{"a*b*c", "abcbc", true},
		{"**", "x", true},
		{"a**b", "ab", true},
		{"*a", "aaa", true},
		{"*ab", "aab", true},
		{"*ab", "aba", false},
		{"", "", true},
		{"", "x", false},
		// A pattern is not a regular expression.
		{"a.c", "abc", false},
		{"a?c", "abc", false},
		{"[a-z]*", "abc", false},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

// A pattern built to make naive matchers backtrack must stay cheap.
func TestMatchIsNotExponential(t *testing.T) {
	pattern := strings.Repeat("a*", 32) + "b"
	name := strings.Repeat("a", 64)
	if Match(pattern, name) {
		t.Error("matched")
	}
}

func FuzzMatch(f *testing.F) {
	f.Add("acme_*", "acme_core")
	f.Add("a*b*c", "abcbc")
	f.Fuzz(func(t *testing.T, pattern, name string) {
		if len(pattern) > 64 || len(name) > 64 {
			return
		}
		got := Match(pattern, name)
		// Without a star, a pattern matches only itself.
		if !strings.Contains(pattern, "*") && got != (pattern == name) {
			t.Errorf("Match(%q, %q) = %v", pattern, name, got)
		}
		// A leading and trailing star match any name containing the rest.
		if !strings.Contains(pattern, "*") && !Match("*"+pattern+"*", name) == strings.Contains(name, pattern) {
			t.Errorf("Match(%q, %q) disagrees with strings.Contains", "*"+pattern+"*", name)
		}
	})
}

func TestValidatePattern(t *testing.T) {
	for _, p := range []string{"foo", "acme_*", "*", "a1_b2", "*_x_*", strings.Repeat("a", 64)} {
		if err := ValidatePattern(p); err != nil {
			t.Errorf("ValidatePattern(%q) = %v", p, err)
		}
	}
	for _, p := range []string{"", "Foo", "a-b", "a b", "a.b", "a?", "é", "a/b", strings.Repeat("a", 65)} {
		if err := ValidatePattern(p); err == nil {
			t.Errorf("ValidatePattern(%q) accepted", p)
		}
	}
}

type grants map[int64][]meta.Grant

func (g grants) ListUserGrants(_ context.Context, id int64) ([]meta.Grant, error) { return g[id], nil }

func TestLevel(t *testing.T) {
	member := meta.User{ID: 1, Role: meta.RoleMember}
	admin := meta.User{ID: 2, Role: meta.RoleAdmin}
	store := grants{1: {
		{Pattern: "acme_*", Level: meta.LevelPublish},
		{Pattern: "acme_core", Level: meta.LevelAdmin},
		{Pattern: "docs", Level: meta.LevelRead},
	}}
	token := func(u meta.User, scope, packages string) *Actor {
		return &Actor{User: u, TokenID: 1, Scope: scope, Packages: packages}
	}

	cases := []struct {
		name  string
		mode  string
		actor *Actor
		pkg   string
		want  Level
	}{
		{"anonymous, public", ReadPublic, nil, "foo", Read},
		{"anonymous, private", ReadPrivate, nil, "foo", None},
		{"anonymous, restricted", ReadRestricted, nil, "foo", None},

		{"member, no grant, private", ReadPrivate, token(member, "admin", ""), "foo", Read},
		{"member, no grant, public", ReadPublic, token(member, "admin", ""), "foo", Read},
		{"member, no grant, restricted", ReadRestricted, token(member, "admin", ""), "foo", None},
		{"member, read grant, restricted", ReadRestricted, token(member, "admin", ""), "docs", Read},

		{"pattern grant", ReadPrivate, token(member, "admin", ""), "acme_ui", Publish},
		{"the highest matching grant wins", ReadPrivate, token(member, "admin", ""), "acme_core", Admin},

		{"scope caps a grant: read", ReadPrivate, token(member, "read", ""), "acme_core", Read},
		{"scope caps a grant: publish", ReadPrivate, token(member, "publish", ""), "acme_core", Publish},
		{"scope does not raise a grant", ReadPrivate, token(member, "admin", ""), "docs", Read},

		{"token limited to other packages", ReadPrivate, token(member, "publish", "billing_*"), "acme_core", None},
		{"token limited to these packages", ReadPrivate, token(member, "publish", "acme_*"), "acme_core", Publish},
		{"a limited token cannot read others even in public mode", ReadPublic, token(member, "read", "acme_*"), "foo", None},

		{"administrator", ReadRestricted, token(admin, "admin", ""), "anything", Admin},
		{"administrator's read token", ReadRestricted, token(admin, "read", ""), "anything", Read},
		{"administrator's limited token", ReadRestricted, token(admin, "publish", "acme_*"), "other", None},

		{"browser session has the user's full rights", ReadPrivate, &Actor{User: member, Session: true}, "acme_core", Admin},
		{"browser session, no grant", ReadRestricted, &Actor{User: member, Session: true}, "foo", None},
	}
	for _, c := range cases {
		e := &Engine{Store: store, Policy: Policy{ReadMode: c.mode}}
		got, err := e.Level(t.Context(), c.actor, c.pkg)
		if err != nil || got != c.want {
			t.Errorf("%s: Level = %v, %v; want %v", c.name, got, err, c.want)
		}
		// The filter for lists gives the same answer about reading.
		readable, err := e.Readable(t.Context(), c.actor)
		if err != nil || readable(c.pkg) != (c.want >= Read) {
			t.Errorf("%s: Readable = %v, %v; want %v", c.name, err == nil && readable(c.pkg), err, c.want >= Read)
		}
	}
}

func TestCanCreate(t *testing.T) {
	member := meta.User{ID: 1, Role: meta.RoleMember}
	admin := meta.User{ID: 2, Role: meta.RoleAdmin}
	store := grants{1: {{Pattern: "acme_*", Level: meta.LevelPublish}, {Pattern: "docs_*", Level: meta.LevelRead}}}

	cases := []struct {
		name  string
		mode  string
		actor *Actor
		pkg   string
		want  bool
	}{
		{"anonymous", CreateMembers, nil, "new", false},
		{"any member", CreateMembers, &Actor{User: member, Scope: "publish"}, "new", true},
		{"read token", CreateMembers, &Actor{User: member, Scope: "read"}, "new", false},
		{"token limited elsewhere", CreateMembers, &Actor{User: member, Scope: "publish", Packages: "acme_*"}, "new", false},
		{"token limited to the name", CreateMembers, &Actor{User: member, Scope: "publish", Packages: "acme_*"}, "acme_new", true},

		{"granted mode, no grant", CreateGranted, &Actor{User: member, Scope: "publish"}, "new", false},
		{"granted mode, publish grant", CreateGranted, &Actor{User: member, Scope: "publish"}, "acme_new", true},
		{"granted mode, read grant is not enough", CreateGranted, &Actor{User: member, Scope: "publish"}, "docs_new", false},
		{"granted mode, administrator", CreateGranted, &Actor{User: admin, Scope: "publish"}, "new", true},
		{"granted mode, administrator's read token", CreateGranted, &Actor{User: admin, Scope: "read"}, "new", false},
	}
	for _, c := range cases {
		e := &Engine{Store: store, Policy: Policy{ReadMode: ReadPrivate, CreateMode: c.mode}}
		got, err := e.CanCreate(t.Context(), c.actor, c.pkg)
		if err != nil || got != c.want {
			t.Errorf("%s: CanCreate = %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestManageRights(t *testing.T) {
	member := meta.User{ID: 1, Role: meta.RoleMember}
	admin := meta.User{ID: 2, Role: meta.RoleAdmin}
	cases := []struct {
		actor              *Actor
		canManage, isAdmin bool
	}{
		{nil, false, false},
		{&Actor{User: member, Session: true}, true, false},
		{&Actor{User: admin, Session: true}, true, true},
		{&Actor{User: admin, Scope: "admin"}, true, true},
		{&Actor{User: member, Scope: "admin"}, true, false},
		{&Actor{User: admin, Scope: "publish"}, false, false},
		{&Actor{User: admin, Scope: "admin", Packages: "acme_*"}, false, false},
	}
	for i, c := range cases {
		if got := c.actor.CanManage(); got != c.canManage {
			t.Errorf("case %d: CanManage = %v", i, got)
		}
		if c.actor != nil {
			if got := c.actor.IsAdmin(); got != c.isAdmin {
				t.Errorf("case %d: IsAdmin = %v", i, got)
			}
		}
	}
}

type failing struct{}

func (failing) ListUserGrants(context.Context, int64) ([]meta.Grant, error) {
	return nil, errors.New("database is down")
}

// A failure to look up grants must never read as "allowed".
func TestStoreFailureDenies(t *testing.T) {
	e := &Engine{Store: failing{}, Policy: Policy{ReadMode: ReadPrivate, CreateMode: CreateGranted}}
	a := &Actor{User: meta.User{ID: 1, Role: meta.RoleMember}, Scope: "publish"}
	if level, err := e.Level(t.Context(), a, "foo"); err == nil || level != None {
		t.Errorf("Level = %v, %v", level, err)
	}
	if ok, err := e.CanCreate(t.Context(), a, "foo"); err == nil || ok {
		t.Errorf("CanCreate = %v, %v", ok, err)
	}
	e.Policy.ReadMode = ReadRestricted
	if readable, err := e.Readable(t.Context(), a); err == nil || readable != nil {
		t.Errorf("Readable: no error from a failing store")
	}
}
