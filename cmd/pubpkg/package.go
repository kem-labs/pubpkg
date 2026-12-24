package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/registry"
)

const packageUsage = `Retract, discontinue and delete packages.

Usage:
  pubpkg package retract [--undo] NAME VERSION
      Mark a version as retracted: it stays downloadable, but "dart pub get"
      no longer chooses it and warns those who use it. --undo takes it back.
  pubpkg package discontinue [--undo] [--replaced-by OTHER] NAME
      Mark a package as no longer maintained, optionally naming the package
      to use instead. --undo takes it back.
  pubpkg package delete --yes NAME [VERSION]
      Delete a version, or a whole package, for good. Builds that depend on
      it stop working, and a deleted version number can never be published
      again. Prefer retracting unless the contents themselves must go.
` + onDatabase

func (c *cli) pkg(ctx context.Context, args []string) int {
	return c.subcommand(ctx, "package", packageUsage, args, map[string]func(context.Context, []string) int{
		"retract": c.packageRetract, "discontinue": c.packageDiscontinue, "delete": c.packageDelete,
	})
}

// openFull is open for the commands that change packages: they also need
// blob storage, the search index and the webhooks. done must be called when
// the command has finished; it waits for the webhooks to be told.
func (c *cli) openFull(ctx context.Context, configFile string) (t *adminTools, done func(), ok bool) {
	t, ok = c.open(ctx, configFile)
	if !ok {
		return nil, nil, false
	}
	blobs, err := openBlobs(t.cfg)
	if err != nil {
		t.store.Close()
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return nil, nil, false
	}
	logger := slog.New(slog.NewTextHandler(c.stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	reg := &registry.Service{Meta: t.store, Blobs: blobs, Logger: logger}
	index := &catalog.Catalog{Meta: t.store, Blobs: blobs, Registry: reg, Access: t.manage.Access, Limits: archive.DefaultLimits, Logger: logger}
	hooks := newDispatcher(t.cfg, logger)
	hooks.Start()
	t.manage.Blobs, t.manage.Reindex, t.manage.Events, t.manage.Logger = blobs, index.Index, hooks, logger
	return t, func() {
		hooks.Close(30 * time.Second)
		t.store.Close()
	}, true
}

func (c *cli) packageRetract(ctx context.Context, args []string) int {
	const cmd = "pubpkg package retract"
	fl, configFile := c.flagSet(cmd, cmd+" [flags] NAME VERSION")
	undo := fl.Bool("undo", false, "take the retraction back")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() != 2 {
		fmt.Fprintf(c.stderr, "Usage: %s [--undo] NAME VERSION\n", cmd)
		return 2
	}
	t, done, ok := c.openFull(ctx, *configFile)
	if !ok {
		return 1
	}
	defer done()
	name, version := fl.Arg(0), fl.Arg(1)
	if err := t.manage.SetRetracted(ctx, nil, name, version, !*undo); err != nil {
		return c.failed(cmd, err)
	}
	if *undo {
		fmt.Fprintf(c.stderr, "%s %s is no longer retracted.\n", name, version)
	} else {
		fmt.Fprintf(c.stderr, "Retracted %s %s. It can still be downloaded by those who already depend on it.\n", name, version)
	}
	return 0
}

func (c *cli) packageDiscontinue(ctx context.Context, args []string) int {
	const cmd = "pubpkg package discontinue"
	fl, configFile := c.flagSet(cmd, cmd+" [flags] NAME")
	undo := fl.Bool("undo", false, "mark the package as maintained again")
	replacedBy := fl.String("replaced-by", "", "the `package` to use instead")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() != 1 || (*undo && *replacedBy != "") {
		fmt.Fprintf(c.stderr, "Usage: %s [--replaced-by OTHER | --undo] NAME\n", cmd)
		return 2
	}
	t, done, ok := c.openFull(ctx, *configFile)
	if !ok {
		return 1
	}
	defer done()
	name := fl.Arg(0)
	if err := t.manage.SetDiscontinued(ctx, nil, name, !*undo, *replacedBy); err != nil {
		return c.failed(cmd, err)
	}
	switch {
	case *undo:
		fmt.Fprintf(c.stderr, "%s is no longer marked as discontinued.\n", name)
	case *replacedBy != "":
		fmt.Fprintf(c.stderr, "Marked %s as discontinued, replaced by %s.\n", name, *replacedBy)
	default:
		fmt.Fprintf(c.stderr, "Marked %s as discontinued.\n", name)
	}
	return 0
}

func (c *cli) packageDelete(ctx context.Context, args []string) int {
	const cmd = "pubpkg package delete"
	fl, configFile := c.flagSet(cmd, cmd+" --yes NAME [VERSION]")
	yes := fl.Bool("yes", false, "confirm: deleting cannot be undone")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() < 1 || fl.NArg() > 2 {
		fmt.Fprintf(c.stderr, "Usage: %s --yes NAME [VERSION]\n", cmd)
		return 2
	}
	name := fl.Arg(0)
	if !*yes {
		what := "package " + name + " and all its versions"
		if fl.NArg() == 2 {
			what = name + " " + fl.Arg(1)
		}
		fmt.Fprintf(c.stderr, "%s: this would delete %s for good. Nothing was deleted; add --yes to do it.\n", cmd, what)
		return 2
	}
	t, done, ok := c.openFull(ctx, *configFile)
	if !ok {
		return 1
	}
	defer done()
	if fl.NArg() == 2 {
		gone, err := t.manage.DeleteVersion(ctx, nil, name, fl.Arg(1))
		if err != nil {
			return c.failed(cmd, err)
		}
		if gone {
			fmt.Fprintf(c.stderr, "Deleted %s %s. It was the only version, so the package is gone too.\n", name, fl.Arg(1))
		} else {
			fmt.Fprintf(c.stderr, "Deleted %s %s. That version number cannot be published again.\n", name, fl.Arg(1))
		}
		return 0
	}
	n, err := t.manage.DeletePackage(ctx, nil, name)
	if err != nil {
		return c.failed(cmd, err)
	}
	fmt.Fprintf(c.stderr, "Deleted package %s with %d version(s).\n", name, n)
	return 0
}
