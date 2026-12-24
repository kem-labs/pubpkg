package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// The administration pages are for administrators of the server. Everyone
// else is told that there is no such page.

type adminView struct {
	Section string
	Nav     []link
	Users   []meta.User
	Groups  []manage.GroupInfo
	Grants  []meta.Grant
	Events  []meta.AuditEvent
	Filter  meta.AuditFilter
	// OlderHref leads to the events before the ones shown.
	OlderHref string

	// The upstream cache.
	Cache       manage.UpstreamCache
	CacheQuery  string
	UpstreamURL string
	// PrevHref and NextHref lead to the neighbouring pages of the cache.
	PrevHref, NextHref string
}

var adminSections = []struct{ id, label string }{
	{"users", "Users"}, {"groups", "Groups"}, {"access", "Access"}, {"audit", "Audit log"},
}

// adminNotices are the messages shown after a change, by the word in the
// address that the browser is sent to.
var adminNotices = map[string]string{
	"user-added":     "The user is added.",
	"user-updated":   "The user is updated.",
	"group-added":    "The group is added.",
	"group-deleted":  "The group and its grants are deleted.",
	"member-added":   "The member is added.",
	"member-removed": "The member is removed.",
	"grant-added":    "The grant is added.",
	"grant-removed":  "The grant is removed.",
	"cache-evicted":  "The package is removed from the cache.",
	"cache-fetched":  "The list of versions is fetched from upstream.",
}

// cachePage is how many cached packages are shown at a time.
const cachePage = 100

// auditPage is how many events the audit log shows at a time.
const auditPage = 100

// administrator returns the signed-in administrator. Anyone else gets the
// sign-in page or "not found".
func (w *Web) administrator(rw http.ResponseWriter, r *http.Request) (*access.Actor, view, bool) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return nil, view{}, false
	}
	v := view{User: &by.User, CSRF: sess.CSRF}
	if !by.IsAdmin() {
		w.notFound(rw, r, v, "")
		return nil, v, false
	}
	return by, v, true
}

func (w *Web) adminHome(rw http.ResponseWriter, r *http.Request) {
	if _, _, ok := w.administrator(rw, r); ok {
		w.redirect(rw, r, "/admin/users")
	}
}

func (w *Web) adminPage(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	v.Notice = adminNotices[r.URL.Query().Get("done")]
	w.adminSection(rw, r, by, v, r.PathValue("section"), http.StatusOK)
}

// adminSection renders one of the administration pages.
func (w *Web) adminSection(rw http.ResponseWriter, r *http.Request, by *access.Actor, v view, section string, status int) {
	ctx := r.Context()
	base := w.Base.Base(r)
	av := adminView{Section: section}
	for _, s := range adminSections {
		av.Nav = append(av.Nav, link{Label: s.label, Href: base + "/admin/" + s.id, Active: s.id == section})
	}
	// Only a server that keeps copies of upstream packages has this page.
	if w.Manage.Upstream != nil {
		av.Nav = append(av.Nav, link{Label: "Upstream cache", Href: base + "/admin/upstream", Active: section == "upstream"})
	}
	var err error
	switch section {
	case "users":
		av.Users, err = w.Manage.ListUsers(ctx, by)
	case "groups":
		av.Groups, err = w.Manage.ListGroups(ctx, by)
	case "access":
		av.Grants, err = w.Manage.ListGrants(ctx, by, "")
	case "audit":
		q := r.URL.Query()
		av.Filter = meta.AuditFilter{Actor: q.Get("actor"), Action: q.Get("action"), Target: q.Get("target"), Limit: auditPage}
		av.Filter.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
		av.Events, err = w.Manage.ListAudit(ctx, by, av.Filter)
		if len(av.Events) == auditPage {
			older := url.Values{"before": {strconv.FormatInt(av.Events[len(av.Events)-1].ID, 10)}}
			for name, value := range map[string]string{"actor": av.Filter.Actor, "action": av.Filter.Action, "target": av.Filter.Target} {
				if value != "" {
					older.Set(name, value)
				}
			}
			av.OlderHref = base + "/admin/audit?" + older.Encode()
		}
	case "upstream":
		if w.Manage.Upstream == nil {
			w.notFound(rw, r, v, "")
			return
		}
		q := r.URL.Query()
		av.CacheQuery, av.UpstreamURL = strings.TrimSpace(q.Get("q")), w.UpstreamURL
		page, _ := strconv.Atoi(q.Get("page"))
		page = max(page, 1)
		av.Cache, err = w.Manage.ListUpstream(ctx, by, av.CacheQuery, cachePage, (page-1)*cachePage)
		href := func(p int) string {
			to := url.Values{}
			if av.CacheQuery != "" {
				to.Set("q", av.CacheQuery)
			}
			if p > 1 {
				to.Set("page", strconv.Itoa(p))
			}
			if len(to) == 0 {
				return base + "/admin/upstream"
			}
			return base + "/admin/upstream?" + to.Encode()
		}
		if page > 1 {
			av.PrevHref = href(page - 1)
		}
		if page*cachePage < av.Cache.Total {
			av.NextHref = href(page + 1)
		}
	default:
		w.notFound(rw, r, v, "")
		return
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	v.Title, v.D = "Administration", av
	w.render(rw, r, status, "admin", v)
}

// adminDone finishes a change: it goes back to the section with a notice,
// or shows the section with what went wrong.
func (w *Web) adminDone(rw http.ResponseWriter, r *http.Request, by *access.Actor, v view, section, notice string, err error) {
	if err == nil {
		w.redirect(rw, r, "/admin/"+section+"?done="+notice)
		return
	}
	text, status, ok := message(err)
	if !ok {
		w.fail(rw, r, err)
		return
	}
	v.Error = text
	w.adminSection(rw, r, by, v, section, status)
}

func (w *Web) adminCreateUser(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	_, err := w.Manage.CreateUser(r.Context(), by, manage.UserInput{
		Email: r.PostFormValue("email"), Name: r.PostFormValue("name"),
		Role: r.PostFormValue("role"), Password: r.PostFormValue("password"),
	})
	w.adminDone(rw, r, by, v, "users", "user-added", err)
}

func (w *Web) adminUpdateUser(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	var patch manage.UserPatch
	if role := r.PostFormValue("role"); role != "" {
		patch.Role = &role
	}
	if disabled := r.PostFormValue("disabled"); disabled != "" {
		off := disabled == "true"
		patch.Disabled = &off
	}
	_, err := w.Manage.UpdateUser(r.Context(), by, r.PostFormValue("email"), patch)
	w.adminDone(rw, r, by, v, "users", "user-updated", err)
}

func (w *Web) adminCreateGroup(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	_, err := w.Manage.CreateGroup(r.Context(), by, r.PostFormValue("name"))
	w.adminDone(rw, r, by, v, "groups", "group-added", err)
}

func (w *Web) adminDeleteGroup(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	err := w.Manage.DeleteGroup(r.Context(), by, r.PostFormValue("group"))
	w.adminDone(rw, r, by, v, "groups", "group-deleted", err)
}

func (w *Web) adminAddMember(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	err := w.Manage.SetGroupMember(r.Context(), by, r.PostFormValue("group"), r.PostFormValue("email"), true)
	w.adminDone(rw, r, by, v, "groups", "member-added", err)
}

func (w *Web) adminRemoveMember(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	err := w.Manage.SetGroupMember(r.Context(), by, r.PostFormValue("group"), r.PostFormValue("email"), false)
	w.adminDone(rw, r, by, v, "groups", "member-removed", err)
}

func (w *Web) adminCreateGrant(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	user, group := principal(r.PostFormValue("who"))
	_, err := w.Manage.PutGrant(r.Context(), by, manage.GrantInput{
		Pattern: r.PostFormValue("pattern"), User: user, Group: group, Level: r.PostFormValue("level"),
	})
	w.adminDone(rw, r, by, v, "access", "grant-added", err)
}

func (w *Web) adminDeleteGrant(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r, v, "")
		return
	}
	w.adminDone(rw, r, by, v, "access", "grant-removed", w.Manage.DeleteGrant(r.Context(), by, id))
}

// ---- the upstream cache ----

func (w *Web) adminEvictUpstream(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	err := w.Manage.EvictUpstream(r.Context(), by, r.PostFormValue("package"))
	w.adminDone(rw, r, by, v, "upstream", "cache-evicted", err)
}

func (w *Web) adminRefreshUpstream(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.administrator(rw, r)
	if !ok {
		return
	}
	_, err := w.Manage.RefreshUpstream(r.Context(), by, strings.TrimSpace(r.PostFormValue("package")))
	w.adminDone(rw, r, by, v, "upstream", "cache-fetched", err)
}
