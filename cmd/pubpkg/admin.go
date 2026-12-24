package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

const userUsage = `Manage users.

Usage:
  pubpkg user create --email EMAIL [--name NAME] [--role admin|member] [--password-stdin]
  pubpkg user list
  pubpkg user update EMAIL [--name NAME] [--role admin|member] [--disable | --enable]
                           [--password-stdin | --no-password]

With --password-stdin the password is read from standard input, so that it
does not end up in the shell's history:
  pubpkg user create --email you@example.com --role admin --password-stdin

A user without a password cannot sign in to the web pages with one. That
suits build servers, which only use tokens, and people who sign in through
the identity provider. Disabling a user stops their tokens and signs them
out at once.
` + onDatabase

func (c *cli) user(ctx context.Context, args []string) int {
	return c.subcommand(ctx, "user", userUsage, args, map[string]func(context.Context, []string) int{
		"create": c.userCreate, "list": c.userList, "update": c.userUpdate,
	})
}

func (c *cli) userCreate(ctx context.Context, args []string) int {
	const cmd = "pubpkg user create"
	fl, configFile := c.flagSet(cmd, cmd+" --email EMAIL [flags]")
	email := fl.String("email", "", "the user's `email` address, which identifies them (required)")
	name := fl.String("name", "", "the user's name, for display")
	role := fl.String("role", meta.RoleMember, "\"admin\" (may do everything) or \"member\" (may do what they are given access to)")
	withPassword := fl.Bool("password-stdin", false, "read a password for the user from standard input")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() > 0 || strings.TrimSpace(*email) == "" {
		fmt.Fprintf(c.stderr, "%s: --email is required, and there are no other arguments\n", cmd)
		return 2
	}
	in := manage.UserInput{Email: *email, Name: *name, Role: *role}
	if *withPassword {
		var err error
		if in.Password, err = c.readPassword(); err != nil {
			fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
			return 2
		}
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()
	u, err := t.manage.CreateUser(ctx, nil, in)
	if err != nil {
		return c.failed(cmd, err)
	}
	how := "They have no password; create tokens for them with \"pubpkg token create --owner " + u.Email + "\"."
	if u.PasswordHash != "" {
		how = "They can sign in to the web pages with the password to create tokens."
	}
	fmt.Fprintf(c.stderr, "Created user %s (%s). %s\n", u.Email, u.Role, how)
	return 0
}

func (c *cli) userList(ctx context.Context, args []string) int {
	t, code := c.noArgs(ctx, "pubpkg user list", args)
	if t == nil {
		return code
	}
	defer t.store.Close()
	users, err := t.manage.ListUsers(ctx, nil)
	if err != nil {
		return c.failed("pubpkg user list", err)
	}
	if len(users) == 0 {
		fmt.Fprintln(c.stderr, `No users. Create one with "pubpkg user create".`)
		return 0
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "EMAIL\tNAME\tROLE\tSTATUS\tSIGNS IN WITH\tCREATED\tLAST SIGN-IN")
	for _, u := range users {
		status := "active"
		if u.Disabled {
			status = "disabled"
		}
		how := "tokens only"
		switch {
		case u.PasswordHash != "" && u.Source == meta.SourceOIDC:
			how = "password, provider"
		case u.PasswordHash != "":
			how = "password"
		case u.Source == meta.SourceOIDC:
			how = "provider"
		}
		name := u.Name
		if name == "" {
			name = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", u.Email, name, u.Role, status, how,
			formatTime(u.CreatedAt, "-"), formatTime(u.LastLoginAt, "never"))
	}
	w.Flush()
	return 0
}

func (c *cli) userUpdate(ctx context.Context, args []string) int {
	const cmd = "pubpkg user update"
	// The address comes first, as in "user update EMAIL --role admin".
	email := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		email, args = args[0], args[1:]
	}
	fl, configFile := c.flagSet(cmd, cmd+" EMAIL [flags]")
	name := fl.String("name", "", "a new name")
	role := fl.String("role", "", "a new role: \"admin\" or \"member\"")
	disable := fl.Bool("disable", false, "stop the user's tokens and sign them out")
	enable := fl.Bool("enable", false, "let a disabled user in again")
	withPassword := fl.Bool("password-stdin", false, "read a new password from standard input")
	noPassword := fl.Bool("no-password", false, "remove the user's password")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if email == "" && fl.NArg() == 1 {
		email = fl.Arg(0)
	} else if fl.NArg() > 0 {
		email = ""
	}
	switch {
	case email == "":
		fmt.Fprintf(c.stderr, "%s: give the user's email address first, then what to change\n", cmd)
		return 2
	case *disable && *enable:
		fmt.Fprintf(c.stderr, "%s: --disable and --enable cannot be used together\n", cmd)
		return 2
	case *withPassword && *noPassword:
		fmt.Fprintf(c.stderr, "%s: --password-stdin and --no-password cannot be used together\n", cmd)
		return 2
	}
	patch := manage.UserPatch{}
	fl.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "name":
			patch.Name = name
		case "role":
			patch.Role = role
		}
	})
	if *disable || *enable {
		patch.Disabled = disable
	}
	if *noPassword {
		empty := ""
		patch.Password = &empty
	}
	if *withPassword {
		pw, err := c.readPassword()
		if err != nil {
			fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
			return 2
		}
		patch.Password = &pw
	}
	if patch == (manage.UserPatch{}) {
		fmt.Fprintf(c.stderr, "%s: nothing to change; see %s -h\n", cmd, cmd)
		return 2
	}

	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()
	u, err := t.manage.UpdateUser(ctx, nil, email, patch)
	if err != nil {
		return c.failed(cmd, err)
	}
	status := "active"
	if u.Disabled {
		status = "disabled"
	}
	fmt.Fprintf(c.stderr, "Updated user %s: role %s, %s.\n", u.Email, u.Role, status)
	return 0
}

const groupUsage = `Manage groups of users, which can be given access to packages together.

Usage:
  pubpkg group create NAME
  pubpkg group list
  pubpkg group delete NAME          Also removes the access given to the group
  pubpkg group add NAME EMAIL       Make a user a member
  pubpkg group remove NAME EMAIL
` + onDatabase

func (c *cli) group(ctx context.Context, args []string) int {
	return c.subcommand(ctx, "group", groupUsage, args, map[string]func(context.Context, []string) int{
		"create": func(ctx context.Context, a []string) int {
			return c.withArgs(ctx, "pubpkg group create", "NAME", a, func(t *adminTools, a []string) (string, error) {
				g, err := t.manage.CreateGroup(ctx, nil, a[0])
				return fmt.Sprintf("Created group %s.", g.Name), err
			})
		},
		"delete": func(ctx context.Context, a []string) int {
			return c.withArgs(ctx, "pubpkg group delete", "NAME", a, func(t *adminTools, a []string) (string, error) {
				return fmt.Sprintf("Deleted group %s and the access it was given.", a[0]), t.manage.DeleteGroup(ctx, nil, a[0])
			})
		},
		"add": func(ctx context.Context, a []string) int {
			return c.withArgs(ctx, "pubpkg group add", "NAME EMAIL", a, func(t *adminTools, a []string) (string, error) {
				return fmt.Sprintf("%s is a member of %s.", a[1], a[0]), t.manage.SetGroupMember(ctx, nil, a[0], a[1], true)
			})
		},
		"remove": func(ctx context.Context, a []string) int {
			return c.withArgs(ctx, "pubpkg group remove", "NAME EMAIL", a, func(t *adminTools, a []string) (string, error) {
				return fmt.Sprintf("%s is no longer a member of %s.", a[1], a[0]), t.manage.SetGroupMember(ctx, nil, a[0], a[1], false)
			})
		},
		"list": c.groupList,
	})
}

// withArgs runs a command that takes the positional arguments named in
// synopsis and prints the sentence do returns.
func (c *cli) withArgs(ctx context.Context, name, synopsis string, args []string, do func(*adminTools, []string) (string, error)) int {
	fl, configFile := c.flagSet(name, name+" [flags] "+synopsis)
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if want := len(strings.Fields(synopsis)); fl.NArg() != want {
		fmt.Fprintf(c.stderr, "Usage: %s %s\n", name, synopsis)
		return 2
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()
	done, err := do(t, fl.Args())
	if err != nil {
		return c.failed(name, err)
	}
	fmt.Fprintln(c.stderr, done)
	return 0
}

func (c *cli) groupList(ctx context.Context, args []string) int {
	t, code := c.noArgs(ctx, "pubpkg group list", args)
	if t == nil {
		return code
	}
	defer t.store.Close()
	groups, err := t.manage.ListGroups(ctx, nil)
	if err != nil {
		return c.failed("pubpkg group list", err)
	}
	if len(groups) == 0 {
		fmt.Fprintln(c.stderr, `No groups. Create one with "pubpkg group create NAME".`)
		return 0
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tMEMBERS")
	for _, g := range groups {
		members := strings.Join(g.Members, ", ")
		if members == "" {
			members = "-"
		}
		fmt.Fprintf(w, "%s\t%s\n", g.Name, members)
	}
	w.Flush()
	return 0
}

const grantUsage = `Manage who has access to which packages.

Usage:
  pubpkg grant add --packages PATTERN (--user EMAIL | --group NAME) --level read|publish|admin
  pubpkg grant list [--package NAME]
  pubpkg grant remove ID

PATTERN is a package name, or a pattern in which * stands for any run of
characters: "acme_*" covers acme_core, acme_ui and every later acme_ package.
Each level includes the one before it; "admin" also lets someone manage who
has access to the package. Whoever first publishes a package gets "admin" on
it. Administrators of the server need no grants.
` + onDatabase

func (c *cli) grant(ctx context.Context, args []string) int {
	return c.subcommand(ctx, "grant", grantUsage, args, map[string]func(context.Context, []string) int{
		"add": c.grantAdd, "list": c.grantList, "remove": c.grantRemove,
	})
}

func (c *cli) grantAdd(ctx context.Context, args []string) int {
	const cmd = "pubpkg grant add"
	fl, configFile := c.flagSet(cmd, cmd+" --packages PATTERN (--user EMAIL | --group NAME) --level LEVEL")
	packages := fl.String("packages", "", "a package name or `pattern` such as \"acme_*\" (required)")
	user := fl.String("user", "", "the `email` address of the user to give access to")
	group := fl.String("group", "", "the `name` of the group to give access to")
	level := fl.String("level", "", "\"read\", \"publish\" or \"admin\" (required)")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() > 0 || *packages == "" || *level == "" || (*user == "") == (*group == "") {
		fmt.Fprintf(c.stderr, "%s: give --packages, --level, and either --user or --group\n", cmd)
		return 2
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()
	g, err := t.manage.PutGrant(ctx, nil, manage.GrantInput{Pattern: *packages, User: *user, Group: *group, Level: *level})
	if err != nil {
		return c.failed(cmd, err)
	}
	fmt.Fprintf(c.stderr, "Grant %d: %s has %s access to %s.\n", g.ID, grantee(g), g.Level, g.Pattern)
	return 0
}

func grantee(g meta.Grant) string {
	if g.Group != "" {
		return "group " + g.Group
	}
	return g.User
}

func (c *cli) grantList(ctx context.Context, args []string) int {
	const cmd = "pubpkg grant list"
	fl, configFile := c.flagSet(cmd, cmd+" [flags]")
	pkg := fl.String("package", "", "show only what applies to the package of this `name`")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(c.stderr, "%s: unexpected argument %q\n", cmd, fl.Arg(0))
		return 2
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()
	grants, err := t.manage.ListGrants(ctx, nil, *pkg)
	if err != nil {
		return c.failed(cmd, err)
	}
	if len(grants) == 0 {
		fmt.Fprintln(c.stderr, "No grants.")
		return 0
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPACKAGES\tWHO\tLEVEL\tGIVEN BY\tON")
	for _, g := range grants {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", g.ID, g.Pattern, grantee(g), g.Level, g.CreatedBy, formatTime(g.CreatedAt, "-"))
	}
	w.Flush()
	return 0
}

func (c *cli) grantRemove(ctx context.Context, args []string) int {
	t, id, code := c.oneID(ctx, "pubpkg grant remove", "grant", "pubpkg grant list", args)
	if t == nil {
		return code
	}
	defer t.store.Close()
	if err := t.manage.DeleteGrant(ctx, nil, id); err != nil {
		return c.failed("pubpkg grant remove", err)
	}
	fmt.Fprintf(c.stderr, "Removed grant %d.\n", id)
	return 0
}
