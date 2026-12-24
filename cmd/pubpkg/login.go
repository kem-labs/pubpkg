package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/version"
)

const loginUsage = `Set up this machine to use a pubpkg server.

Usage:
  pubpkg login --server https://pub.example.com

It shows a short code and opens the server in your browser, where you sign
in and approve the code. The server then gives this command a token, which
it hands to the Dart client as "dart pub token add" would. Afterwards
"dart pub get" and "dart pub publish" work with that server.

The token is not printed and is stored only where the Dart client keeps its
tokens. It also appears on your account page, where you can revoke it.

Flags:
  --server URL    the server's address (or set PUBPKG_SERVER)
  --no-browser    print the address instead of opening it
  --token-stdin   read a token you already have from standard input, with
                  no browser; for scripts
  --dart PATH     the dart (or flutter) program to give the token to
                  (default: dart, then flutter, from PATH)
`

func (c *cli) login(ctx context.Context, args []string) int {
	const cmd = "pubpkg login"
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	fl.Usage = func() { fmt.Fprint(c.stderr, loginUsage) }
	server := fl.String("server", "", "")
	noBrowser := fl.Bool("no-browser", false, "")
	tokenStdin := fl.Bool("token-stdin", false, "")
	dart := fl.String("dart", "", "")
	if len(args) > 0 && args[0] == "help" {
		fmt.Fprint(c.stdout, loginUsage)
		return 0
	}
	if ok, code := parse(fl, args); !ok {
		return code
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(c.stderr, cmd+": "+format+"\n", a...)
		return 1
	}
	if fl.NArg() != 0 {
		fmt.Fprint(c.stderr, loginUsage)
		return 2
	}
	if *server == "" {
		*server, _ = c.lookupEnv("PUBPKG_SERVER")
	}
	base, err := url.Parse(strings.TrimRight(*server, "/"))
	if *server == "" || err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return fail("give the server's address with --server, such as https://pub.example.com")
	}
	address := base.String()

	// Find the client first: there is no point asking for a token that
	// cannot be stored.
	client := *dart
	if client == "" {
		for _, name := range []string{"dart", "flutter"} {
			if p, err := exec.LookPath(name); err == nil {
				client = p
				break
			}
		}
		if client == "" {
			return fail("neither dart nor flutter is on the PATH. Install the Dart SDK, or name the program with --dart")
		}
	}

	httpClient := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var token string
	if *tokenStdin {
		line, _ := bufio.NewReader(c.stdin).ReadString('\n')
		token = strings.TrimSpace(line)
	} else {
		var problem string
		if token, problem = c.deviceLogin(ctx, httpClient, address, !*noBrowser); problem != "" {
			return fail("%s", problem)
		}
	}
	if token == "" {
		return fail("no token was given")
	}

	// Check it before storing it, so that a mistake shows up now and not
	// at the next "dart pub get".
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/api/v1/me", nil)
	if err != nil {
		return fail("%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "pubpkg/"+version.Version)
	res, err := httpClient.Do(req)
	if err != nil {
		return fail("could not reach %s: %v", address, err)
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	var me struct {
		User struct{ Email string }
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return fail("%s does not accept that token. Create one at %s/account and copy it from there; it is shown only once", address, address)
	case res.StatusCode != http.StatusOK || json.Unmarshal(raw, &me) != nil || me.User.Email == "":
		return fail("%s answered %s. Is it a pubpkg server, and is the address complete?", address, res.Status)
	}

	// The Dart client reads the token from its standard input.
	add := exec.CommandContext(ctx, client, "pub", "token", "add", address)
	add.Stdin = strings.NewReader(token + "\n")
	if out, err := add.CombinedOutput(); err != nil {
		// Its output may repeat the prompt, never the token.
		return fail("%s pub token add failed: %v\n%s", client, err, strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(c.stderr, "Signed in to %s as %s. The Dart client on this machine will use this token for that server.\n", address, me.User.Email)
	return 0
}

// deviceLogin asks the server for a token and waits for a person to approve
// the request in a browser. It returns the token, or what went wrong.
func (c *cli) deviceLogin(ctx context.Context, client *http.Client, address string, browser bool) (token, problem string) {
	post := func(path string, in, out any) (status int, code string, err error) {
		body, _ := json.Marshal(in)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, address+path, strings.NewReader(string(body)))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "pubpkg/"+version.Version)
		res, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.StatusCode == http.StatusOK {
			return res.StatusCode, "", json.Unmarshal(raw, out)
		}
		var e struct {
			Error struct{ Code string }
		}
		json.Unmarshal(raw, &e)
		return res.StatusCode, e.Error.Code, nil
	}

	var started struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Page       string `json:"verification_uri"`
		Link       string `json:"verification_uri_complete"`
		ExpiresIn  int    `json:"expires_in"`
		Interval   int    `json:"interval"`
	}
	status, _, err := post("/api/v1/device", struct{}{}, &started)
	switch {
	case err != nil && status == 0:
		return "", fmt.Sprintf("could not reach %s: %v", address, err)
	case status == http.StatusTooManyRequests:
		return "", fmt.Sprintf("%s is turning requests away for now; try again in a minute", address)
	case err != nil || status != http.StatusOK || started.DeviceCode == "" || started.UserCode == "":
		return "", fmt.Sprintf("%s did not start a sign-in (status %d). Is it a pubpkg server of version 1.0 or later, and is the address complete? With an older server, create a token on its account page and use --token-stdin", address, status)
	}
	// The page is always this server's, whatever the answer says: the
	// answer must not be able to send the browser somewhere else.
	page := address + "/device"
	fmt.Fprintf(c.stderr, "Your code is %s\nApprove it at %s\n", started.UserCode, page)
	if browser {
		openBrowser(page + "?code=" + url.QueryEscape(started.UserCode))
	}
	fmt.Fprintln(c.stderr, "Waiting for the approval...")

	interval := time.Duration(min(max(started.Interval, 1), 30)) * time.Second
	deadline := time.Now().Add(time.Duration(min(max(started.ExpiresIn, 60), 3600)) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", "interrupted"
		case <-time.After(interval):
		}
		var got struct{ Token string }
		status, code, err := post("/api/v1/device/token", map[string]string{"device_code": started.DeviceCode}, &got)
		switch {
		case status == http.StatusOK && err == nil && got.Token != "":
			return got.Token, ""
		case code == "authorization_pending" || status == http.StatusTooManyRequests || (err != nil && status == 0) || status >= 500:
			continue // not yet, or a passing problem: keep waiting
		case code == "access_denied":
			return "", "the request was denied in the browser"
		case code == "expired_token":
			return "", "the code expired before it was approved; run the command again"
		default:
			return "", fmt.Sprintf("%s answered with status %d while waiting", address, status)
		}
	}
	return "", "the code expired before it was approved; run the command again"
}

// openBrowser asks the system to show a page. It is a convenience: the
// address is also printed, so failing is not an error.
func openBrowser(page string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", page)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", page)
	default:
		cmd = exec.Command("xdg-open", page)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}
