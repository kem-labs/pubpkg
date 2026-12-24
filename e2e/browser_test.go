//go:build e2e

package e2e

import (
	"bufio"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// chrome finds a Chrome or Chromium to drive: PUBPKG_E2E_CHROME, or the
// usual names and places.
func chrome() string {
	if p := os.Getenv("PUBPKG_E2E_CHROME"); p != "" {
		return p
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if runtime.GOOS == "darwin" {
		const app = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		if _, err := os.Stat(app); err == nil {
			return app
		}
	}
	return ""
}

// "pubpkg login", approved by a person in a real browser. The other tests
// send the pages' forms with an HTTP client; a browser also says where a
// form comes from, and the server refuses forms from elsewhere.
func TestLoginApprovedInARealBrowser(t *testing.T) {
	dartPath, err := exec.LookPath("dart")
	if err != nil {
		t.Skip("dart is not on the PATH")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		without(t, "node is not on the PATH")
	}
	browser := chrome()
	if browser == "" {
		without(t, "no Chrome or Chromium was found; set PUBPKG_E2E_CHROME")
	}
	s := startServer(t, nil)
	const email, pw = "dev@example.com", "correct horse battery"
	create := exec.Command(binary, "user", "create", "--email", email, "--password-stdin")
	create.Env, create.Stdin = s.env, strings.NewReader(pw+"\n")
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("creating the user: %v\n%s", err, out)
	}

	dev := newClient(t)
	cmd := exec.Command(binary, "login", "--server", s.url, "--dart", dartPath, "--no-browser")
	cmd.Env = dev.env
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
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
		t.Fatalf("pubpkg login showed no code:\n%s", out.String())
	}

	// The address the command opens when it may open a browser.
	approve := exec.Command(node, "browser/approve.mjs", browser, s.url+"/device?code="+code, email)
	approve.Env = append(os.Environ(), "PUBPKG_E2E_PASSWORD="+pw)
	seen, err := approve.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 3 {
		without(t, "cannot drive a browser: "+string(seen))
	}
	if err != nil {
		t.Fatalf("approving in the browser: %v\n%s", err, seen)
	}
	t.Logf("in the browser:\n%s", seen)

	for lines.Scan() {
		out.WriteString(lines.Text() + "\n")
	}
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), "Signed in to "+s.url+" as "+email) {
		t.Fatalf("pubpkg login: %v\n%s", err, out.String())
	}
	// The dart client has the token.
	dev.mustPublish("e2e_browser", "1.0.0", s.url)
}
