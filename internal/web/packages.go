package web

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/markdown"
	"github.com/kem-labs/pubpkg/internal/pubsemver"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// ---- who is looking ----

// visitor returns who is looking at a page that people may be allowed to
// see without signing in, and the start of the page's view. The actor is
// nil for someone who has not signed in; if the server does not let such
// people read packages, they are sent to sign in and ok is false.
func (w *Web) visitor(rw http.ResponseWriter, r *http.Request) (by *access.Actor, v view, ok bool) {
	by, sess, err := w.Sessions.Lookup(r)
	switch {
	case errors.Is(err, auth.ErrNoSession):
		if w.Access.Policy.ReadMode != access.ReadPublic {
			w.toLogin(rw, r)
			return nil, v, false
		}
		return nil, v, true
	case err != nil:
		w.fail(rw, r, err)
		return nil, v, false
	}
	v.User, v.CSRF = &by.User, sess.CSRF
	return by, v, true
}

// ---- addresses ----

// link is a piece of text that leads somewhere.
type link struct {
	Label, Href, Title string
	Active             bool
	// Disabled, Aria and Admin are for page numbers and tabs.
	Disabled bool
	Aria     string
	Admin    bool
	// External says that the link leaves this server.
	External bool
}

func packageHref(base, name string) string { return base + "/packages/" + url.PathEscape(name) }

// versionPath escapes a version for a path. "+" is legal there but some
// proxies rewrite it, so it is escaped as pub.dev does.
func versionPath(version string) string {
	return strings.ReplaceAll(url.PathEscape(version), "+", "%2B")
}

// listHref is the address of the list of packages for a search.
func listHref(base, q, sort string, page int) string {
	query := url.Values{}
	if q != "" {
		query.Set("q", q)
	}
	if sort != "" && sort != meta.SortRelevance {
		query.Set("sort", sort)
	}
	if page > 1 {
		query.Set("page", strconv.Itoa(page))
	}
	if len(query) == 0 {
		return base + "/packages"
	}
	return base + "/packages?" + query.Encode()
}

// ---- a package in a list ----

type badge struct {
	Main string
	Subs []link
}

type scores struct {
	Href      string
	Versions  int
	Downloads int64
}

type packageItem struct {
	Name, Version, Description, Href string
	// CopyText is what the copy button puts on the clipboard.
	CopyText     string
	Topics       []link
	Published    time.Time
	License      string
	Badges       []badge
	Scores       scores
	Discontinued bool
}

var (
	sdkLabels      = map[string]string{"dart": "Dart", "flutter": "Flutter"}
	platformLabels = map[string]string{"android": "Android", "ios": "iOS", "linux": "Linux", "macos": "macOS", "web": "Web", "windows": "Windows"}
)

// badges are the blue tags under a package: the SDKs and the platforms.
func badges(base string, sdks, platforms []string) []badge {
	var out []badge
	group := func(main, kind string, values []string, labels map[string]string) {
		if len(values) == 0 {
			return
		}
		b := badge{Main: main}
		for _, v := range values {
			label, ok := labels[v]
			if !ok {
				continue
			}
			b.Subs = append(b.Subs, link{
				Label: label, Href: listHref(base, kind+":"+v, "", 1),
				Title: "Packages compatible with " + label,
			})
		}
		if len(b.Subs) > 0 {
			out = append(out, b)
		}
	}
	group("SDK", "sdk", sdks, sdkLabels)
	group("Platform", "platform", platforms, platformLabels)
	return out
}

func topicLinks(base string, topics []string) []link {
	var out []link
	for _, t := range topics {
		out = append(out, link{Label: t, Href: listHref(base, "topic:"+t, "", 1)})
	}
	return out
}

func itemView(base string, it catalog.Item) packageItem {
	href := packageHref(base, it.Package)
	return packageItem{
		Name: it.Package, Version: it.Latest, Description: it.Description, Href: href,
		CopyText:  it.Package + ": ^" + it.Latest,
		Topics:    topicLinks(base, it.Topics()),
		Published: it.PublishedAt, License: it.License,
		Badges: badges(base, it.SDKs(), it.Platforms()),
		Scores: scores{Href: href + "/versions", Versions: it.VersionCount, Downloads: it.Downloads},
	}
}

func itemViews(base string, items []catalog.Item) []packageItem {
	out := make([]packageItem, len(items))
	for i, it := range items {
		out[i] = itemView(base, it)
	}
	return out
}

// ---- the start page ----

type homeView struct {
	Total   int
	Recent  []packageItem
	Popular []packageItem
}

func (w *Web) home(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.visitor(rw, r)
	if !ok {
		return
	}
	base := w.Base.Base(r)
	recent, err := w.Catalog.Search(r.Context(), by, catalog.Query{Sort: meta.SortUpdated, PerPage: 8})
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	popular, err := w.Catalog.Search(r.Context(), by, catalog.Query{Sort: meta.SortDownloads, PerPage: 8})
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	// A package nobody downloaded is not popular.
	downloaded := slices.DeleteFunc(popular.Items, func(it catalog.Item) bool { return it.Downloads == 0 })
	v.Landing = true
	v.D = homeView{Total: recent.Total, Recent: itemViews(base, recent.Items), Popular: itemViews(base, downloaded)}
	w.render(rw, r, http.StatusOK, "home", v)
}

func (w *Web) help(rw http.ResponseWriter, r *http.Request) {
	v := view{Title: "Help"}
	// The help page says nothing about what is published, so anyone may
	// read it; it only greets those who are signed in.
	if by, sess, err := w.Sessions.Lookup(r); err == nil {
		v.User, v.CSRF = &by.User, sess.CSRF
	}
	v.D = struct{ NeedsToken bool }{w.Access.Policy.ReadMode != access.ReadPublic}
	w.render(rw, r, http.StatusOK, "help", v)
}

// ---- the list of packages ----

type filterSection struct {
	Title   string
	Options []link
	// Open says that the section is unfolded.
	Open bool
}

type listView struct {
	Total, Pages int
	Items        []packageItem
	Filters      []filterSection
	ClearHref    string
	Sorts        []link
	SortLabel    string
	SortTitle    string
	PageLinks    []link
	// Unfiltered says that nothing was searched for, so an empty list
	// means that there are no packages at all.
	Unfiltered bool
	// Text is the search without its tags, for looking elsewhere.
	Text         string
	UpstreamHref string
	UpstreamName string
}

var sortOptions = []struct{ value, label, title string }{
	{meta.SortRelevance, "default ranking", "Packages are ordered by how well they match what you searched for, and by name if you searched for nothing."},
	{meta.SortUpdated, "recently updated", "Packages are ordered by when their latest version was published."},
	{meta.SortCreated, "newest package", "Packages are ordered by when they were first published."},
	{meta.SortDownloads, "downloads", "Packages are ordered by their downloads from this server in the past 30 days."},
}

// maxQuery bounds what is searched for.
const maxQuery = 200

func (w *Web) packageList(rw http.ResponseWriter, r *http.Request) {
	by, v, ok := w.visitor(rw, r)
	if !ok {
		return
	}
	base := w.Base.Base(r)
	q := strings.Join(strings.Fields(r.URL.Query().Get("q")), " ")
	if len(q) > maxQuery {
		q = q[:maxQuery]
	}
	sort := r.URL.Query().Get("sort")
	if !slices.ContainsFunc(sortOptions, func(o struct{ value, label, title string }) bool { return o.value == sort }) {
		sort = meta.SortRelevance
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))

	res, err := w.Catalog.Search(r.Context(), by, catalog.Query{Q: q, Sort: sort, Page: page, PerPage: 10})
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	text, tags := catalog.ParseQuery(q)
	lv := listView{
		Total: res.Total, Pages: res.Pages, Items: itemViews(base, res.Items),
		Unfiltered: q == "", Text: text,
	}

	option := func(label, tag, title string) link {
		return link{Label: label, Title: title, Active: slices.Contains(tags, tag), Href: listHref(base, catalog.ToggleTag(q, tag), sort, 1)}
	}
	platforms := filterSection{Title: "Platforms"}
	for _, p := range catalog.Platforms {
		platforms.Options = append(platforms.Options,
			option(platformLabels[p], "platform:"+p, "Show only packages that support "+platformLabels[p]+"."))
	}
	lv.Filters = []filterSection{
		platforms,
		{Title: "SDKs", Options: []link{
			option("Dart", "sdk:dart", "Show only packages that work without Flutter."),
			option("Flutter", "sdk:flutter", "Show only packages that work with Flutter."),
		}},
		{Title: "Advanced", Options: []link{
			option("Flutter plugin", "is:plugin", "Show only Flutter plugins."),
		}},
	}
	// The first section is unfolded, and any that is in use.
	for i := range lv.Filters {
		f := &lv.Filters[i]
		f.Open = i == 0 || slices.ContainsFunc(f.Options, func(o link) bool { return o.Active })
	}
	if len(tags) > 0 {
		lv.ClearHref = listHref(base, text, sort, 1)
	}

	for _, o := range sortOptions {
		active := o.value == sort
		if active {
			lv.SortLabel, lv.SortTitle = o.label, o.title
		}
		lv.Sorts = append(lv.Sorts, link{Label: o.label, Active: active, Href: listHref(base, q, o.value, 1)})
	}

	// « and », and a window of page numbers around the current one.
	if res.Pages > 1 {
		first := max(1, min(res.Page-2, res.Pages-5))
		last := min(res.Pages, first+5)
		lv.PageLinks = append(lv.PageLinks, link{
			Label: "«", Aria: "previous page", Disabled: res.Page == 1, Href: listHref(base, q, sort, res.Page-1),
		})
		for p := first; p <= last; p++ {
			lv.PageLinks = append(lv.PageLinks, link{Label: strconv.Itoa(p), Active: p == res.Page, Href: listHref(base, q, sort, p)})
		}
		lv.PageLinks = append(lv.PageLinks, link{
			Label: "»", Aria: "next page", Disabled: res.Page == res.Pages, Href: listHref(base, q, sort, res.Page+1),
		})
	}

	if res.Total == 0 && text != "" && w.UpstreamURL != "" {
		lv.UpstreamHref = w.UpstreamURL + "/packages?q=" + url.QueryEscape(text)
		lv.UpstreamName = hostOf(w.UpstreamURL)
	}

	v.Title, v.Q, v.Filters, v.D = "Packages", q, true, lv
	if q != "" {
		v.Title = "Search results for " + q
	}
	w.render(rw, r, http.StatusOK, "packages", v)
}

func hostOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

// ---- the page of a package ----

type versionRow struct {
	Version, Href, ArchiveHref, MinSDK, Size string
	Published                                time.Time
	Latest, Retracted                        bool
}

type installView struct {
	HostedURL, AccountHref                            string
	TokenCommand, DartCommand, FlutterCommand, Import string
	NeedsToken                                        bool
}

type packageView struct {
	Name, Version, CopyText string
	Published               time.Time
	// Uploader is shown to people who are signed in.
	Uploader           string
	IsLatest           bool
	Latest, LatestHref string
	Prerelease         string
	PrereleaseHref     string
	Retracted          bool
	Discontinued       bool
	ReplacedBy         string
	Badges             []badge
	Tabs               []link
	Tab                string
	Content            template.HTML
	Empty              string
	ExamplePath        string
	Install            installView
	AllVersions        []versionRow
	Stable, Pre        []versionRow
	Grants             []meta.Grant
	AdminHref          string
	// ServerAdmin: the viewer may also delete versions and the package.
	ServerAdmin          bool
	Scores               scores
	Sparkline            template.HTML
	WeekDownloads        int64
	Description          string
	Links                []link
	Topics               []link
	License, LicenseHref string
	Dependencies         []link
	DependentsHref       string
}

type errorView struct {
	Status                     int
	Heading, Text              string
	UpstreamHref, UpstreamName string
}

// notFound shows that there is no such page. For a package it offers to
// look upstream, without saying whether the package exists here: someone
// who may not read a package is told the same as for one that is absent.
func (w *Web) notFound(rw http.ResponseWriter, r *http.Request, v view, pkg string) {
	ev := errorView{Status: http.StatusNotFound, Heading: "Page not found", Text: "There is nothing at this address."}
	if pkg != "" {
		ev.Heading = "Package not found"
		ev.Text = "This server has no package named “" + pkg + "”, or you do not have access to it."
		if w.UpstreamURL != "" && validName(pkg) {
			ev.UpstreamHref = w.UpstreamURL + "/packages/" + url.PathEscape(pkg)
			ev.UpstreamName = hostOf(w.UpstreamURL)
		}
	}
	v.Title, v.D = ev.Heading, ev
	w.render(rw, r, http.StatusNotFound, "error", v)
}

// validName reports whether s could be the name of a package.
func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}

var packageTabs = []struct{ id, label string }{
	{"readme", "Readme"}, {"changelog", "Changelog"}, {"example", "Example"},
	{"install", "Installing"}, {"versions", "Versions"}, {"license", "License"}, {"admin", "Admin"},
}

func (w *Web) packageTab(rw http.ResponseWriter, r *http.Request) {
	tab := r.PathValue("tab")
	if tab == "readme" || !slices.ContainsFunc(packageTabs, func(t struct{ id, label string }) bool { return t.id == tab }) {
		_, v, ok := w.visitor(rw, r)
		if ok {
			w.notFound(rw, r, v, "")
		}
		return
	}
	w.packagePage(rw, r, r.PathValue("name"), r.PathValue("version"), tab, http.StatusOK, view{})
}

// webLink returns a link if the address is one a browser should follow.
func webLink(label, address string) (link, bool) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return link{}, false
	}
	return link{Label: label, Href: u.String(), External: true}, true
}

// repositoryLabel names a repository by its host, as pub.dev does.
func repositoryLabel(address string) string {
	host := strings.ToLower(hostOf(address))
	switch {
	case host == "github.com":
		return "Repository (GitHub)"
	case host == "gitlab.com" || strings.HasPrefix(host, "gitlab."):
		return "Repository (GitLab)"
	case host == "bitbucket.org":
		return "Repository (Bitbucket)"
	}
	return "Repository"
}

// sparklineWeeks is how far back the chart of downloads goes.
const sparklineWeeks = 26

// packagePage shows one tab of a package's page. flash carries a message to
// show, after a form on the page was sent.
func (w *Web) packagePage(rw http.ResponseWriter, r *http.Request, name, version, tab string, status int, flash view) {
	by, v, ok := w.visitor(rw, r)
	if !ok {
		return
	}
	v.Error, v.Notice = flash.Error, flash.Notice
	ctx := r.Context()
	base := w.Base.Base(r)

	level, err := w.Access.Level(ctx, by, name)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	var listing *registry.Listing
	if level >= access.Read && validName(name) {
		listing, err = w.Registry.Package(ctx, name)
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			w.fail(rw, r, err)
			return
		}
	}
	if listing == nil {
		w.notFound(rw, r, v, name)
		return
	}

	// The version shown: the one named, or the latest.
	canonical := listing.Latest.Canonical
	if version != "" {
		pv, err := pubsemver.Parse(version)
		if err != nil {
			w.notFound(rw, r, v, "")
			return
		}
		canonical = pv.Canonical()
	}
	shown, err := w.Meta.GetVersion(ctx, name, canonical)
	if errors.Is(err, meta.ErrNotFound) {
		w.notFound(rw, r, v, "")
		return
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	isLatest := shown.Canonical == listing.Latest.Canonical
	isAdmin := level >= access.Admin && by != nil
	if tab == "admin" && !isAdmin {
		w.notFound(rw, r, v, "")
		return
	}

	summary := catalog.Summarize(shown.Pubspec)
	here := packageHref(base, name)
	root := here // the address of this version's tabs
	if !isLatest || version != "" {
		root = here + "/versions/" + versionPath(shown.Version)
	}
	pv := packageView{
		Name: name, Version: shown.Version, CopyText: name + ": ^" + shown.Version,
		Published: shown.PublishedAt, IsLatest: isLatest,
		Latest: listing.Latest.Version, LatestHref: here,
		Retracted: shown.Retracted, Discontinued: listing.Package.Discontinued, ReplacedBy: listing.Package.ReplacedBy,
		Badges:      badges(base, catalog.SDKsOf(summary), catalog.PlatformsOf(summary, shown.Imports, shown.Analyzed)),
		Tab:         tab,
		AdminHref:   here + "/admin",
		Description: summary.Description,
		Topics:      topicLinks(base, summary.Topics),
		License:     catalog.LicenseName(shown.License), LicenseHref: root + "/license",
		DependentsHref: listHref(base, "dependency:"+name, "", 1),
	}
	if by != nil {
		pv.Uploader = shown.Uploader
	}
	// A pre-release that is newer than the latest stable version.
	if newest := listing.Versions[len(listing.Versions)-1]; newest.Canonical != listing.Latest.Canonical {
		if nv, err := pubsemver.Parse(newest.Version); err == nil && nv.IsPreRelease() && !newest.Retracted {
			pv.Prerelease, pv.PrereleaseHref = newest.Version, here+"/versions/"+versionPath(newest.Version)
		}
	}

	// Tabs: those with something to show, and the one being shown.
	for _, t := range packageTabs {
		show := true
		switch t.id {
		case "changelog":
			show = shown.Changelog != ""
		case "example":
			show = shown.Example != ""
		case "license":
			show = false
		case "admin":
			show = isAdmin
		}
		if !show && t.id != tab {
			continue
		}
		href := root
		switch t.id {
		case "readme":
		case "admin":
			href = pv.AdminHref
		default:
			href = root + "/" + t.id
		}
		pv.Tabs = append(pv.Tabs, link{Label: t.label, Href: href, Active: t.id == tab, Admin: t.id == "admin"})
	}

	render := markdown.Options{Repository: summary.Repository}
	if render.Repository == "" {
		render.Repository = summary.Homepage
	}
	switch tab {
	case "readme":
		pv.Content, pv.Empty = markdown.Render(shown.Readme, render), "This version has no README."
		if shown.Readme == "" {
			pv.Content = ""
		}
	case "changelog":
		pv.Empty = "This version has no changelog."
		if shown.Changelog != "" {
			pv.Content = markdown.Render(shown.Changelog, render)
		}
	case "example":
		pv.Empty, pv.ExamplePath = "This version has no example.", shown.ExamplePath
		switch {
		case shown.Example == "":
		case strings.HasSuffix(strings.ToLower(shown.ExamplePath), ".md"):
			pv.Content = markdown.Render(shown.Example, render)
		default:
			pv.Content = markdown.Code(shown.Example, "dart")
		}
	case "license":
		pv.Empty = "This version has no license file."
		if shown.License != "" {
			pv.Content = template.HTML("<pre>" + template.HTMLEscapeString(shown.License) + "</pre>")
		}
	case "install":
		pv.Install = installView{
			HostedURL: base, AccountHref: base + "/account",
			NeedsToken:     w.Access.Policy.ReadMode != access.ReadPublic,
			TokenCommand:   "dart pub token add " + base,
			DartCommand:    "dart pub add " + name + " --hosted-url " + base,
			FlutterCommand: "flutter pub add " + name + " --hosted-url " + base,
			Import:         "import 'package:" + name + "/" + name + ".dart';",
		}
	case "admin":
		pv.Grants, err = w.Manage.ListGrants(ctx, by, name)
		if err != nil {
			w.fail(rw, r, err)
			return
		}
		pv.ServerAdmin = by != nil && by.IsAdmin()
	}

	// Newest first, as people look for the newest.
	for i := len(listing.Versions) - 1; i >= 0; i-- {
		lv := listing.Versions[i]
		row := versionRow{
			Version: lv.Version, Href: here + "/versions/" + versionPath(lv.Version),
			ArchiveHref: here + "/versions/" + versionPath(lv.Version) + ".tar.gz",
			MinSDK:      catalog.MinSDK(catalog.Summarize(lv.Pubspec).DartSDK), Size: size(lv.ArchiveSize),
			Published: lv.PublishedAt, Latest: lv.Canonical == listing.Latest.Canonical, Retracted: lv.Retracted,
		}
		pv.AllVersions = append(pv.AllVersions, row)
		if parsed, err := pubsemver.Parse(lv.Version); err == nil && parsed.IsPreRelease() {
			pv.Pre = append(pv.Pre, row)
		} else {
			pv.Stable = append(pv.Stable, row)
		}
	}

	// The column of facts.
	for _, l := range []struct{ label, address string }{
		{"Homepage", summary.Homepage}, {repositoryLabel(summary.Repository), summary.Repository},
		{"View/report issues", summary.IssueTracker}, {"Documentation", summary.Documentation},
	} {
		if wl, ok := webLink(l.label, l.address); ok {
			pv.Links = append(pv.Links, wl)
		}
	}
	if w.Docs != nil && w.Docs.Has(ctx, name, shown.Version) {
		// Documentation uploaded for this version. It opens in the same
		// tab, with no link back to this page for its scripts to follow.
		pv.Links = append(pv.Links, link{Label: "API reference", Href: base + "/documentation/" + name + "/" + url.PathEscape(shown.Version) + "/"})
	}
	readable, err := w.Access.Readable(ctx, by)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	for _, d := range summary.Dependencies {
		dep := link{Label: d.Name, Title: d.Constraint}
		switch hosted, err := w.Registry.Exists(ctx, d.Name); {
		case err != nil:
			w.fail(rw, r, err)
			return
		case d.SDK != "":
			// Comes with an SDK; there is no page for it.
		case hosted && readable(d.Name):
			dep.Href = packageHref(base, d.Name)
		case w.UpstreamURL != "" && validName(d.Name) && (d.Constraint != "git" && d.Constraint != "path"):
			dep.Href, dep.External = w.UpstreamURL+"/packages/"+url.PathEscape(d.Name), true
		}
		pv.Dependencies = append(pv.Dependencies, dep)
	}

	now := w.now()
	totals, err := w.Meta.DownloadTotals(ctx, []string{name}, now.Add(-catalog.DownloadWindow))
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	pv.Scores = scores{Href: here + "/versions", Versions: len(listing.Versions), Downloads: totals[name]}

	// Weeks that end today, the newest last.
	const day = 24 * time.Hour
	today := now.UTC().Truncate(day)
	start := today.Add(-(sparklineWeeks*7 - 1) * day)
	daily, err := w.Meta.DailyDownloads(ctx, name, start)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	weeks := make([]int64, sparklineWeeks)
	for _, d := range daily {
		if i := int(d.Day.Sub(start) / (7 * day)); i >= 0 && i < len(weeks) {
			weeks[i] += d.Count
		}
	}
	pv.Sparkline, pv.WeekDownloads = sparkline(weeks), weeks[len(weeks)-1]

	v.Title, v.D, v.HeaderSearch = name+" "+shown.Version, pv, true
	w.render(rw, r, status, "package", v)
}

// ---- who may use a package ----

// principal reads "someone@example.com" or "group:name" from a form.
func principal(who string) (user, group string) {
	who = strings.TrimSpace(who)
	if g, ok := strings.CutPrefix(who, "group:"); ok {
		return "", strings.TrimSpace(g)
	}
	return who, ""
}

// packageProblem shows a package's Admin tab with what went wrong, or
// fails the request if that is not the person's to fix.
func (w *Web) packageProblem(rw http.ResponseWriter, r *http.Request, name string, err error) {
	text, status, ok := message(err)
	if errors.Is(err, manage.ErrForbidden) {
		text, status, ok = "You may not manage access to this package.", http.StatusForbidden, true
	}
	if !ok {
		w.fail(rw, r, err)
		return
	}
	w.packagePage(rw, r, name, "", "admin", status, view{Error: text})
}

func (w *Web) packageGrant(rw http.ResponseWriter, r *http.Request) {
	by, _, ok := w.session(rw, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	user, group := principal(r.PostFormValue("who"))
	_, err := w.Manage.PutGrant(r.Context(), by, manage.GrantInput{
		Pattern: name, User: user, Group: group, Level: r.PostFormValue("level"),
	})
	if err != nil {
		w.packageProblem(rw, r, name, err)
		return
	}
	w.redirect(rw, r, "/packages/"+url.PathEscape(name)+"/admin")
}

func (w *Web) packageUngrant(rw http.ResponseWriter, r *http.Request) {
	by, _, ok := w.session(rw, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	if err := w.Manage.DeleteGrant(r.Context(), by, id); err != nil {
		w.packageProblem(rw, r, name, err)
		return
	}
	w.redirect(rw, r, "/packages/"+url.PathEscape(name)+"/admin")
}

// ---- retracting, discontinuing and deleting ----

// packageChange runs one change to a package from its Admin tab and shows
// the tab again, or the listing when the package is gone.
func (w *Web) packageChange(rw http.ResponseWriter, r *http.Request, change func(by *access.Actor, name string) (gone bool, err error)) {
	by, _, ok := w.session(rw, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	gone, err := change(by, name)
	switch {
	case err != nil:
		w.packageProblem(rw, r, name, err)
	case gone:
		w.redirect(rw, r, "/packages")
	default:
		w.redirect(rw, r, "/packages/"+url.PathEscape(name)+"/admin")
	}
}

func (w *Web) packageRetract(rw http.ResponseWriter, r *http.Request) {
	w.packageChange(rw, r, func(by *access.Actor, name string) (bool, error) {
		return false, w.Manage.SetRetracted(r.Context(), by, name, r.PostFormValue("version"), r.PostFormValue("retracted") == "1")
	})
}

func (w *Web) packageDiscontinue(rw http.ResponseWriter, r *http.Request) {
	w.packageChange(rw, r, func(by *access.Actor, name string) (bool, error) {
		return false, w.Manage.SetDiscontinued(r.Context(), by, name, r.PostFormValue("discontinued") == "1", r.PostFormValue("replaced_by"))
	})
}

// The two deletions cannot be undone, so each asks for the name of what is
// deleted to be typed out.
func (w *Web) packageDeleteVersion(rw http.ResponseWriter, r *http.Request) {
	w.packageChange(rw, r, func(by *access.Actor, name string) (bool, error) {
		version := strings.TrimSpace(r.PostFormValue("version"))
		if version == "" || strings.TrimSpace(r.PostFormValue("confirm")) != version {
			return false, &manage.Error{Status: http.StatusBadRequest, Code: "invalid_request",
				Message: "Nothing was deleted: type the version number exactly to confirm."}
		}
		return w.Manage.DeleteVersion(r.Context(), by, name, version)
	})
}

func (w *Web) packageDelete(rw http.ResponseWriter, r *http.Request) {
	w.packageChange(rw, r, func(by *access.Actor, name string) (bool, error) {
		if strings.TrimSpace(r.PostFormValue("confirm")) != name {
			return false, &manage.Error{Status: http.StatusBadRequest, Code: "invalid_request",
				Message: "Nothing was deleted: type the name of the package exactly to confirm."}
		}
		_, err := w.Manage.DeletePackage(r.Context(), by, name)
		return err == nil, err
	})
}
