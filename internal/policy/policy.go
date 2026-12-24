// Package policy holds the rules a package must satisfy to be published,
// beyond being well-formed and the uploader being allowed to publish it.
package policy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
)

// Violation is a refusal to publish, with a message for the uploader.
type Violation struct {
	// Code identifies the kind of refusal in API responses.
	Code    string
	Message string
}

func (v *Violation) Error() string { return v.Message }

func violation(code, format string, args ...any) *Violation {
	return &Violation{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Publish describes a package about to be published.
type Publish struct {
	Package    string
	Version    string
	PreRelease bool
	// Uploader is the uploader's email address.
	Uploader string
	// NewPackage is set when the package has no version yet.
	NewPackage bool
	// Pubspec is the pubspec as a JSON object.
	Pubspec       json.RawMessage
	ArchiveSHA256 string
	ArchiveSize   int64
	// SelfURL is this server's public address. Dependencies hosted on it
	// are always allowed.
	SelfURL string
}

// PubDev is the host of dependencies that name none.
const PubDev = "https://pub.dev"

// Rules are the publish rules set in the configuration. The zero value
// allows everything.
type Rules struct {
	// NamePattern, if set, must match the whole package name.
	NamePattern *regexp.Regexp
	// UploaderDomains, if not empty, lists the email domains that may
	// publish.
	UploaderDomains []string
	// ForbidGitDependencies and ForbidPathDependencies refuse packages
	// whose dependencies come from a git repository or a local path.
	ForbidGitDependencies  bool
	ForbidPathDependencies bool
	// AllowedDependencyHosts, if not empty, lists the repositories that
	// hosted dependencies may come from, besides this server.
	AllowedDependencyHosts []string
	// NoPreRelease lists package names and patterns whose versions must not
	// be pre-releases.
	NoPreRelease []string
}

// NormalizeHost returns the form in which repository URLs are compared.
func NormalizeHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
}

// CompileNamePattern compiles a regular expression for Rules.NamePattern so
// that it must match the whole name, as the setting promises, whether or not
// it was written with ^ and $.
func CompileNamePattern(pattern string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(pattern); err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + pattern + ")$")
}

// patternText is the pattern as its author wrote it.
func patternText(re *regexp.Regexp) string {
	s := re.String()
	if inner, ok := strings.CutPrefix(s, "^(?:"); ok {
		if inner, ok := strings.CutSuffix(inner, ")$"); ok {
			return inner
		}
	}
	return s
}

// Check applies the rules and returns a *Violation for the first one broken.
func (r *Rules) Check(p Publish) error {
	if r == nil {
		return nil
	}
	if r.NamePattern != nil && !r.NamePattern.MatchString(p.Package) {
		return violation("name_not_allowed",
			"Package name %q is not allowed on this server: names must match %s.", p.Package, patternText(r.NamePattern))
	}
	if len(r.UploaderDomains) > 0 {
		_, domain, _ := strings.Cut(p.Uploader, "@")
		if !slices.Contains(r.UploaderDomains, strings.ToLower(domain)) {
			return violation("uploader_not_allowed",
				"Only accounts from %s may publish to this server.", strings.Join(r.UploaderDomains, ", "))
		}
	}
	if p.PreRelease {
		for _, pattern := range r.NoPreRelease {
			if access.Match(pattern, p.Package) {
				return violation("prerelease_not_allowed",
					"Package %s does not accept pre-release versions such as %s on this server.", p.Package, p.Version)
			}
		}
	}
	return r.checkDependencies(p)
}

func (r *Rules) checkDependencies(p Publish) error {
	if !r.ForbidGitDependencies && !r.ForbidPathDependencies && len(r.AllowedDependencyHosts) == 0 {
		return nil
	}
	var spec struct {
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	// The pubspec was validated before it got here; one that cannot be
	// read at this point must not pass a rule by accident.
	if err := json.Unmarshal(p.Pubspec, &spec); err != nil {
		return violation("invalid_pubspec", "The dependencies in pubspec.yaml could not be read.")
	}
	names := make([]string, 0, len(spec.Dependencies))
	for name := range spec.Dependencies {
		names = append(names, name)
	}
	sort.Strings(names) // report the same dependency every time

	allowed := []string{NormalizeHost(p.SelfURL)}
	for _, h := range r.AllowedDependencyHosts {
		allowed = append(allowed, NormalizeHost(h))
	}

	for _, name := range names {
		var dep map[string]json.RawMessage
		host := PubDev
		// A dependency is a version constraint (a string, or null), or a
		// map that says where it comes from.
		if json.Unmarshal(spec.Dependencies[name], &dep) == nil && dep != nil {
			if _, ok := dep["git"]; ok && r.ForbidGitDependencies {
				return violation("dependency_not_allowed",
					"Dependency %q comes from a git repository, which this server does not allow. Publish it here and depend on that instead.", name)
			}
			if _, ok := dep["path"]; ok && r.ForbidPathDependencies {
				return violation("dependency_not_allowed",
					"Dependency %q comes from a local path, which this server does not allow. Publish it here and depend on that instead.", name)
			}
			if _, ok := dep["git"]; ok {
				continue
			}
			if _, ok := dep["path"]; ok {
				continue
			}
			if _, ok := dep["sdk"]; ok {
				continue
			}
			if hosted, ok := dep["hosted"]; ok {
				host = hostedURL(hosted)
			}
		}
		if len(r.AllowedDependencyHosts) > 0 && !slices.Contains(allowed, NormalizeHost(host)) {
			return violation("dependency_not_allowed",
				"Dependency %q is hosted on %s, which is not a repository this server allows packages to depend on.", name, host)
		}
	}
	return nil
}

// hostedURL reads the repository from a dependency's "hosted" value, which
// is a URL or a map with a "url".
func hostedURL(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var m struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &m) == nil && m.URL != "" {
		return m.URL
	}
	return PubDev
}

// Upstream answers whether a package name exists on the upstream repository.
type Upstream struct {
	// URL is the upstream repository, without a trailing slash.
	URL    string
	Client *http.Client
}

// Exists reports whether the upstream repository has a package of this name.
func (u *Upstream) Exists(ctx context.Context, name string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.URL+"/api/packages/"+url.PathEscape(name), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.pub.v2+json")
	res, err := u.Client.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	switch res.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("upstream answered %s", res.Status)
}

// SignatureHeader carries the HMAC-SHA256 of a webhook request's body, keyed
// with the configured secret, as "sha256=<hex>".
const SignatureHeader = "X-Pubpkg-Signature"

// Webhook asks an external service whether a package may be published.
type Webhook struct {
	URL    string
	Secret string
	Client *http.Client
}

// maxWebhookResponse bounds what is read of the service's answer.
const maxWebhookResponse = 64 << 10

// Sign returns the value of SignatureHeader for a body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Check calls the service. It returns nil if the publish is allowed, a
// *Violation if the service refused it, and another error if the service
// could not be asked, in which case the publish must not go ahead.
func (w *Webhook) Check(ctx context.Context, p Publish) error {
	body, err := json.Marshal(map[string]any{
		"event":          "publish",
		"package":        p.Package,
		"version":        p.Version,
		"uploader":       p.Uploader,
		"new_package":    p.NewPackage,
		"archive_sha256": p.ArchiveSHA256,
		"archive_size":   p.ArchiveSize,
		"pubspec":        p.Pubspec,
		"time":           time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "pubpkg")
	if w.Secret != "" {
		req.Header.Set(SignatureHeader, Sign(w.Secret, body))
	}
	res, err := w.Client.Do(req)
	if err != nil {
		return fmt.Errorf("calling the validation webhook: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxWebhookResponse))

	var answer struct {
		Allow   *bool  `json:"allow"`
		Message string `json:"message"`
	}
	json.Unmarshal(raw, &answer) // an empty or non-JSON body is fine

	refused := func() error {
		msg := strings.TrimSpace(answer.Message)
		if msg == "" {
			msg = "This server's publish check refused the package."
		}
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		return &Violation{Code: "rejected_by_webhook", Message: msg}
	}
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		if answer.Allow != nil && !*answer.Allow {
			return refused()
		}
		return nil
	case res.StatusCode >= 400 && res.StatusCode < 500:
		return refused()
	}
	return fmt.Errorf("the validation webhook answered %s", res.Status)
}
