// Package docgen makes a version's API documentation on the server, by
// running "dart doc" on the published archive.
//
// The tools run on what people publish, so the package is treated as
// hostile: it is unpacked with the usual care, the tools get an environment
// that holds none of the server's secrets, git is turned off, and the file
// that lets dartdoc run commands is removed. This narrows what a package
// can do; it is not a sandbox. Whoever turns generation on should run the
// server in a container.
package docgen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/docs"
)

// TokenEnv is the variable through which the tools get their credential.
const TokenEnv = "PUBPKG_DOCS_TOKEN"

// Limits on what is unpacked for the tools.
const (
	maxFiles = 20_000
	maxBytes = 512 << 20
)

// ErrSkipped wraps the reason a version is not documented by choice, as
// opposed to a failure.
var ErrSkipped = errors.New("skipped")

func skipped(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrSkipped, fmt.Sprintf(format, a...))
}

// Job names a version and where its archive is.
type Job struct {
	Package, Version string
	// Uploader is who published the version. The tools read dependencies
	// as that person, so documentation cannot show what they may not see.
	Uploader string
	// Open returns the published archive.
	Open func(ctx context.Context) (io.ReadCloser, error)
}

// Generator documents versions one at a time.
type Generator struct {
	// Docs is where the result goes.
	Docs *docs.Service
	// Dart is the dart program. Flutter, if set, is the flutter program,
	// used for packages that need the Flutter SDK; without it they are
	// skipped.
	Dart, Flutter string
	// ServerURL is where the tools reach this server, and PublicURL the
	// address clients know it by, if that differs.
	ServerURL, PublicURL string
	// Credential returns a token with which the tools read from this
	// server as the job's uploader, and what to call when the job is over.
	Credential func(ctx context.Context, job Job) (token string, release func(), err error)
	// Hosts are other repositories packages may name as the source of a
	// dependency, such as the upstream.
	Hosts []string
	// Timeout bounds the work on one version.
	Timeout time.Duration
	// WorkDir holds the tools' home and cache, and each job's files while
	// it runs.
	WorkDir string
	Logger  *slog.Logger
	// Done, if set, is told how each job ended; err is nil on success.
	Done func(job Job, err error)

	queue chan Job
	setup sync.Once
	ready error
}

// Enqueue asks for a version to be documented soon. It does not wait; when
// too many are waiting already, the version is left out and that is logged.
func (g *Generator) Enqueue(job Job) {
	select {
	case g.queue <- job:
	default:
		g.Logger.Warn("too many versions wait to be documented; skipping one", "package", job.Package, "version", job.Version)
	}
}

// Init prepares the generator. Call it once, before Enqueue and Run.
func (g *Generator) Init() { g.queue = make(chan Job, 256) }

// Run works through what is enqueued until ctx is done.
func (g *Generator) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-g.queue:
			start := time.Now()
			err := g.Generate(ctx, job)
			switch {
			case ctx.Err() != nil:
				return
			case errors.Is(err, ErrSkipped):
				g.Logger.Info("documentation not generated", "package", job.Package, "version", job.Version, "reason", strings.TrimPrefix(err.Error(), ErrSkipped.Error()+": "))
			case err != nil:
				g.Logger.Warn("generating documentation failed", "package", job.Package, "version", job.Version, "error", err)
			default:
				g.Logger.Info("documentation generated", "package", job.Package, "version", job.Version, "took", time.Since(start).Round(time.Millisecond))
			}
			if g.Done != nil {
				g.Done(job, err)
			}
		}
	}
}

// environment is what the tools see: a home of their own, and nothing of
// the server's configuration.
func (g *Generator) environment(token, cache string) []string {
	home := filepath.Join(g.WorkDir, "home")
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"APPDATA=" + filepath.Join(home, "AppData"),
		"LOCALAPPDATA=" + filepath.Join(home, "AppData", "Local"),
		"USERPROFILE=" + home,
		// Each job has a cache of its own: what one uploader may read
		// must not be there for the next one's job to find.
		"PUB_CACHE=" + cache,
		"PUB_HOSTED_URL=" + g.ServerURL,
		TokenEnv + "=" + token,
		// No transport is allowed, so a dependency on a git repository
		// fails instead of making the server fetch it.
		"GIT_ALLOW_PROTOCOL=none",
		"GIT_TERMINAL_PROMPT=0",
		"CI=true",
		"FLUTTER_SUPPRESS_ANALYTICS=true",
		"DART_SUPPRESS_ANALYTICS=true",
		"NO_COLOR=1",
	}
	for _, name := range []string{"PATH", "TMPDIR", "TEMP", "TMP", "SystemRoot", "LANG"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// run runs one of the tools and returns the end of its output on failure.
func (g *Generator) run(ctx context.Context, env []string, dir, program string, args ...string) error {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = 5 * time.Second
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s %s: stopped after the time allowed", filepath.Base(program), strings.Join(args, " "))
		}
		return fmt.Errorf("%s %s: %v: %s", filepath.Base(program), strings.Join(args, " "), err, strings.Join(strings.Fields(out.String()), " "))
	}
	return nil
}

// prepare gives the tools their credential, once.
func (g *Generator) prepare(ctx context.Context) error {
	g.setup.Do(func() {
		if g.ready = os.MkdirAll(filepath.Join(g.WorkDir, "home"), 0o700); g.ready != nil {
			return
		}
		// This tells the tools which variable holds the token; the token
		// itself differs from job to job.
		env := g.environment("", filepath.Join(g.WorkDir, "home", "pub-cache"))
		for _, u := range g.own() {
			if g.ready = g.run(ctx, env, g.WorkDir, g.Dart, "pub", "token", "add", u, "--env-var", TokenEnv); g.ready != nil {
				return
			}
		}
	})
	return g.ready
}

// own lists the addresses of this server.
func (g *Generator) own() []string {
	out := []string{g.ServerURL}
	if g.PublicURL != "" && g.PublicURL != g.ServerURL {
		out = append(out, g.PublicURL)
	}
	return out
}

// Generate documents one version now.
func (g *Generator) Generate(ctx context.Context, job Job) error {
	if g.Docs.Has(ctx, job.Package, job.Version) {
		return skipped("it has documentation already")
	}
	ctx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()
	if err := g.prepare(ctx); err != nil {
		return fmt.Errorf("preparing the tools: %w", err)
	}
	work, err := os.MkdirTemp(g.WorkDir, "job-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	pkgDir, outDir := filepath.Join(work, "package"), filepath.Join(work, "out")
	token, release, err := g.Credential(ctx, job)
	if err != nil {
		return skipped("no credential for its uploader: %v", err)
	}
	defer release()
	env := g.environment(token, filepath.Join(work, "pub-cache"))

	archive, err := job.Open(ctx)
	if err != nil {
		return fmt.Errorf("opening the archive: %w", err)
	}
	err = unpack(archive, pkgDir)
	archive.Close()
	if err != nil {
		return fmt.Errorf("unpacking the archive: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(pkgDir, "pubspec.yaml"))
	if err != nil {
		return err
	}
	needsFlutter, err := g.inspect(raw)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(pkgDir, "lib")); err != nil {
		return skipped("the package has no lib directory")
	}

	dart, get := g.Dart, []string{g.Dart, "pub", "get"}
	if needsFlutter {
		if g.Flutter == "" {
			return skipped("the package needs the Flutter SDK, and docs.generate.flutter is not set")
		}
		// The dart that belongs to that Flutter SDK knows its libraries.
		flutter := g.Flutter
		if resolved, err := filepath.EvalSymlinks(flutter); err == nil {
			flutter = resolved
		}
		dart = filepath.Join(filepath.Dir(flutter), "dart")
		if runtime.GOOS == "windows" {
			dart += ".bat"
		}
		get = []string{g.Flutter, "pub", "get"}
	}
	if err := g.run(ctx, env, pkgDir, get[0], get[1:]...); err != nil {
		return err
	}
	if err := g.run(ctx, env, pkgDir, dart, "doc", "--output", outDir); err != nil {
		return err
	}

	// Hand the result over as the archive an upload would be.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(docs.Pack(outDir, pw)) }()
	_, err = g.Docs.Store(ctx, job.Package, job.Version, pr)
	pr.Close()
	return err
}

// inspect reads the pubspec for what generation depends on. It refuses
// dependencies that would make the tools fetch from somewhere other than
// this server.
func (g *Generator) inspect(raw []byte) (needsFlutter bool, err error) {
	var spec struct {
		Environment  map[string]any `yaml:"environment"`
		Dependencies map[string]any `yaml:"dependencies"`
		Dev          map[string]any `yaml:"dev_dependencies"`
		Overrides    map[string]any `yaml:"dependency_overrides"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		return false, skipped("its pubspec cannot be read: %v", err)
	}
	_, needsFlutter = spec.Environment["flutter"]
	allowed := map[string]bool{}
	for _, u := range append(g.own(), g.Hosts...) {
		allowed[strings.TrimRight(u, "/")] = true
	}
	for _, deps := range []map[string]any{spec.Dependencies, spec.Dev, spec.Overrides} {
		for name, v := range deps {
			source, ok := v.(map[string]any)
			if !ok {
				continue // a version constraint
			}
			if _, ok := source["git"]; ok {
				return false, skipped("%s comes from a git repository", name)
			}
			if _, ok := source["path"]; ok {
				return false, skipped("%s comes from a path", name)
			}
			if sdk, ok := source["sdk"]; ok && sdk == "flutter" {
				needsFlutter = true
			}
			if hosted, ok := source["hosted"]; ok {
				at := ""
				switch h := hosted.(type) {
				case string:
					at = h
				case map[string]any:
					at, _ = h["url"].(string)
				}
				if u, err := url.Parse(at); err != nil || u.Host == "" {
					continue // the old form, which names the package only
				}
				if !allowed[strings.TrimRight(at, "/")] {
					return false, skipped("%s comes from %s, which is not this server", name, at)
				}
			}
		}
	}
	return needsFlutter, nil
}

// unpack writes the files of a gzipped tar archive under dir. Only plain
// files are taken, none may leave dir, and dartdoc_options.yaml is left
// out: it can tell dartdoc to run programs.
func unpack(archive io.Reader, dir string) error {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var files int
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean("/" + strings.ReplaceAll(h.Name, `\`, "/"))[1:]
		if name == "" || strings.EqualFold(path.Base(name), "dartdoc_options.yaml") {
			continue
		}
		if files++; files > maxFiles {
			return fmt.Errorf("more than %d files", maxFiles)
		}
		if total += h.Size; h.Size < 0 || total > maxBytes {
			return fmt.Errorf("more than %d MiB unpacked", maxBytes>>20)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, h.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

// tail keeps the end of what is written to it.
type tail struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

const tailSize = 2000

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if extra := t.buf.Len() - tailSize; extra > 0 {
		t.buf.Next(extra)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
