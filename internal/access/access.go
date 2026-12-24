// Package access decides who may do what with which package.
//
// A user's level of access to a package comes from their role and from the
// grants that apply to them. A token can only narrow it: by its scope and by
// the package pattern it is limited to.
package access

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Level is a level of access to a package. Each level includes the ones
// below it.
type Level int

// Levels, lowest first.
const (
	None Level = iota
	Read
	Publish
	Admin
)

// ParseLevel converts a grant level or a token scope, which use the same
// three words.
func ParseLevel(s string) Level {
	switch s {
	case meta.LevelRead:
		return Read
	case meta.LevelPublish:
		return Publish
	case meta.LevelAdmin:
		return Admin
	}
	return None
}

func (l Level) String() string {
	switch l {
	case Read:
		return meta.LevelRead
	case Publish:
		return meta.LevelPublish
	case Admin:
		return meta.LevelAdmin
	}
	return "none"
}

// MaxPatternLength bounds a pattern. Package names are at most 64 characters.
const MaxPatternLength = 64

// ValidatePattern checks a package name or pattern: lower-case letters,
// digits and underscores, with "*" standing for any run of characters.
func ValidatePattern(p string) error {
	if p == "" {
		return errors.New("the pattern is empty")
	}
	if len(p) > MaxPatternLength {
		return fmt.Errorf("the pattern is longer than %d characters", MaxPatternLength)
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '*') {
			return fmt.Errorf("the pattern may contain only lower-case letters, digits, underscores and *, not %q", string(c))
		}
	}
	return nil
}

// Match reports whether name matches pattern, in which "*" stands for any
// run of characters, including none.
func Match(pattern, name string) bool {
	// Iterative matching with backtracking to the last star: linear in
	// practice and without recursion, so a hostile pattern cannot make it
	// expensive.
	p, n := 0, 0
	star, mark := -1, 0
	for n < len(name) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, n
			p++
		case p < len(pattern) && pattern[p] == name[n]:
			p++
			n++
		case star >= 0:
			p = star + 1
			mark++
			n = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// IsPattern reports whether p names more than one package.
func IsPattern(p string) bool { return strings.Contains(p, "*") }

// Actor is who a request acts as.
type Actor struct {
	User meta.User
	// Session is set when the actor signed in with a browser, which carries
	// the user's full rights. Otherwise the actor used a token.
	Session bool
	TokenID int64
	// Scope is the token's scope.
	Scope string
	// Packages is the pattern the token is limited to; empty means no limit.
	Packages string
	// Workload, when not empty, says that the actor is a CI job that
	// presented its platform's identity token instead of a pubpkg token,
	// and describes the job for the audit log.
	Workload string
}

// cap is the most the actor's credential allows for a package, whatever the
// user's own rights.
func (a *Actor) cap(pkg string) Level {
	if a.Session {
		return Admin
	}
	if a.Packages != "" && !Match(a.Packages, pkg) {
		return None
	}
	return ParseLevel(a.Scope)
}

// CanManage reports whether the actor may use the management API at all:
// with a browser session, or a token of the admin scope that is not limited
// to some packages.
func (a *Actor) CanManage() bool {
	return a != nil && (a.Session || (a.Scope == meta.ScopeAdmin && a.Packages == ""))
}

// IsAdmin reports whether the actor may administer the whole server.
func (a *Actor) IsAdmin() bool { return a.CanManage() && a.User.Role == meta.RoleAdmin }

// Read modes: who may read packages.
const (
	ReadPublic     = "public"     // anyone
	ReadPrivate    = "private"    // anyone who is signed in
	ReadRestricted = "restricted" // only those with a grant
)

// Create modes: who may publish a package that does not exist yet.
const (
	CreateMembers = "members" // any user
	CreateGranted = "granted" // only users a grant already covers the name for
)

// Policy is the server-wide part of the access rules.
type Policy struct {
	ReadMode   string
	CreateMode string
}

// GrantStore is the part of meta.Store the engine needs.
type GrantStore interface {
	ListUserGrants(ctx context.Context, userID int64) ([]meta.Grant, error)
}

// Engine answers access questions.
type Engine struct {
	Store  GrantStore
	Policy Policy
}

// granted is the level the user's grants give for a package.
func (e *Engine) granted(ctx context.Context, userID int64, pkg string) (Level, error) {
	grants, err := e.Store.ListUserGrants(ctx, userID)
	if err != nil {
		return None, err
	}
	level := None
	for _, g := range grants {
		if l := ParseLevel(g.Level); l > level && Match(g.Pattern, pkg) {
			level = l
		}
	}
	return level, nil
}

// Level returns what the actor may do with a package. A nil actor is an
// anonymous request.
func (e *Engine) Level(ctx context.Context, a *Actor, pkg string) (Level, error) {
	if a == nil {
		if e.Policy.ReadMode == ReadPublic {
			return Read, nil
		}
		return None, nil
	}
	limit := a.cap(pkg)
	if limit == None {
		return None, nil
	}
	level := Admin
	if a.User.Role != meta.RoleAdmin {
		var err error
		if level, err = e.granted(ctx, a.User.ID, pkg); err != nil {
			return None, err
		}
		if level < Read && e.Policy.ReadMode != ReadRestricted {
			level = Read
		}
	}
	return min(level, limit), nil
}

// Readable returns a function that reports whether the actor may read a
// package. It gives the same answers as Level, and reads the actor's grants
// once, which suits filtering a list.
func (e *Engine) Readable(ctx context.Context, a *Actor) (func(pkg string) bool, error) {
	all := func(string) bool { return true }
	none := func(string) bool { return false }
	if a == nil {
		if e.Policy.ReadMode == ReadPublic {
			return all, nil
		}
		return none, nil
	}
	allowed := func(pkg string) bool { return a.cap(pkg) >= Read }
	if a.User.Role == meta.RoleAdmin || e.Policy.ReadMode != ReadRestricted {
		return allowed, nil
	}
	grants, err := e.Store.ListUserGrants(ctx, a.User.ID)
	if err != nil {
		return nil, err
	}
	return func(pkg string) bool {
		if !allowed(pkg) {
			return false
		}
		for _, g := range grants {
			if ParseLevel(g.Level) >= Read && Match(g.Pattern, pkg) {
				return true
			}
		}
		return false
	}, nil
}

// CanCreate reports whether the actor may publish the first version of a
// package that does not exist yet.
func (e *Engine) CanCreate(ctx context.Context, a *Actor, pkg string) (bool, error) {
	if a == nil || a.cap(pkg) < Publish {
		return false, nil
	}
	if a.User.Role == meta.RoleAdmin || e.Policy.CreateMode != CreateGranted {
		return true, nil
	}
	level, err := e.granted(ctx, a.User.ID, pkg)
	return level >= Publish, err
}
