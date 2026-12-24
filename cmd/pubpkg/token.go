package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/config"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
)

const onDatabase = `
These commands work on the database directly, so run them on the machine (or
in the container) where the server's data lives. They are safe to run while
the server is running, and what they change is recorded in the audit log as
done by "cli".
`

const tokenUsage = `Manage access tokens.

Usage:
  pubpkg token create --name NAME --owner EMAIL [--scope read|publish|admin]
                      [--packages PATTERN] [--expires 90d]
  pubpkg token list
  pubpkg token revoke ID

A token belongs to a user and can do no more than that user may. If --owner
names nobody yet, a user without a password is created: that is how to make a
token for a build server.
` + onDatabase

// admin is what the commands that change things work with.
type adminTools struct {
	store  *sqlstore.Store
	manage *manage.Service
	cfg    config.Config
}

// open opens the database named by the configuration and returns the
// service the server itself uses, so that the commands follow the same rules.
func (c *cli) open(ctx context.Context, configFile string) (*adminTools, bool) {
	cfg, ok := c.loadConfig(configFile)
	if !ok {
		return nil, false
	}
	store, err := openMeta(ctx, cfg)
	if err != nil {
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return nil, false
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &adminTools{store: store, cfg: cfg, manage: &manage.Service{
		Meta:             store,
		Access:           &access.Engine{Store: store, Policy: access.Policy{ReadMode: cfg.Auth.Read, CreateMode: cfg.Auth.CreatePackages}},
		Audit:            &audit.Recorder{Store: store, Logger: quiet},
		MaxTokenLifetime: cfg.Auth.MaxTokenLifetime,
	}}, true
}

// failed reports an error of a command and returns its exit code.
func (c *cli) failed(command string, err error) int {
	var me *manage.Error
	if errors.As(err, &me) {
		fmt.Fprintf(c.stderr, "%s: %s\n", command, me.Message)
		return 1
	}
	fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
	return 1
}

// subcommand runs the command named by args[0].
func (c *cli) subcommand(ctx context.Context, name, usage string, args []string, commands map[string]func(context.Context, []string) int) int {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return 2
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(c.stdout, usage)
		return 0
	}
	run, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(c.stderr, "pubpkg %s: unknown command %q\n\n%s", name, args[0], usage)
		return 2
	}
	return run(ctx, args[1:])
}

// readPassword reads a password from standard input: its first line.
func (c *cli) readPassword() (string, error) {
	if c.stdin == nil {
		return "", errors.New("no password was given on standard input")
	}
	line, err := bufio.NewReader(io.LimitReader(c.stdin, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("no password was given on standard input")
	}
	return line, nil
}

func (c *cli) token(ctx context.Context, args []string) int {
	return c.subcommand(ctx, "token", tokenUsage, args, map[string]func(context.Context, []string) int{
		"create": c.tokenCreate, "list": c.tokenList, "revoke": c.tokenRevoke,
	})
}

func (c *cli) tokenCreate(ctx context.Context, args []string) int {
	fl, configFile := c.flagSet("pubpkg token create", "pubpkg token create --name NAME --owner EMAIL [flags]")
	name := fl.String("name", "", "what the token is for, such as \"laptop\" or \"ci\" (required)")
	owner := fl.String("owner", "", "the `email` address of the user the token belongs to; recorded as the uploader of what it publishes (required)")
	scope := fl.String("scope", meta.ScopeRead, "what the token allows: \"read\" (install packages), \"publish\" (also upload them) or \"admin\" (also use the management API)")
	packages := fl.String("packages", "", "limit the token to packages matching this name or `pattern`, such as \"acme_*\"")
	expires := fl.String("expires", "", "how long the token stays valid, such as 90d, 12h or 30m (default: it never expires, unless the server sets a maximum)")
	if ok, code := parse(fl, args); !ok {
		return code
	}

	var problems []string
	if fl.NArg() > 0 {
		problems = append(problems, fmt.Sprintf("unexpected argument %q", fl.Arg(0)))
	}
	if strings.TrimSpace(*name) == "" {
		problems = append(problems, "--name is required")
	}
	if strings.TrimSpace(*owner) == "" {
		problems = append(problems, "--owner is required")
	}
	if !meta.ValidScope(*scope) {
		problems = append(problems, fmt.Sprintf("--scope must be %q, %q or %q", meta.ScopeRead, meta.ScopePublish, meta.ScopeAdmin))
	}
	lifetime, err := parseLifetime(*expires)
	if err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		fmt.Fprintf(c.stderr, "pubpkg token create: %s\n", strings.Join(problems, "; "))
		return 2
	}

	t, ok := c.open(ctx, *configFile)
	if !ok {
		return 1
	}
	defer t.store.Close()

	email := meta.NormalizeEmail(*owner)
	if _, err := t.store.GetUserByEmail(ctx, email); errors.Is(err, meta.ErrNotFound) {
		if _, err := t.manage.CreateUser(ctx, nil, manage.UserInput{Email: email}); err != nil {
			return c.failed("pubpkg token create", err)
		}
		fmt.Fprintf(c.stderr, "Created user %s, who has no password and can only use tokens.\n", email)
	} else if err != nil {
		return c.failed("pubpkg token create", err)
	}

	secret, created, err := t.manage.CreateToken(ctx, nil, manage.TokenInput{
		User: email, Name: *name, Scope: *scope, Packages: *packages, Lifetime: lifetime,
	})
	if err != nil {
		return c.failed("pubpkg token create", err)
	}

	// Explanations go to stderr and the secret alone to stdout, so that
	// "TOKEN=$(pubpkg token create ...)" captures exactly the token.
	publicURL := t.cfg.Server.PublicURL
	if publicURL == "" {
		publicURL = "<server URL>"
	}
	limit := ""
	if created.Packages != "" {
		limit = fmt.Sprintf(" Packages: %s.", created.Packages)
	}
	fmt.Fprintf(c.stderr, "Created token %d (%q) for %s. Scope: %s.%s Expires: %s.\n",
		created.ID, created.Name, created.Owner, created.Scope, limit, formatTime(created.ExpiresAt, "never"))
	fmt.Fprintf(c.stderr, "The token is shown only this once. Add it to a client with:\n  dart pub token add %s\n\n", publicURL)
	fmt.Fprintln(c.stdout, secret)
	return 0
}

// parseLifetime parses the --expires flag.
func parseLifetime(text string) (time.Duration, error) {
	d, err := manage.ParseLifetime(text)
	if err != nil {
		return 0, fmt.Errorf("--expires %q is not a valid lifetime (examples: 90d, 12h, 30m)", text)
	}
	return d, nil
}

func formatTime(t time.Time, zero string) string {
	if t.IsZero() {
		return zero
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// noArgs parses the flags of a command that takes no arguments and opens
// the database.
func (c *cli) noArgs(ctx context.Context, name string, args []string) (*adminTools, int) {
	fl, configFile := c.flagSet(name, name+" [flags]")
	if ok, code := parse(fl, args); !ok {
		return nil, code
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(c.stderr, "%s: unexpected argument %q\n", name, fl.Arg(0))
		return nil, 2
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return nil, 1
	}
	return t, 0
}

func (c *cli) tokenList(ctx context.Context, args []string) int {
	t, code := c.noArgs(ctx, "pubpkg token list", args)
	if t == nil {
		return code
	}
	defer t.store.Close()

	tokens, err := t.manage.ListTokens(ctx, nil, true)
	if err != nil {
		return c.failed("pubpkg token list", err)
	}
	if len(tokens) == 0 {
		fmt.Fprintln(c.stderr, `No tokens. Create one with "pubpkg token create".`)
		return 0
	}

	now := time.Now()
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tOWNER\tSCOPE\tPACKAGES\tSTATUS\tCREATED\tEXPIRES\tLAST USED")
	for _, t := range tokens {
		status := "active"
		switch {
		case !t.RevokedAt.IsZero():
			status = "revoked"
		case !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt):
			status = "expired"
		}
		packages := t.Packages
		if packages == "" {
			packages = "all"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Owner, t.Scope, packages, status,
			formatTime(t.CreatedAt, "-"), formatTime(t.ExpiresAt, "never"), formatTime(t.LastUsedAt, "never"))
	}
	w.Flush()
	return 0
}

// oneID parses the flags of a command that takes one numeric ID.
func (c *cli) oneID(ctx context.Context, name, what, see string, args []string) (*adminTools, int64, int) {
	fl, configFile := c.flagSet(name, name+" [flags] ID")
	if ok, code := parse(fl, args); !ok {
		return nil, 0, code
	}
	if fl.NArg() != 1 {
		fmt.Fprintf(c.stderr, "%s: give exactly one %s ID (see %q)\n", name, what, see)
		return nil, 0, 2
	}
	id, err := strconv.ParseInt(fl.Arg(0), 10, 64)
	if err != nil {
		fmt.Fprintf(c.stderr, "%s: %q is not a %s ID (see %q)\n", name, fl.Arg(0), what, see)
		return nil, 0, 2
	}
	t, ok := c.open(ctx, *configFile)
	if !ok {
		return nil, 0, 1
	}
	return t, id, 0
}

func (c *cli) tokenRevoke(ctx context.Context, args []string) int {
	t, id, code := c.oneID(ctx, "pubpkg token revoke", "token", "pubpkg token list", args)
	if t == nil {
		return code
	}
	defer t.store.Close()
	if err := t.manage.RevokeToken(ctx, nil, id); err != nil {
		return c.failed("pubpkg token revoke", err)
	}
	fmt.Fprintf(c.stderr, "Revoked token %d. It stops working immediately.\n", id)
	return 0
}
