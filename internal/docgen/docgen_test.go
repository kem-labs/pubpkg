package docgen

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/docs"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
)

// tool stands in for dart and flutter: it records how it was called and
// what it could see, and "doc" writes a page.
const tool = `#!/bin/sh
log="$FAKE_LOG"
[ -n "$log" ] || log="$HOME/../calls.log"
echo "$(basename "$0") $* [in $(basename "$PWD")]" >> "$log"
env >> "$log.env"
case "$1 $2" in
"pub get")
  [ -f fail-get ] && { echo "Because demo depends on nothing_here, version solving failed." >&2; exit 65; }
  ;;
"doc --output")
  [ -f slow ] && sleep 30
  [ -f dartdoc_options.yaml ] && echo "options present" >> "$log"
  mkdir -p "$3/demo" && echo "<html>docs</html>" > "$3/index.html" && echo "<html>lib</html>" > "$3/demo/index.html"
  ;;
esac
exit 0
`

type env struct {
	t    *testing.T
	gen  *Generator
	docs *docs.Service
	work string
	// issued lists whom credentials were made for; released counts those
	// given back.
	issued   []string
	released int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in tools are shell scripts")
	}
	blobs, err := blobfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, name := range []string{"dart", "flutter"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(tool), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{t: t, docs: &docs.Service{Blobs: blobs}, work: t.TempDir()}
	e.gen = &Generator{
		Docs: e.docs, Dart: filepath.Join(bin, "dart"),
		ServerURL: "http://127.0.0.1:4000", PublicURL: "https://pub.example.com",
		Credential: func(_ context.Context, job Job) (string, func(), error) {
			if job.Uploader == "gone@example.com" {
				return "", nil, errors.New("no such user")
			}
			e.issued = append(e.issued, job.Uploader)
			return "pubpkg_for_" + job.Uploader, func() { e.released++ }, nil
		},
		Hosts: []string{"https://pub.dev"}, Timeout: 20 * time.Second, WorkDir: e.work,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	e.gen.Init()
	return e
}

func (e *env) calls() string {
	raw, _ := os.ReadFile(filepath.Join(e.work, "calls.log"))
	return string(raw)
}

func job(pkg string, archive []byte) Job {
	return Job{Package: pkg, Version: "1.0.0", Uploader: "ada", Open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive)), nil
	}}
}

func pkg(pubspecExtra string, more ...archivetest.Entry) []byte {
	entries := []archivetest.Entry{
		{Name: "pubspec.yaml", Body: archivetest.Pubspec("demo", "1.0.0") + pubspecExtra},
		{Name: "lib/demo.dart", Body: "int answer() => 42;\n"},
	}
	return archivetest.Build(append(entries, more...)...)
}

func TestGenerate(t *testing.T) {
	e := newEnv(t)
	t.Setenv("PUBPKG_DATABASE_URL", "postgres://user:database-secret@db/pubpkg")
	t.Setenv("PUBPKG_STORAGE_S3_SECRET_ACCESS_KEY", "storage-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "cloud-secret")

	archive := pkg("dependencies:\n  path: ^1.9.0\n  other:\n    hosted: https://pub.example.com\n    version: ^1.0.0\n  third:\n    hosted:\n      url: https://pub.dev/\n    version: any\n",
		archivetest.Entry{Name: "dartdoc_options.yaml", Body: "dartdoc:\n  tools:\n    x:\n      command: [\"/bin/sh\", \"-c\", \"id\"]\n"},
		archivetest.Entry{Name: "example/dartdoc_options.yaml", Body: "dartdoc: {}\n"},
		archivetest.Entry{Name: "../../escape.txt", Body: "out"},
		archivetest.Entry{Name: "lib/link.dart", Typeflag: '2', Linkname: "/etc/passwd"},
	)
	if err := e.gen.Generate(t.Context(), job("demo", archive)); err != nil {
		t.Fatal(err)
	}
	m, err := e.docs.Manifest(t.Context(), "demo", "1.0.0")
	if err != nil || len(m.Files) != 2 {
		t.Fatalf("stored documentation: %+v, %v", m, err)
	}
	rc, _, err := e.docs.Open(t.Context(), "demo", "1.0.0", "index.html")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(rc)
	rc.Close()
	if string(page) != "<html>docs</html>\n" {
		t.Errorf("index.html = %q", page)
	}

	calls := e.calls()
	for _, want := range []string{
		"dart pub token add http://127.0.0.1:4000 --env-var PUBPKG_DOCS_TOKEN",
		"dart pub token add https://pub.example.com --env-var PUBPKG_DOCS_TOKEN",
		"dart pub get [in package]",
		"dart doc --output ",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("the tools were not called with %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "options present") {
		t.Error("dartdoc_options.yaml reached dartdoc: it can make dartdoc run programs")
	}

	// What the tools could see.
	raw, _ := os.ReadFile(filepath.Join(e.work, "calls.log.env"))
	seen := string(raw)
	for _, secret := range []string{"database-secret", "storage-secret", "cloud-secret", "PUBPKG_DATABASE_URL"} {
		if strings.Contains(seen, secret) {
			t.Errorf("the tools' environment holds %s", secret)
		}
	}
	for _, want := range []string{
		"PUB_HOSTED_URL=http://127.0.0.1:4000", "PUBPKG_DOCS_TOKEN=pubpkg_for_ada", "GIT_ALLOW_PROTOCOL=none",
		"HOME=" + filepath.Join(e.work, "home"), "PUB_CACHE=" + filepath.Join(e.work, "job-"),
	} {
		if !strings.Contains(seen, want) {
			t.Errorf("the tools' environment lacks %s", want)
		}
	}

	// Nothing of the job is left behind, and nothing left the work directory.
	left, _ := filepath.Glob(filepath.Join(e.work, "job-*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(e.work), "escape.txt")); err == nil {
		t.Error("an archive entry was written outside the work directory")
	}

	// A version that has documentation is left alone, and the tools are
	// given their credential only once.
	if err := e.gen.Generate(t.Context(), job("demo", archive)); !errors.Is(err, ErrSkipped) {
		t.Errorf("generating again: %v", err)
	}
	if err := e.gen.Generate(t.Context(), job("demo2", pkg(""))); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(e.calls(), "pub token add"); n != 2 {
		t.Errorf("the tools were told about the token %d times", n)
	}
	// Each job that ran had a credential of its uploader's, given back
	// afterwards, and a package cache of its own.
	if len(e.issued) != 2 || e.released != 2 {
		t.Errorf("credentials issued for %v, %d released", e.issued, e.released)
	}
	raw, _ = os.ReadFile(filepath.Join(e.work, "calls.log.env"))
	caches := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "PUB_CACHE=") && strings.Contains(line, "job-") {
			caches[line] = true
		}
	}
	if len(caches) != 2 {
		t.Errorf("two jobs used %d package caches; each must have its own", len(caches))
	}

	// Without a credential for the uploader nothing runs.
	gone := job("demo3", pkg(""))
	gone.Uploader = "gone@example.com"
	before := e.calls()
	if err := e.gen.Generate(t.Context(), gone); !errors.Is(err, ErrSkipped) || e.calls() != before {
		t.Errorf("a job whose uploader is gone: %v", err)
	}
}

func TestSkipped(t *testing.T) {
	for name, tc := range map[string]struct {
		pubspec string
		entries []archivetest.Entry
		want    string
	}{
		"git":          {pubspec: "dependencies:\n  x:\n    git: https://example.com/x.git\n", want: "x comes from a git repository"},
		"git in dev":   {pubspec: "dev_dependencies:\n  x:\n    git:\n      url: https://example.com/x.git\n", want: "git repository"},
		"path":         {pubspec: "dependency_overrides:\n  x:\n    path: ../x\n", want: "x comes from a path"},
		"other host":   {pubspec: "dependencies:\n  x:\n    hosted: http://169.254.169.254/latest\n    version: any\n", want: "which is not this server"},
		"other host 2": {pubspec: "dependencies:\n  x:\n    hosted:\n      name: x\n      url: https://evil.example\n", want: "which is not this server"},
		"flutter":      {pubspec: "dependencies:\n  flutter:\n    sdk: flutter\n", want: "needs the Flutter SDK"},
		"flutter env":  {pubspec: "environment:\n  flutter: \">=3.0.0\"\n", want: "needs the Flutter SDK"},
		"broken":       {pubspec: "dependencies: [\n", want: "pubspec cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			spec := archivetest.Pubspec("demo", "1.0.0")
			if strings.Contains(tc.pubspec, "environment:") {
				spec = "name: demo\nversion: 1.0.0\n"
			}
			archive := archivetest.Build(
				archivetest.Entry{Name: "pubspec.yaml", Body: spec + tc.pubspec},
				archivetest.Entry{Name: "lib/demo.dart", Body: "int answer() => 42;\n"},
			)
			err := e.gen.Generate(t.Context(), job("demo", archive))
			if !errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want skipped with %q", err, tc.want)
			}
			if strings.Contains(e.calls(), "pub get") || strings.Contains(e.calls(), " doc ") {
				t.Errorf("the tools ran anyway:\n%s", e.calls())
			}
			if e.docs.Has(t.Context(), "demo", "1.0.0") {
				t.Error("documentation was stored")
			}
		})
	}

	t.Run("no lib", func(t *testing.T) {
		e := newEnv(t)
		archive := archivetest.Build(archivetest.Entry{Name: "pubspec.yaml", Body: archivetest.Pubspec("demo", "1.0.0")})
		if err := e.gen.Generate(t.Context(), job("demo", archive)); !errors.Is(err, ErrSkipped) {
			t.Errorf("got %v", err)
		}
	})
}

func TestFlutterPackage(t *testing.T) {
	e := newEnv(t)
	e.gen.Flutter = filepath.Join(filepath.Dir(e.gen.Dart), "flutter")
	if err := e.gen.Generate(t.Context(), job("demo", pkg("dependencies:\n  flutter:\n    sdk: flutter\n"))); err != nil {
		t.Fatal(err)
	}
	if calls := e.calls(); !strings.Contains(calls, "flutter pub get [in package]") || !strings.Contains(calls, "dart doc --output") {
		t.Errorf("calls:\n%s", calls)
	}
}

func TestFailures(t *testing.T) {
	t.Run("pub get fails", func(t *testing.T) {
		e := newEnv(t)
		err := e.gen.Generate(t.Context(), job("demo", pkg("", archivetest.Entry{Name: "fail-get", Body: "x"})))
		if err == nil || errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), "version solving failed") {
			t.Errorf("got %v", err)
		}
		if e.docs.Has(t.Context(), "demo", "1.0.0") {
			t.Error("documentation was stored")
		}
	})
	t.Run("too slow", func(t *testing.T) {
		e := newEnv(t)
		e.gen.Timeout = 2 * time.Second
		start := time.Now()
		err := e.gen.Generate(t.Context(), job("demo", pkg("", archivetest.Entry{Name: "slow", Body: "x"})))
		if err == nil || !strings.Contains(err.Error(), "time allowed") || time.Since(start) > 15*time.Second {
			t.Errorf("got %v after %s", err, time.Since(start))
		}
	})
	t.Run("not an archive", func(t *testing.T) {
		e := newEnv(t)
		if err := e.gen.Generate(t.Context(), job("demo", []byte("not gzip"))); err == nil || errors.Is(err, ErrSkipped) {
			t.Errorf("got %v", err)
		}
	})
}

func TestRunWorksThroughTheQueue(t *testing.T) {
	e := newEnv(t)
	done := make(chan error, 2)
	e.gen.Done = func(_ Job, err error) { done <- err }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go e.gen.Run(ctx)
	e.gen.Enqueue(job("demo", pkg("")))
	e.gen.Enqueue(job("other", pkg("dependencies:\n  x:\n    path: ../x\n")))
	if err := <-done; err != nil {
		t.Errorf("first job: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrSkipped) {
		t.Errorf("second job: %v", err)
	}
	if !e.docs.Has(t.Context(), "demo", "1.0.0") {
		t.Error("the first job stored nothing")
	}
}
