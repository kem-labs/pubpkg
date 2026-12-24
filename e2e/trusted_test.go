//go:build e2e

package e2e

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// A CI job publishes with the identity token its platform issued, and no
// pubpkg token is stored anywhere.
func TestTrustedPublishing(t *testing.T) {
	// A stand-in for the CI platform's token issuer.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuer string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
			"authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	platform := httptest.NewServer(mux)
	defer platform.Close()
	issuer = platform.URL
	jobToken := func(repository, ref string) string {
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]any{
			"iss": issuer, "aud": "pubpkg-e2e", "sub": "repo:" + repository + ":ref:" + ref,
			"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
			"repository": repository, "ref": ref,
			// Real tokens carry many more claims and are a few thousand
			// characters long.
			"workflow": strings.Repeat("release-", 200),
		})
		sig, err := signer.Sign(payload)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := sig.CompactSerialize()
		return out
	}

	cfg := filepath.Join(t.TempDir(), "pubpkg.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`publish:
  trusted:
    - issuer: %s
      audience: pubpkg-e2e
      claims:
        repository: acme/e2e_trusted
        ref: refs/tags/v*
      user: ci@example.com
      packages: e2e_trusted
`, issuer)), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startServer(t, map[string]string{"CONFIG": cfg})
	s.cli("", "user", "create", "--email", "ci@example.com", "--name", "Release job")

	// What the job does: tell the client to take the token from the
	// environment, then publish.
	job := func(token, name, version string) (string, int) {
		c := newClient(t)
		if out, code := c.dart("", "", "pub", "token", "add", s.url, "--env-var", "PUBPKG_JOB_TOKEN"); code != 0 {
			t.Fatalf("dart pub token add --env-var: %d\n%s", code, out)
		}
		c.env = append(c.env, "PUBPKG_JOB_TOKEN="+token)
		return c.publish(c.writePackage(name, version, s.url, nil))
	}

	if out, code := job(jobToken("acme/e2e_trusted", "refs/tags/v1.0.0"), "e2e_trusted", "1.0.0"); code != 0 {
		t.Fatalf("publishing from the trusted job: exit %d\n%s", code, out)
	}
	// The package was published as the rule's user, and the audit log says
	// which job did it.
	admin := s.tokenFor("root@example.com", "admin")
	s.cli("", "user", "update", "root@example.com", "--role", "admin")
	code, body := fetch(t, "GET", s.url+"/api/v1/audit?action=package.publish", admin)
	if code != 200 || !strings.Contains(body, "ci@example.com") || !strings.Contains(body, "repository=acme/e2e_trusted") {
		t.Errorf("the audit log does not name the job: %d %s", code, body)
	}

	// Jobs the rule does not cover are refused, and so is another package.
	for what, attempt := range map[string]func() (string, int){
		"a branch build": func() (string, int) {
			return job(jobToken("acme/e2e_trusted", "refs/heads/main"), "e2e_trusted", "1.1.0")
		},
		"another repository": func() (string, int) {
			return job(jobToken("mallory/e2e_trusted", "refs/tags/v1.1.0"), "e2e_trusted", "1.1.0")
		},
		"another package": func() (string, int) {
			return job(jobToken("acme/e2e_trusted", "refs/tags/v1.1.0"), "e2e_other", "1.0.0")
		},
		"a token made up": func() (string, int) { return job("aaaa.bbbb.cccc", "e2e_trusted", "1.1.0") },
	} {
		out, code := attempt()
		if code == 0 {
			t.Errorf("%s published:\n%s", what, out)
		}
	}
	if !strings.Contains(s.logs.String(), "matches no trusted publishing rule") {
		t.Error("the server log does not say why a job was refused")
	}
	// The trusted job still can.
	if out, code := job(jobToken("acme/e2e_trusted", "refs/tags/v1.1.0"), "e2e_trusted", "1.1.0"); code != 0 {
		t.Fatalf("publishing the next version from the trusted job: exit %d\n%s", code, out)
	}
}
