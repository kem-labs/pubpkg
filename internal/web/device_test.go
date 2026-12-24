package web_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/manage"
)

func TestApproveDeviceInTheBrowser(t *testing.T) {
	for _, prefix := range []string{"", "/pub"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			e := newEnv(t, options{prefix: prefix})
			d, err := e.manage.StartDevice(t.Context(), "203.0.113.9")
			if err != nil {
				t.Fatal(err)
			}
			link := "/device?code=" + d.UserCode
			b := e.browser()

			// Not signed in: sign in first, then come back to the code.
			res := b.get(link)
			if res.status != http.StatusSeeOther || res.location != e.base+"/login?next="+url.QueryEscape(link) {
				t.Fatalf("GET %s signed out: %d → %q", link, res.status, res.location)
			}
			b.signIn("ada@example.com", password)

			// Without a code the page asks for one.
			if res := b.get("/device"); res.status != 200 || !strings.Contains(res.body, `name="code"`) || strings.Contains(res.body, `value="approve"`) {
				t.Errorf("GET /device: %d\n%s", res.status, res.body)
			}
			// An unknown code says so and approves nothing.
			if res := b.get("/device?code=BCDF-GHJK"); res.status != 404 || !strings.Contains(res.body, "no request with that code") || strings.Contains(res.body, `value="approve"`) {
				t.Errorf("GET /device with an unknown code: %d\n%s", res.status, res.body)
			}

			page := b.get(link)
			for _, want := range []string{d.UserCode, "203.0.113.9", "ada@example.com", "started that command yourself", `action="` + e.base + `/device"`, `value="deny"`} {
				if !strings.Contains(page.body, want) {
					t.Errorf("the approval page lacks %q", want)
				}
			}
			if strings.Contains(page.body, d.DeviceCode) || strings.Contains(page.body, `value="admin"`) {
				t.Error("the approval page shows the command's secret, or offers the admin scope")
			}
			if page.header.Get("Cache-Control") != "no-store" || !strings.Contains(page.header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Errorf("headers: %v", page.header)
			}

			// Another site cannot approve on the person's behalf.
			form := url.Values{"code": {d.UserCode}, "decision": {"approve"}, "scope": {"publish"}}
			if res := b.post("/device", form); res.status != http.StatusForbidden {
				t.Errorf("POST /device without the form's token: %d", res.status)
			}
			if _, err := e.manage.PollDevice(t.Context(), d.DeviceCode); err != manage.ErrDevicePending {
				t.Fatalf("after a forged approval: %v", err)
			}

			form.Set("csrf", hidden(t, page.body, "csrf"))
			res = b.post("/device", form)
			if res.status != http.StatusSeeOther || res.location != e.base+"/device?done=approved" {
				t.Fatalf("approving: %d → %q\n%s", res.status, res.location, res.body)
			}
			if done := b.get("/device?done=approved"); done.status != 200 || !strings.Contains(done.body, "Approved") {
				t.Errorf("after approving: %d\n%s", done.status, done.body)
			}
			secret, err := e.manage.PollDevice(t.Context(), d.DeviceCode)
			if err != nil || !strings.HasPrefix(secret, "pubpkg_") {
				t.Fatalf("the command's token: %q, %v", secret, err)
			}
			// It is on the account page, to be revoked there.
			if account := b.get("/account"); !strings.Contains(account.body, "pubpkg login from 203.0.113.9") {
				t.Error("the account page does not list the new token")
			}
			// The same form again decides nothing.
			if res := b.post("/device", form); res.status != http.StatusNotFound {
				t.Errorf("approving twice: %d", res.status)
			}

			// Denying.
			d2, _ := e.manage.StartDevice(t.Context(), "")
			form = url.Values{"code": {d2.UserCode}, "decision": {"deny"}, "csrf": {hidden(t, page.body, "csrf")}}
			if res := b.post("/device", form); res.status != http.StatusSeeOther || res.location != e.base+"/device?done=denied" {
				t.Errorf("denying: %d → %q", res.status, res.location)
			}
			if _, err := e.manage.PollDevice(t.Context(), d2.DeviceCode); err != manage.ErrDeviceDenied {
				t.Errorf("after denying: %v", err)
			}
		})
	}
}
