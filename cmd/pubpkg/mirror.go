package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/config"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
)

const mirrorUsage = `Copy packages from the upstream repository into this server's cache.

Usage:
  pubpkg mirror [--lockfile pubspec.lock]... [--all-versions] [PACKAGE[@VERSION]]...

  pubpkg mirror --lockfile app/pubspec.lock    every package the lock file pins
  pubpkg mirror http path                      the latest stable version of each
  pubpkg mirror http@1.2.0 http@1.1.2          those versions
  pubpkg mirror --all-versions http            every version

What is copied is served without asking upstream again, which is how a server
with "upstream.offline: true" gets its packages. A lock file names every
package an application needs, at the versions it was tested with, so it is
the reliable way to copy what a build needs; packages named on the command
line are copied without their dependencies.

Packages hosted on this server are left alone. Every other name in a lock
file is asked of the upstream repository, so list the names of your own
packages in upstream.deny (for example "acme_*") if they must not be sent
there.

This command contacts the upstream repository even if upstream.offline is set.
` + onDatabase

// lockFile is the part of a pubspec.lock that says where packages come from.
type lockFile struct {
	Packages map[string]struct {
		Source      string    `yaml:"source"`
		Version     string    `yaml:"version"`
		Description yaml.Node `yaml:"description"`
	} `yaml:"packages"`
}

type lockDescription struct {
	Name   string `yaml:"name"`
	URL    string `yaml:"url"`
	SHA256 string `yaml:"sha256"`
}

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ", ") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// sameRepository reports whether a URL from a lock file names the upstream
// repository, or this server, which serves upstream's packages.
func sameRepository(raw string, cfg config.Config) bool {
	clean := func(u string) string { return strings.TrimRight(strings.ToLower(strings.TrimSpace(u)), "/") }
	u := clean(raw)
	if u == "" {
		return false
	}
	names := []string{clean(cfg.Upstream.URL)}
	if names[0] == "https://pub.dev" {
		// The address pub.dev had before, which old lock files still have.
		names = append(names, "https://pub.dartlang.org")
	}
	if cfg.Server.PublicURL != "" {
		names = append(names, clean(cfg.Server.PublicURL))
	}
	for _, n := range names {
		if u == n {
			return true
		}
	}
	return false
}

func (c *cli) mirror(ctx context.Context, args []string) int {
	fl, configFile := c.flagSet("pubpkg mirror", "pubpkg mirror [--lockfile FILE]... [--all-versions] [PACKAGE[@VERSION]]...")
	var lockFiles stringList
	fl.Var(&lockFiles, "lockfile", "copy every hosted package a pubspec.lock `file` pins; may be given more than once")
	all := fl.Bool("all-versions", false, "copy every version of the packages named, not only the latest")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() == 0 && len(lockFiles) == 0 {
		fmt.Fprint(c.stderr, mirrorUsage)
		return 2
	}
	cfg, ok := c.loadConfig(*configFile)
	if !ok {
		return 2
	}

	// What to copy: package → versions. No versions means the latest, or
	// all of them.
	wants := map[string]*upstream.Want{}
	want := func(name string) *upstream.Want {
		if wants[name] == nil {
			wants[name] = &upstream.Want{Name: name}
		}
		return wants[name]
	}
	sums := map[string]string{} // "name version" → checksum from a lock file
	named := map[string]bool{}  // packages asked for on the command line
	for _, arg := range fl.Args() {
		name, version, pinned := strings.Cut(arg, "@")
		if !upstream.ValidName(name) || (pinned && version == "") {
			fmt.Fprintf(c.stderr, "pubpkg mirror: %q is not a package name, or a name and a version as in http@1.2.0\n", arg)
			return 2
		}
		named[name] = true
		w := want(name)
		if pinned {
			w.Versions = append(w.Versions, version)
		} else {
			w.All = w.All || *all
		}
	}
	skipped := 0
	for _, path := range lockFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(c.stderr, "pubpkg mirror: %v\n", err)
			return 1
		}
		var lock lockFile
		if err := yaml.Unmarshal(data, &lock); err != nil || lock.Packages == nil {
			fmt.Fprintf(c.stderr, "pubpkg mirror: %s is not a pubspec.lock file\n", path)
			return 1
		}
		for name, p := range lock.Packages {
			var d lockDescription
			if p.Source != "hosted" || p.Description.Decode(&d) != nil || p.Version == "" || !upstream.ValidName(name) {
				continue // from git, a path or an SDK
			}
			if !sameRepository(d.URL, cfg) {
				skipped++
				continue
			}
			w := want(name)
			w.Versions = append(w.Versions, p.Version)
			sums[name+" "+p.Version] = strings.ToLower(d.SHA256)
		}
	}

	store, err := openMeta(ctx, cfg)
	if err != nil {
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return 1
	}
	defer store.Close()
	blobs, err := openBlobs(cfg)
	if err != nil {
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return 1
	}
	// The reasons for failures are reported per archive below.
	logger := slog.New(slog.NewTextHandler(c.stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	proxy := newUpstream(cfg, store, blobs, logger)
	proxy.Offline = false

	names := make([]string, 0, len(wants))
	for name := range wants {
		names = append(names, name)
	}
	sort.Strings(names)

	var copied, failed, hosted, blocked int
	var bytes int64
	for _, name := range names {
		if ctx.Err() != nil {
			fmt.Fprintln(c.stderr, "pubpkg mirror: interrupted")
			return 1
		}
		// A package hosted here is never served from upstream.
		if _, err := store.GetPackage(ctx, name); err == nil {
			hosted++
			continue
		} else if !errors.Is(err, meta.ErrNotFound) {
			fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
			return 1
		}
		w := *wants[name]
		sort.Strings(w.Versions)
		w.Versions = compact(w.Versions)
		err := proxy.Mirror(ctx, w, func(a upstream.Copied) {
			if a.Err == nil {
				if sum := sums[a.Name+" "+a.Version]; sum != "" {
					if rc, got, err := proxy.OpenArchive(ctx, a.Name, a.Version); err == nil {
						rc.Close()
						if got.SHA256 != sum {
							a.Err = fmt.Errorf("the archive's SHA-256 is %s, and the lock file has %s", got.SHA256, sum)
						}
					}
				}
			}
			if a.Err != nil {
				failed++
				fmt.Fprintf(c.stdout, "%s %s: FAILED: %s\n", a.Name, a.Version, reason(a.Err))
				return
			}
			copied++
			bytes += a.Size
			fmt.Fprintf(c.stdout, "%s %s\n", a.Name, a.Version)
		})
		switch {
		case err == nil:
		case errors.Is(err, upstream.ErrBlocked) && !named[name]:
			// A lock file also lists the team's own packages; the
			// settings say that these are not upstream's.
			blocked++
		default:
			failed++
			fmt.Fprintf(c.stdout, "%s: FAILED: %s\n", name, reason(err))
		}
	}

	fmt.Fprintf(c.stdout, "\n%d %s of %d %s in the cache (%s).", copied, plural(copied, "archive", "archives"),
		len(names)-hosted-blocked, plural(len(names)-hosted-blocked, "package", "packages"), humanSize(bytes))
	if blocked > 0 {
		fmt.Fprintf(c.stdout, " %d %s not asked for because of upstream.allow and upstream.deny.", blocked, plural(blocked, "was", "were"))
	}
	if hosted > 0 {
		fmt.Fprintf(c.stdout, " %d %s hosted on this server and left alone.", hosted, plural(hosted, "is", "are"))
	}
	if skipped > 0 {
		fmt.Fprintf(c.stdout, " %d %s from another repository and skipped.", skipped, plural(skipped, "comes", "come"))
	}
	fmt.Fprintln(c.stdout)
	if cfg.Upstream.Mode != "proxy" {
		fmt.Fprintf(c.stderr, "Note: upstream.mode is %q, so the server does not serve these until it is set to proxy.\n", cfg.Upstream.Mode)
	}
	if failed > 0 {
		fmt.Fprintf(c.stderr, "pubpkg mirror: %d could not be copied\n", failed)
		return 1
	}
	return 0
}

// humanSize writes a number of bytes for a person.
func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func compact(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// reason is an error of the proxy for a person.
func reason(err error) string {
	switch {
	case errors.Is(err, upstream.ErrNotFound):
		return "the upstream repository has no such package"
	case errors.Is(err, upstream.ErrBlocked):
		return "upstream.allow and upstream.deny do not let it be fetched"
	}
	return strings.TrimPrefix(err.Error(), upstream.ErrUnavailable.Error()+": ")
}
