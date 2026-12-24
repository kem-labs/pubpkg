// Package manage implements the management of users, groups, tokens and
// access to packages. The management API, the web pages and the command line
// all go through it, so the rules about who may change what live in one
// place.
//
// Every operation takes the actor it is done by. A nil actor is the command
// line on the server itself, which may do anything.
package manage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/events"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Error is a failure that is the caller's to fix. Its message is shown to
// them. Any other error from this package is internal.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func invalid(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_request", Message: fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) *Error {
	return &Error{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: "conflict", Message: fmt.Sprintf(format, args...)}
}

// ErrForbidden is returned when the actor may not do what was asked.
var ErrForbidden = &Error{Status: http.StatusForbidden, Code: "insufficient_permissions",
	Message: "You are not allowed to do this. It needs an administrator."}

// Service manages identities and access.
type Service struct {
	Meta   meta.Store
	Access *access.Engine
	Audit  *audit.Recorder
	// Upstream is the cache of the upstream repository; nil unless the
	// server proxies one.
	Upstream Upstream
	// Blobs holds the archives, which deleting a version removes; nil
	// leaves them where they are.
	// Docs, if set, removes the documentation of deleted versions.
	Docs interface {
		Delete(ctx context.Context, pkg, version string) error
	}
	Blobs blob.Store
	// Reindex, if set, is called with a package's name after its versions
	// changed, to bring what search shows up to date.
	Reindex func(ctx context.Context, pkg string) error
	// Events tells webhooks what happened; nil tells nobody.
	Events *events.Dispatcher
	// Logger reports what could not be cleaned up; nil reports nothing.
	Logger *slog.Logger
	// MaxTokenLifetime, if not zero, is the longest a new token may live;
	// tokens that never expire are then refused.
	MaxTokenLifetime time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func isAdmin(by *access.Actor) bool { return by == nil || by.IsAdmin() }

// cleanText checks a name typed by a person: not empty after trimming, at
// most max characters, and nothing but printable characters.
func cleanText(what, value string, max int) (string, error) {
	value = strings.TrimSpace(value)
	switch {
	case value == "":
		return "", invalid("The %s is empty.", what)
	case utf8.RuneCountInString(value) > max:
		return "", invalid("The %s is longer than %d characters.", what, max)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return "", invalid("The %s contains a character that cannot be printed.", what)
		}
	}
	return value, nil
}

// cleanEmail checks the identifier of a user. It need not be a deliverable
// address (a service account may be called "ci-bot"), but it becomes part
// of URLs and log lines, so it is kept plain.
func cleanEmail(value string) (string, error) {
	email := meta.NormalizeEmail(value)
	if email == "" {
		return "", invalid("The email address is empty.")
	}
	if len(email) > 254 {
		return "", invalid("The email address is longer than 254 characters.")
	}
	for _, r := range email {
		if r <= ' ' || r == 0x7f || !unicode.IsPrint(r) || strings.ContainsRune(`/\"'<>,;`, r) {
			return "", invalid("The email address contains a character that is not allowed: %q.", string(r))
		}
	}
	return email, nil
}

func (s *Service) userByEmail(ctx context.Context, email string) (meta.User, error) {
	u, err := s.Meta.GetUserByEmail(ctx, meta.NormalizeEmail(email))
	if errors.Is(err, meta.ErrNotFound) {
		return meta.User{}, notFound("There is no user %q.", meta.NormalizeEmail(email))
	}
	return u, err
}

// ---- tokens ----

// TokenInput describes a token to create.
type TokenInput struct {
	// User is the email address of the user the token is for. Empty means
	// the actor; only an administrator may name someone else.
	User string
	Name string
	// Scope is read, publish or admin. Empty means read.
	Scope string
	// Packages limits the token to a package name or pattern.
	Packages string
	// Lifetime is how long the token is valid; zero means it does not
	// expire.
	Lifetime time.Duration
}

// CreateToken creates a token and returns its secret, which is not stored
// and cannot be shown again.
func (s *Service) CreateToken(ctx context.Context, by *access.Actor, in TokenInput) (secret string, t meta.Token, err error) {
	var user meta.User
	switch {
	case in.User != "" && (by == nil || meta.NormalizeEmail(in.User) != by.User.Email):
		if !isAdmin(by) {
			return "", meta.Token{}, ErrForbidden
		}
		if user, err = s.userByEmail(ctx, in.User); err != nil {
			return "", meta.Token{}, err
		}
	case by == nil:
		return "", meta.Token{}, invalid("The token needs a user.")
	default:
		user = by.User
	}
	if user.Disabled {
		return "", meta.Token{}, invalid("User %s is disabled.", user.Email)
	}

	name, err := cleanText("token name", in.Name, 100)
	if err != nil {
		return "", meta.Token{}, err
	}
	scope := in.Scope
	if scope == "" {
		scope = meta.ScopeRead
	}
	if !meta.ValidScope(scope) {
		return "", meta.Token{}, invalid("The scope must be %s, %s or %s.", meta.ScopeRead, meta.ScopePublish, meta.ScopeAdmin)
	}
	if in.Packages != "" {
		if err := access.ValidatePattern(in.Packages); err != nil {
			return "", meta.Token{}, invalid("The package limit is not valid: %v.", err)
		}
		if scope == meta.ScopeAdmin {
			return "", meta.Token{}, invalid("A token with the admin scope cannot be limited to some packages.")
		}
	}
	switch {
	case in.Lifetime < 0:
		return "", meta.Token{}, invalid("The token's lifetime cannot be negative.")
	case s.MaxTokenLifetime > 0 && (in.Lifetime == 0 || in.Lifetime > s.MaxTokenLifetime):
		return "", meta.Token{}, invalid("On this server a token must expire within %s.", formatDuration(s.MaxTokenLifetime))
	}

	secret, hash := auth.NewToken()
	now := s.now()
	t = meta.Token{Name: name, UserID: user.ID, Owner: user.Email, Hash: hash, Scope: scope, Packages: in.Packages, CreatedAt: now}
	if in.Lifetime > 0 {
		t.ExpiresAt = now.Add(in.Lifetime)
	}
	if t, err = s.Meta.CreateToken(ctx, t); err != nil {
		return "", meta.Token{}, err
	}
	details := map[string]any{"token_id": t.ID, "name": t.Name, "scope": t.Scope}
	if t.Packages != "" {
		details["packages"] = t.Packages
	}
	if !t.ExpiresAt.IsZero() {
		details["expires"] = t.ExpiresAt.UTC().Format(time.RFC3339)
	}
	s.Audit.Record(ctx, audit.ActorName(by), "token.create", user.Email, details)
	return secret, t, nil
}

func formatDuration(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	}
	return d.String()
}

// ListTokens returns the actor's tokens, or with all set, everyone's, which
// needs an administrator.
func (s *Service) ListTokens(ctx context.Context, by *access.Actor, all bool) ([]meta.Token, error) {
	if all || by == nil {
		if !isAdmin(by) {
			return nil, ErrForbidden
		}
		return s.Meta.ListTokens(ctx)
	}
	return s.Meta.ListUserTokens(ctx, by.User.ID)
}

// RevokeToken revokes one of the actor's tokens, or for an administrator,
// anyone's.
func (s *Service) RevokeToken(ctx context.Context, by *access.Actor, id int64) error {
	t, err := s.Meta.GetToken(ctx, id)
	// Someone else's token looks like one that does not exist.
	if errors.Is(err, meta.ErrNotFound) || (err == nil && !isAdmin(by) && t.UserID != by.User.ID) {
		return notFound("There is no token with ID %d.", id)
	}
	if err != nil {
		return err
	}
	if err := s.Meta.RevokeToken(ctx, id, s.now()); err != nil {
		return err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "token.revoke", t.Owner, map[string]any{"token_id": t.ID, "name": t.Name})
	return nil
}

// ---- users ----

// UserInput describes a user to create.
type UserInput struct {
	Email string
	Name  string
	// Role is admin or member. Empty means member.
	Role string
	// Password is optional. A user without one cannot sign in with a
	// password: a service account, or someone who signs in through the
	// identity provider.
	Password string
}

// CreateUser creates a user. It needs an administrator.
func (s *Service) CreateUser(ctx context.Context, by *access.Actor, in UserInput) (meta.User, error) {
	if !isAdmin(by) {
		return meta.User{}, ErrForbidden
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return meta.User{}, err
	}
	u := meta.User{Email: email, Role: in.Role, Source: meta.SourceLocal, CreatedAt: s.now()}
	if in.Name != "" {
		if u.Name, err = cleanText("name", in.Name, 200); err != nil {
			return meta.User{}, err
		}
	}
	if u.Role == "" {
		u.Role = meta.RoleMember
	}
	if u.Role != meta.RoleAdmin && u.Role != meta.RoleMember {
		return meta.User{}, invalid("The role must be %s or %s.", meta.RoleAdmin, meta.RoleMember)
	}
	if in.Password != "" {
		if u.PasswordHash, err = auth.HashPassword(in.Password); err != nil {
			return meta.User{}, invalid("%s.", capitalize(err.Error()))
		}
	}
	created, err := s.Meta.CreateUser(ctx, u)
	if errors.Is(err, meta.ErrExists) {
		return meta.User{}, conflict("A user %q already exists.", email)
	}
	if err != nil {
		return meta.User{}, err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "user.create", email, map[string]any{"role": u.Role, "password": in.Password != ""})
	return created, nil
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ListUsers returns all users. It needs an administrator.
func (s *Service) ListUsers(ctx context.Context, by *access.Actor) ([]meta.User, error) {
	if !isAdmin(by) {
		return nil, ErrForbidden
	}
	return s.Meta.ListUsers(ctx)
}

// GetUser returns one user. It needs an administrator, except for oneself.
func (s *Service) GetUser(ctx context.Context, by *access.Actor, email string) (meta.User, error) {
	if !isAdmin(by) && meta.NormalizeEmail(email) != by.User.Email {
		return meta.User{}, ErrForbidden
	}
	return s.userByEmail(ctx, email)
}

// UserPatch changes a user. Nil fields are left as they are.
type UserPatch struct {
	Name     *string
	Role     *string
	Disabled *bool
	// Password sets a new password; an empty one removes it.
	Password *string
}

// UpdateUser changes a user. It needs an administrator, who cannot take
// their own administrator role away or disable themselves: that way there
// is always at least one left.
func (s *Service) UpdateUser(ctx context.Context, by *access.Actor, email string, patch UserPatch) (meta.User, error) {
	if !isAdmin(by) {
		return meta.User{}, ErrForbidden
	}
	u, err := s.userByEmail(ctx, email)
	if err != nil {
		return meta.User{}, err
	}
	self := by != nil && by.User.ID == u.ID
	changed := map[string]any{}
	endSessions := false

	if patch.Name != nil && *patch.Name != u.Name {
		name := ""
		if strings.TrimSpace(*patch.Name) != "" {
			if name, err = cleanText("name", *patch.Name, 200); err != nil {
				return meta.User{}, err
			}
		}
		u.Name, changed["name"] = name, name
	}
	if patch.Role != nil && *patch.Role != u.Role {
		if *patch.Role != meta.RoleAdmin && *patch.Role != meta.RoleMember {
			return meta.User{}, invalid("The role must be %s or %s.", meta.RoleAdmin, meta.RoleMember)
		}
		if self {
			return meta.User{}, invalid("You cannot change your own role. Ask another administrator.")
		}
		u.Role, changed["role"] = *patch.Role, *patch.Role
	}
	if patch.Disabled != nil && *patch.Disabled != u.Disabled {
		if self {
			return meta.User{}, invalid("You cannot disable your own account. Ask another administrator.")
		}
		u.Disabled, changed["disabled"] = *patch.Disabled, *patch.Disabled
		endSessions = endSessions || u.Disabled
	}
	if patch.Password != nil {
		u.PasswordHash = ""
		if *patch.Password != "" {
			if u.PasswordHash, err = auth.HashPassword(*patch.Password); err != nil {
				return meta.User{}, invalid("%s.", capitalize(err.Error()))
			}
		}
		changed["password"] = *patch.Password != ""
		endSessions = true
	}
	if len(changed) == 0 {
		return u, nil
	}
	if err := s.Meta.UpdateUser(ctx, u); err != nil {
		return meta.User{}, err
	}
	if endSessions {
		// Whoever was signed in as this user must sign in again.
		if err := s.Meta.DeleteUserSessions(ctx, u.ID); err != nil {
			return meta.User{}, err
		}
	}
	s.Audit.Record(ctx, audit.ActorName(by), "user.update", u.Email, changed)
	return u, nil
}

// ChangeOwnPassword lets a signed-in user replace their password, given the
// current one.
func (s *Service) ChangeOwnPassword(ctx context.Context, by *access.Actor, current, next string) error {
	if by == nil {
		return ErrForbidden
	}
	u, err := s.Meta.GetUser(ctx, by.User.ID)
	if err != nil {
		return err
	}
	if u.PasswordHash == "" {
		return invalid("This account has no password; it signs in another way.")
	}
	if !auth.VerifyPassword(u.PasswordHash, current) {
		return invalid("The current password is not correct.")
	}
	if u.PasswordHash, err = auth.HashPassword(next); err != nil {
		return invalid("%s.", capitalize(err.Error()))
	}
	if err := s.Meta.UpdateUser(ctx, u); err != nil {
		return err
	}
	// Whoever knew the old password is signed out. The caller starts a new
	// session if the user should stay signed in.
	if err := s.Meta.DeleteUserSessions(ctx, u.ID); err != nil {
		return err
	}
	s.Audit.Record(ctx, u.Email, "user.password", u.Email, nil)
	return nil
}

// ---- groups ----

// GroupInfo is a group with its members' email addresses.
type GroupInfo struct {
	meta.Group
	Members []string
}

func (s *Service) group(ctx context.Context, name string) (meta.Group, error) {
	g, err := s.Meta.GetGroup(ctx, strings.TrimSpace(name))
	if errors.Is(err, meta.ErrNotFound) {
		return meta.Group{}, notFound("There is no group %q.", strings.TrimSpace(name))
	}
	return g, err
}

// CreateGroup creates a group. It needs an administrator.
func (s *Service) CreateGroup(ctx context.Context, by *access.Actor, name string) (meta.Group, error) {
	if !isAdmin(by) {
		return meta.Group{}, ErrForbidden
	}
	name, err := cleanText("group name", name, 128)
	if err != nil {
		return meta.Group{}, err
	}
	if strings.Contains(name, "/") {
		return meta.Group{}, invalid("The group name must not contain a slash.")
	}
	g, err := s.Meta.CreateGroup(ctx, name, s.now())
	if errors.Is(err, meta.ErrExists) {
		return meta.Group{}, conflict("A group %q already exists.", name)
	}
	if err != nil {
		return meta.Group{}, err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "group.create", name, nil)
	return g, nil
}

// ListGroups returns all groups with their members. It needs an
// administrator.
func (s *Service) ListGroups(ctx context.Context, by *access.Actor) ([]GroupInfo, error) {
	if !isAdmin(by) {
		return nil, ErrForbidden
	}
	groups, err := s.Meta.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]GroupInfo, 0, len(groups))
	for _, g := range groups {
		members, err := s.Meta.ListGroupMembers(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		info := GroupInfo{Group: g, Members: make([]string, 0, len(members))}
		for _, m := range members {
			info.Members = append(info.Members, m.Email)
		}
		out = append(out, info)
	}
	return out, nil
}

// DeleteGroup deletes a group and the grants made to it. It needs an
// administrator.
func (s *Service) DeleteGroup(ctx context.Context, by *access.Actor, name string) error {
	if !isAdmin(by) {
		return ErrForbidden
	}
	g, err := s.group(ctx, name)
	if err != nil {
		return err
	}
	if err := s.Meta.DeleteGroup(ctx, g.Name); err != nil && !errors.Is(err, meta.ErrNotFound) {
		return err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "group.delete", g.Name, nil)
	return nil
}

// SetGroupMember adds a user to a group or removes them. It needs an
// administrator.
func (s *Service) SetGroupMember(ctx context.Context, by *access.Actor, groupName, email string, member bool) error {
	if !isAdmin(by) {
		return ErrForbidden
	}
	g, err := s.group(ctx, groupName)
	if err != nil {
		return err
	}
	u, err := s.userByEmail(ctx, email)
	if err != nil {
		return err
	}
	action := "group.member.add"
	if member {
		err = s.Meta.AddGroupMember(ctx, g.ID, u.ID, meta.MemberManual)
	} else {
		action = "group.member.remove"
		err = s.Meta.RemoveGroupMember(ctx, g.ID, u.ID)
	}
	if err != nil {
		return err
	}
	s.Audit.Record(ctx, audit.ActorName(by), action, g.Name, map[string]any{"user": u.Email})
	return nil
}

// ---- grants ----

// canAdminister reports whether the actor may manage who has access to one
// package.
func (s *Service) canAdminister(ctx context.Context, by *access.Actor, pkg string) (bool, error) {
	if isAdmin(by) {
		return true, nil
	}
	level, err := s.Access.Level(ctx, by, pkg)
	return level >= access.Admin, err
}

// GrantInput describes a grant: exactly one of User and Group is set.
type GrantInput struct {
	Pattern string
	User    string
	Group   string
	Level   string
}

// PutGrant gives a user or a group access to the packages a pattern names,
// or changes the level of the access they have. An administrator may grant
// anything. Other users may grant access to a single existing package they
// administer.
func (s *Service) PutGrant(ctx context.Context, by *access.Actor, in GrantInput) (meta.Grant, error) {
	if err := access.ValidatePattern(in.Pattern); err != nil {
		return meta.Grant{}, invalid("The package pattern is not valid: %v.", err)
	}
	if !meta.ValidLevel(in.Level) {
		return meta.Grant{}, invalid("The level must be %s, %s or %s.", meta.LevelRead, meta.LevelPublish, meta.LevelAdmin)
	}
	if (in.User == "") == (in.Group == "") {
		return meta.Grant{}, invalid("Give either a user or a group.")
	}
	if !isAdmin(by) {
		if access.IsPattern(in.Pattern) {
			return meta.Grant{}, ErrForbidden
		}
		if _, err := s.Meta.GetPackage(ctx, in.Pattern); errors.Is(err, meta.ErrNotFound) {
			return meta.Grant{}, ErrForbidden
		} else if err != nil {
			return meta.Grant{}, err
		}
		ok, err := s.canAdminister(ctx, by, in.Pattern)
		if err != nil {
			return meta.Grant{}, err
		}
		if !ok {
			return meta.Grant{}, ErrForbidden
		}
	}

	g := meta.Grant{Pattern: in.Pattern, Level: in.Level, CreatedAt: s.now(), CreatedBy: audit.ActorName(by)}
	subject := ""
	if in.User != "" {
		u, err := s.userByEmail(ctx, in.User)
		if err != nil {
			return meta.Grant{}, err
		}
		g.UserID, subject = u.ID, "user:"+u.Email
	} else {
		grp, err := s.group(ctx, in.Group)
		if err != nil {
			return meta.Grant{}, err
		}
		g.GroupID, subject = grp.ID, "group:"+grp.Name
	}
	stored, err := s.Meta.PutGrant(ctx, g)
	if err != nil {
		return meta.Grant{}, err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "grant.put", in.Pattern, map[string]any{"subject": subject, "level": in.Level, "grant_id": stored.ID})
	return stored, nil
}

// ListGrants returns grants. With pkg empty it returns all of them, which
// needs an administrator. With pkg set it returns those that apply to that
// package, which its administrators may see too.
func (s *Service) ListGrants(ctx context.Context, by *access.Actor, pkg string) ([]meta.Grant, error) {
	if pkg == "" {
		if !isAdmin(by) {
			return nil, ErrForbidden
		}
		return s.Meta.ListGrants(ctx)
	}
	ok, err := s.canAdminister(ctx, by, pkg)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrForbidden
	}
	all, err := s.Meta.ListGrants(ctx)
	if err != nil {
		return nil, err
	}
	out := all[:0:0]
	for _, g := range all {
		if access.Match(g.Pattern, pkg) {
			out = append(out, g)
		}
	}
	return out, nil
}

// DeleteGrant removes a grant. An administrator may remove any. Other users
// may remove grants on a single package they administer, except their own:
// that way a package is never left without anyone to administer it by
// accident.
func (s *Service) DeleteGrant(ctx context.Context, by *access.Actor, id int64) error {
	g, err := s.Meta.GetGrant(ctx, id)
	missing := notFound("There is no grant with ID %d.", id)
	if errors.Is(err, meta.ErrNotFound) {
		return missing
	}
	if err != nil {
		return err
	}
	if !isAdmin(by) {
		if access.IsPattern(g.Pattern) {
			return missing
		}
		ok, err := s.canAdminister(ctx, by, g.Pattern)
		if err != nil {
			return err
		}
		if !ok {
			return missing
		}
		if g.UserID == by.User.ID {
			return invalid("You cannot remove your own access to %s. Ask another of its administrators.", g.Pattern)
		}
	}
	if err := s.Meta.DeleteGrant(ctx, id); err != nil && !errors.Is(err, meta.ErrNotFound) {
		return err
	}
	subject := "user:" + g.User
	if g.GroupID != 0 {
		subject = "group:" + g.Group
	}
	s.Audit.Record(ctx, audit.ActorName(by), "grant.delete", g.Pattern, map[string]any{"subject": subject, "level": g.Level, "grant_id": g.ID})
	return nil
}

// ---- uploaders, as the pub client knows them ----

// AddUploader makes a user an administrator of a package, which is what an
// "uploader" is on pub.dev: someone who may publish it and manage its other
// uploaders.
func (s *Service) AddUploader(ctx context.Context, by *access.Actor, pkg, email string) error {
	if _, err := s.Meta.GetPackage(ctx, pkg); errors.Is(err, meta.ErrNotFound) {
		return notFound("There is no package %q.", pkg)
	} else if err != nil {
		return err
	}
	_, err := s.PutGrant(ctx, by, GrantInput{Pattern: pkg, User: email, Level: meta.LevelAdmin})
	return err
}

// RemoveUploader removes a user's own access to a package.
func (s *Service) RemoveUploader(ctx context.Context, by *access.Actor, pkg, email string) error {
	ok, err := s.canAdminister(ctx, by, pkg)
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	u, err := s.userByEmail(ctx, email)
	if err != nil {
		return err
	}
	grants, err := s.Meta.ListGrants(ctx)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.Pattern == pkg && g.UserID == u.ID {
			return s.DeleteGrant(ctx, by, g.ID)
		}
	}
	return notFound("%s is not an uploader of %s.", u.Email, pkg)
}

// ---- the audit log ----

// ListAudit returns audit events, newest first. It needs an administrator.
func (s *Service) ListAudit(ctx context.Context, by *access.Actor, f meta.AuditFilter) ([]meta.AuditEvent, error) {
	if !isAdmin(by) {
		return nil, ErrForbidden
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	return s.Meta.ListAudit(ctx, f)
}

// ---- the actor's own account ----

// Account is what a user may know about themselves.
type Account struct {
	User   meta.User
	Groups []string
	Grants []meta.Grant
}

// Me returns the actor's own account.
func (s *Service) Me(ctx context.Context, by *access.Actor) (Account, error) {
	if by == nil {
		return Account{}, ErrForbidden
	}
	groups, err := s.Meta.ListUserGroups(ctx, by.User.ID)
	if err != nil {
		return Account{}, err
	}
	grants, err := s.Meta.ListUserGrants(ctx, by.User.ID)
	if err != nil {
		return Account{}, err
	}
	a := Account{User: by.User, Grants: grants, Groups: make([]string, 0, len(groups))}
	for _, g := range groups {
		a.Groups = append(a.Groups, g.Name)
	}
	return a, nil
}

// ParseLifetime parses how long something should last: a number of days
// such as "90d", or a Go duration such as "12h" or "30m". The empty string
// is zero, which callers take to mean "does not expire".
func ParseLifetime(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, nil
	}
	bad := invalid("%q is not a valid lifetime. Examples: 90d, 12h, 30m.", text)
	var d time.Duration
	if days, ok := strings.CutSuffix(text, "d"); ok {
		n := 0
		for _, c := range days {
			if c < '0' || c > '9' || n > 36500 {
				return 0, bad
			}
			n = n*10 + int(c-'0')
		}
		if days == "" || n > 36500 {
			return 0, bad
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(text); err != nil {
			return 0, bad
		}
	}
	if d <= 0 {
		return 0, bad
	}
	return d, nil
}
