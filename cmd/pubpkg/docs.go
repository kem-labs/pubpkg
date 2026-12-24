package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	docsvc "github.com/kem-labs/pubpkg/internal/docs"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/version"
)

const docsUsage = `Upload API documentation for a published version.

Usage:
  dart doc
  pubpkg docs upload --server https://pub.example.com [flags]

Run it in the package's directory after "dart doc" and after publishing the
version. It sends the contents of doc/api to the server, which serves them
at /documentation/PACKAGE/VERSION/ and links them from the package's page.

Unlike the other commands this one talks to the server over HTTP, so it runs
anywhere: on a developer's machine or in CI. It needs a token that may
publish the package, in the PUBPKG_TOKEN environment variable. In a CI job
set up for trusted publishing, the job's identity token works too.

Flags:
  --server URL       the server's address (or set PUBPKG_SERVER)
  --dir DIR          the directory "dart doc" wrote (default doc/api)
  --package NAME     default: the name in ./pubspec.yaml
  --version VERSION  default: the version in ./pubspec.yaml
  --token-env NAME   the environment variable holding the token
                     (default PUBPKG_TOKEN)
`

func (c *cli) docs(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(c.stdout, docsUsage)
		return 0
	}
	if args[0] != "upload" {
		fmt.Fprintf(c.stderr, "pubpkg docs: unknown command %q\n\n%s", args[0], docsUsage)
		return 2
	}
	const cmd = "pubpkg docs upload"
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	fl.Usage = func() { fmt.Fprint(c.stderr, docsUsage) }
	server := fl.String("server", "", "")
	dir := fl.String("dir", filepath.Join("doc", "api"), "")
	name := fl.String("package", "", "")
	ver := fl.String("version", "", "")
	tokenEnv := fl.String("token-env", "PUBPKG_TOKEN", "")
	if ok, code := parse(fl, args[1:]); !ok {
		return code
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(c.stderr, cmd+": "+format+"\n", a...)
		return 1
	}
	if fl.NArg() != 0 {
		fmt.Fprint(c.stderr, docsUsage)
		return 2
	}
	if *server == "" {
		*server, _ = c.lookupEnv("PUBPKG_SERVER")
	}
	base, err := url.Parse(strings.TrimRight(*server, "/"))
	if *server == "" || err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return fail("give the server's address with --server, such as https://pub.example.com")
	}
	token, _ := c.lookupEnv(*tokenEnv)
	if token == "" {
		return fail("the environment variable %s is empty; put a token that may publish the package in it", *tokenEnv)
	}
	if *name == "" || *ver == "" {
		raw, err := os.ReadFile("pubspec.yaml")
		if err != nil {
			return fail("there is no pubspec.yaml here; run this in the package's directory, or give --package and --version")
		}
		var spec struct{ Name, Version string }
		if err := yaml.Unmarshal(raw, &spec); err != nil {
			return fail("reading pubspec.yaml: %v", err)
		}
		if *name == "" {
			*name = spec.Name
		}
		if *ver == "" {
			*ver = spec.Version
		}
		if *name == "" || *ver == "" {
			return fail("pubspec.yaml has no name or no version; give --package and --version")
		}
	}
	if _, err := os.Stat(filepath.Join(*dir, "index.html")); err != nil {
		return fail(`%s has no index.html; run "dart doc" first, or point --dir at its output`, *dir)
	}

	// The archive is made while it is sent, so it is never held in memory.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(docsvc.Pack(*dir, pw)) }()
	target := base.String() + "/api/packages/" + url.PathEscape(*name) + "/versions/" + url.PathEscape(*ver) + "/documentation"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, pr)
	if err != nil {
		return fail("%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("User-Agent", "pubpkg/"+version.Version)
	client := &http.Client{
		Timeout: 30 * time.Minute,
		// A redirect would send the token wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return fail("sending the documentation: %v", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var body struct {
			Error struct{ Message string }
		}
		if json.Unmarshal(raw, &body) == nil && body.Error.Message != "" {
			return fail("the server refused the documentation: %s", body.Error.Message)
		}
		return fail("the server answered %s. Is %s a pubpkg server with documentation turned on?", res.Status, base)
	}
	var done struct {
		Files int
		Bytes int64
		URL   string
	}
	json.Unmarshal(raw, &done)
	fmt.Fprintf(c.stderr, "Uploaded the documentation of %s %s: %d files, %s.\n", *name, *ver, done.Files, humanSize(done.Bytes))
	fmt.Fprintln(c.stdout, done.URL)
	return 0
}
