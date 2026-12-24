//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
)

// The output of the real "dart doc" is uploaded with "pubpkg docs upload"
// and served by the server.
func TestDocumentationUpload(t *testing.T) {
	s := startServer(t, nil)
	dev := newClient(t)
	publish := s.token("publish")
	dev.addToken(s.url, publish)
	dir := dev.writePackage("e2e_docs", "1.0.0", s.url, map[string]string{
		"lib/src/greeter.dart": "/// Says hello to people.\nclass Greeter {\n  /// Returns a greeting for [name].\n  String greet(String name) => 'Hello, $name';\n}\n",
	})
	lib := filepath.Join(dir, "lib", "e2e_docs.dart")
	src, err := os.ReadFile(lib)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, append([]byte("export 'src/greeter.dart';\n"), src...), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := dev.publish(dir); code != 0 {
		t.Fatalf("publish: %d\n%s", code, out)
	}
	if out, code := dev.dart(dir, "", "doc"); code != 0 {
		t.Fatalf("dart doc: exit %d\n%s", code, out)
	}

	upload := func(token string, args ...string) (string, string, int) {
		cmd := exec.Command(binary, append([]string{"docs", "upload", "--server", s.url}, args...)...)
		cmd.Dir = dir
		cmd.Env = []string{"PUBPKG_TOKEN=" + token}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(stdout.String()), stderr.String(), code
	}

	// Someone who may not publish the package may not document it.
	if _, stderr, code := upload(s.tokenFor("other@example.com", "publish")); code == 0 || !strings.Contains(stderr, "may not publish") {
		t.Errorf("upload by a stranger: exit %d: %s", code, stderr)
	}
	if _, stderr, code := upload(publish, "--dir", "lib"); code == 0 || !strings.Contains(stderr, "dart doc") {
		t.Errorf("upload of a directory that is not documentation: exit %d: %s", code, stderr)
	}

	address, stderr, code := upload(publish)
	if code != 0 {
		t.Fatalf("pubpkg docs upload: exit %d: %s", code, stderr)
	}
	if address != s.url+"/documentation/e2e_docs/1.0.0/" || !strings.Contains(stderr, "Uploaded the documentation of e2e_docs 1.0.0") {
		t.Errorf("upload printed %q and %q", address, stderr)
	}

	read := s.token("read")
	for path, want := range map[string]string{
		"":                            "e2e_docs",
		"e2e_docs/Greeter-class.html": "Says hello to people.",
		"e2e_docs/Greeter/greet.html": "Returns a greeting for",
		"index.json":                  "Greeter",
		"static-assets/styles.css":    "",
		"static-assets/docs.dart.js":  "",
	} {
		code, body := fetch(t, "GET", address+path, read)
		if code != 200 || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d, and the page does not contain %q", path, code, want)
		}
	}
	if code, body := fetch(t, "GET", s.url+"/documentation/e2e_docs/latest/", read); code != 200 || !strings.Contains(body, "e2e_docs") {
		t.Errorf("latest: %d", code)
	}
	// A new upload replaces the old one, and deleting the version removes it.
	if _, stderr, code := upload(publish); code != 0 {
		t.Fatalf("uploading again: exit %d: %s", code, stderr)
	}
	s.cli("", "package", "delete", "--yes", "e2e_docs")
	if code, _ := fetch(t, "GET", address, read); code != 404 {
		t.Errorf("after deleting the package its documentation answers %d", code)
	}
}

// "pubpkg login" checks a token with the server and hands it to the real
// dart client, which can then publish and install.
func TestLoginHelper(t *testing.T) {
	s := startServer(t, nil)
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	login := func(c *client, token string, args ...string) (string, int) {
		cmd := exec.Command(binary, append([]string{"login", "--server", s.url, "--dart", dartPath}, args...)...)
		cmd.Env = c.env
		cmd.Stdin = strings.NewReader(token + "\n")
		out, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); ok {
			return string(out), exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}

	token := s.tokenFor("dev@example.com", "publish")
	dev := newClient(t)
	out, code := login(dev, token, "--token-stdin")
	if code != 0 || !strings.Contains(out, "as dev@example.com") {
		t.Fatalf("pubpkg login: exit %d\n%s", code, out)
	}
	if strings.Contains(out, token) {
		t.Error("the token was printed")
	}
	// The client was never given the token any other way.
	dev.mustPublish("e2e_login", "1.0.0", s.url)
	if got := dev.resolved(dev.writeApp("e2e_login", "^1.0.0", s.url)); got != "1.0.0" {
		t.Errorf("installed %s after pubpkg login", got)
	}

	// A wrong token is caught here, and nothing is stored.
	fresh := newClient(t)
	bad := "pubpkg_" + strings.Repeat("0", 64)
	if out, code := login(fresh, bad, "--token-stdin"); code == 0 || !strings.Contains(out, "does not accept that token") {
		t.Errorf("pubpkg login with a wrong token: exit %d\n%s", code, out)
	}
	if out, _ := fresh.dart("", "", "pub", "token", "list"); strings.Contains(out, s.url) {
		t.Errorf("a refused token was stored:\n%s", out)
	}
	// Something that is not a pubpkg server.
	cmd := exec.Command(binary, "login", "--server", s.url+"/packages", "--dart", dartPath, "--token-stdin")
	cmd.Env, cmd.Stdin = fresh.env, strings.NewReader(token+"\n")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Is it a pubpkg server") {
		t.Errorf("pubpkg login against the wrong address: %v\n%s", err, out)
	}
}

// "pubpkg login" without a token: the command shows a code, a person
// approves it in a browser, and the dart client ends up signed in.
func TestLoginDeviceFlow(t *testing.T) {
	s := startServer(t, nil)
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	const email, pw = "dev@example.com", "correct horse battery"
	create := exec.Command(binary, "user", "create", "--email", email, "--password-stdin")
	create.Env, create.Stdin = s.env, strings.NewReader(pw+"\n")
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("creating the user: %v\n%s", err, out)
	}

	// The person's browser, signed in.
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	page := func(res *http.Response, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s %s: %d\n%s", res.Request.Method, res.Request.URL, res.StatusCode, raw)
		}
		return string(raw)
	}
	field := func(body, name string) string {
		t.Helper()
		m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no %q field in:\n%s", name, body)
		}
		return m[1]
	}
	login := page(browser.Get(s.url + "/login"))
	page(browser.PostForm(s.url+"/login", url.Values{"email": {email}, "password": {pw}, "login_token": {field(login, "login_token")}}))

	run := func(c *client, decision string) (string, error) {
		t.Helper()
		cmd := exec.Command(binary, "login", "--server", s.url, "--dart", dartPath, "--no-browser")
		cmd.Env = c.env
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Read what the command prints until it shows its code.
		var out strings.Builder
		var code string
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
			out.WriteString(lines.Text() + "\n")
			if m := regexp.MustCompile(`Your code is ([A-Z]{4}-[A-Z]{4})`).FindStringSubmatch(lines.Text()); m != nil {
				code = m[1]
			}
			if strings.HasPrefix(lines.Text(), "Waiting") {
				break
			}
		}
		if code == "" {
			cmd.Process.Kill()
			t.Fatalf("pubpkg login showed no code:\n%s", out.String())
		}
		approval := page(browser.Get(s.url + "/device?code=" + code))
		page(browser.PostForm(s.url+"/device", url.Values{
			"csrf": {field(approval, "csrf")}, "code": {code}, "decision": {decision}, "scope": {"publish"},
		}))
		for lines.Scan() {
			out.WriteString(lines.Text() + "\n")
		}
		return out.String(), cmd.Wait()
	}

	dev := newClient(t)
	out, err := run(dev, "approve")
	if err != nil || !strings.Contains(out, "Signed in to "+s.url+" as "+email) {
		t.Fatalf("pubpkg login: %v\n%s", err, out)
	}
	if strings.Contains(out, "pubpkg_") {
		t.Errorf("the command printed a secret:\n%s", out)
	}
	// The dart client has the token: it can publish and install.
	dev.mustPublish("e2e_device", "1.0.0", s.url)
	if got := dev.resolved(dev.writeApp("e2e_device", "^1.0.0", s.url)); got != "1.0.0" {
		t.Errorf("installed %s after pubpkg login", got)
	}

	// Denied in the browser: the command says so and stores nothing.
	other := newClient(t)
	out, err = run(other, "deny")
	if err == nil || !strings.Contains(out, "denied in the browser") {
		t.Errorf("pubpkg login after a denial: %v\n%s", err, out)
	}
	if list, _ := other.dart("", "", "pub", "token", "list"); strings.Contains(list, s.url) {
		t.Errorf("a token was stored after a denial:\n%s", list)
	}
}

// With docs.generate on, the server documents what is published, using the
// real dart: here a package that depends on another private package, which
// the tools can only fetch with the credential the server gives them.
func TestDocumentationGeneratedOnTheServer(t *testing.T) {
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	s := startServer(t, map[string]string{
		"DOCS_GENERATE_ENABLED": "true", "DOCS_GENERATE_DART": dartPath,
	})
	dev := newClient(t)
	token := s.token("publish")
	dev.addToken(s.url, token)

	base := dev.writePackage("e2e_gen_base", "1.0.0", s.url, map[string]string{
		"lib/e2e_gen_base.dart": "/// The base of things.\nclass Base {\n  /// What it is called.\n  String get name => 'base';\n}\n",
	})
	if out, code := dev.publish(base); code != 0 {
		t.Fatalf("publishing: exit %d\n%s", code, out)
	}
	// It names the dependency's server, as a private package must, and
	// carries a file that would make dartdoc run a program.
	marker := filepath.Join(t.TempDir(), "ran")
	top := dev.writePackage("e2e_gen_top", "1.0.0", s.url, map[string]string{
		"lib/e2e_gen_top.dart": "import 'package:e2e_gen_base/e2e_gen_base.dart';\n\n/// Builds on [Base].\n///\n/// {@tool mark}\n/// {@end-tool}\nclass Top extends Base {\n  /// Says hello.\n  String hello() => 'hello from $name';\n}\n",
		"dartdoc_options.yaml": "dartdoc:\n  tools:\n    mark:\n      command: [\"/usr/bin/touch\", \"" + marker + "\"]\n      description: \"Leaves a mark.\"\n",
	})
	spec, err := os.ReadFile(filepath.Join(top, "pubspec.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec = append(spec, []byte("dependencies:\n  e2e_gen_base:\n    hosted: "+s.url+"\n    version: ^1.0.0\n")...)
	if err := os.WriteFile(filepath.Join(top, "pubspec.yaml"), spec, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := dev.publish(top); code != 0 {
		t.Fatalf("publishing: exit %d\n%s", code, out)
	}

	get := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", s.url+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	for _, name := range []string{"e2e_gen_base", "e2e_gen_top"} {
		deadline := time.Now().Add(4 * time.Minute)
		for {
			code, _ := get("/documentation/" + name + "/1.0.0/index.html")
			if code == 200 {
				break
			}
			if time.Now().After(deadline) {
				var lines []string
				for _, line := range strings.Split(s.logs.String(), "\n") {
					if !strings.Contains(line, `"msg":"request"`) {
						lines = append(lines, line)
					}
				}
				t.Fatalf("no documentation for %s after four minutes (last status %d)\n%s", name, code, strings.Join(lines, "\n"))
			}
			time.Sleep(time.Second)
		}
	}
	code, page := get("/documentation/e2e_gen_top/1.0.0/e2e_gen_top/Top-class.html")
	if code != 200 || !strings.Contains(page, "Says hello") || !strings.Contains(page, "Builds on") {
		t.Errorf("the page of the class: %d\n%.600s", code, page)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the package made dartdoc run a program on the server")
	}
	if logs := s.logs.String(); !strings.Contains(logs, "documentation generated") || strings.Contains(logs, "generating documentation failed") {
		t.Errorf("the server's log:\n%s", logs)
	}
}

// Generation reads dependencies as the uploader. Someone who may not read a
// package cannot get its API documented by publishing a package that
// depends on it and re-exports it.
func TestGeneratedDocumentationCannotShowWhatTheUploaderMayNotRead(t *testing.T) {
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	s := startServer(t, map[string]string{
		"DOCS_GENERATE_ENABLED": "true", "DOCS_GENERATE_DART": dartPath, "AUTH_READ": "restricted",
	})
	adaToken, bobToken := s.tokenFor("ada@example.com", "publish"), s.tokenFor("bob@example.com", "publish")
	ada, bob := newClient(t), newClient(t)
	ada.addToken(s.url, adaToken)
	bob.addToken(s.url, bobToken)

	secret := ada.writePackage("e2e_secret", "1.0.0", s.url, map[string]string{
		"lib/e2e_secret.dart": "/// Not for everyone.\nclass Hidden {\n  /// The thing nobody else should learn.\n  String formula() => 'x';\n}\n",
	})
	if out, code := ada.publish(secret); code != 0 {
		t.Fatalf("publishing: exit %d\n%s", code, out)
	}
	// Bob cannot resolve the dependency himself, so the archive is made by
	// hand, as an attacker would.
	leak := archivetest.Build(
		archivetest.Entry{Name: "pubspec.yaml", Body: "name: e2e_leak\nversion: 1.0.0\ndescription: Shows what it should not.\nenvironment:\n  sdk: ^3.0.0\ndependencies:\n  e2e_secret: any\n"},
		archivetest.Entry{Name: "README.md", Body: "# e2e_leak\n"},
		archivetest.Entry{Name: "CHANGELOG.md", Body: "## 1.0.0\n\n- Release.\n"},
		archivetest.Entry{Name: "LICENSE", Body: "Test license.\n"},
		archivetest.Entry{Name: "lib/e2e_leak.dart", Body: "export 'package:e2e_secret/e2e_secret.dart';\n"},
	)
	if status, body := upload(t, s.url, bobToken, leak); status != 200 {
		t.Fatalf("publishing the leaking package: %d %s", status, body)
	}

	get := func(path, token string) int {
		req, _ := http.NewRequest("GET", s.url+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// Ada's own package is documented; wait for that, and for the work on
	// Bob's to have ended one way or the other.
	deadline := time.Now().Add(4 * time.Minute)
	for get("/documentation/e2e_secret/1.0.0/index.html", adaToken) != 200 || !strings.Contains(s.logs.String(), `"package":"e2e_leak","version":"1.0.0","error"`) {
		if time.Now().After(deadline) {
			t.Fatalf("generation did not finish:\n%s", withoutRequests(s.logs.String()))
		}
		time.Sleep(time.Second)
	}
	if code := get("/documentation/e2e_leak/1.0.0/index.html", bobToken); code != 404 {
		t.Errorf("the leaking package has documentation: %d", code)
	}
	if code := get("/documentation/e2e_secret/1.0.0/index.html", bobToken); code != 403 && code != 404 {
		t.Errorf("bob reads the secret package's documentation: %d", code)
	}
}

func withoutRequests(logs string) string {
	var lines []string
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, `"msg":"request"`) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// upload publishes an archive without the dart client, by the three steps
// of the protocol, and returns the status and body of the last.
func upload(t *testing.T, server, token string, archive []byte) (int, string) {
	t.Helper()
	do := func(method, target string, body io.Reader, contentType string) (*http.Response, []byte) {
		req, err := http.NewRequest(method, target, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res, raw
	}
	res, raw := do("GET", server+"/api/packages/versions/new", nil, "")
	var start struct{ URL string }
	if res.StatusCode != 200 || json.Unmarshal(raw, &start) != nil {
		t.Fatalf("starting an upload: %d %s", res.StatusCode, raw)
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, _ := mw.CreateFormFile("file", "package.tar.gz")
	part.Write(archive)
	mw.Close()
	res, raw = do("POST", start.URL, &form, mw.FormDataContentType())
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("uploading: %d %s", res.StatusCode, raw)
	}
	res, raw = do("GET", res.Header.Get("Location"), nil, "")
	return res.StatusCode, string(raw)
}

// A package that needs the Flutter SDK is documented with the real flutter
// and the dart that belongs to it. Its dependencies come from pub.dev
// through this server.
func TestFlutterPackageDocumentedOnTheServer(t *testing.T) {
	flutterPath, err := exec.LookPath("flutter")
	if err != nil {
		t.Skip("flutter is not on the PATH")
	}
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	s := startServer(t, map[string]string{
		"DOCS_GENERATE_ENABLED": "true", "DOCS_GENERATE_DART": dartPath, "DOCS_GENERATE_FLUTTER": flutterPath,
		"UPSTREAM_MODE": "proxy",
	})
	token := s.token("publish")
	widget := archivetest.Build(
		archivetest.Entry{Name: "pubspec.yaml", Body: "name: e2e_gen_widget\nversion: 1.0.0\ndescription: A widget.\nenvironment:\n  sdk: ^3.0.0\n  flutter: \">=3.0.0\"\ndependencies:\n  flutter:\n    sdk: flutter\n"},
		archivetest.Entry{Name: "README.md", Body: "# e2e_gen_widget\n"},
		archivetest.Entry{Name: "CHANGELOG.md", Body: "## 1.0.0\n\n- Release.\n"},
		archivetest.Entry{Name: "LICENSE", Body: "Test license.\n"},
		archivetest.Entry{Name: "lib/e2e_gen_widget.dart", Body: "import 'package:flutter/widgets.dart';\n\n/// Shows a friendly word.\nclass Hello extends StatelessWidget {\n  /// Makes one.\n  const Hello({super.key});\n\n  @override\n  Widget build(BuildContext context) => const Text('hello', textDirection: TextDirection.ltr);\n}\n"},
	)
	if status, body := upload(t, s.url, token, widget); status != 200 {
		t.Fatalf("publishing: %d %s", status, body)
	}
	deadline := time.Now().Add(8 * time.Minute)
	for {
		req, _ := http.NewRequest("GET", s.url+"/documentation/e2e_gen_widget/1.0.0/e2e_gen_widget/Hello-class.html", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == 200 {
			if !strings.Contains(string(raw), "Shows a friendly word") || !strings.Contains(string(raw), "StatelessWidget") {
				t.Errorf("the page of the widget:\n%.800s", raw)
			}
			return
		}
		if logs := s.logs.String(); strings.Contains(logs, "generating documentation failed") || strings.Contains(logs, "documentation not generated") || time.Now().After(deadline) {
			t.Fatalf("no documentation for the Flutter package:\n%s", withoutRequests(logs))
		}
		time.Sleep(2 * time.Second)
	}
}
