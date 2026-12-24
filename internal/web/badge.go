package web

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/auth"
)

// badge serves a small image for READMEs: /badge/v/<name> with the latest
// version of a package, /badge/d/<name> with its downloads. unpub sent the
// browser to shields.io for these, which a server on a private network
// cannot rely on, and which would tell shields.io what is being looked at.
//
// A badge is shown to whoever may read the package. Everyone else gets the
// same "not found" as for a package that does not exist.
func (w *Web) badge(rw http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	name := strings.TrimSuffix(r.PathValue("name"), ".svg")
	if (kind != "v" && kind != "d") || !validName(name) {
		http.NotFound(rw, r)
		return
	}
	ctx := r.Context()
	var by *access.Actor
	switch actor, _, err := w.Sessions.Lookup(r); {
	case err == nil:
		by = actor
	case !errors.Is(err, auth.ErrNoSession):
		w.fail(rw, r, err)
		return
	}
	level, err := w.Access.Level(ctx, by, name)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if level < access.Read {
		http.NotFound(rw, r)
		return
	}
	items, err := w.Catalog.Items(ctx, []string{name})
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if len(items) == 0 {
		http.NotFound(rw, r)
		return
	}
	label, value := "pub", "v"+items[0].Latest
	if kind == "d" {
		label, value = "downloads", compact(items[0].Downloads)+"/month"
	}

	h := rw.Header()
	h.Set("Content-Type", "image/svg+xml; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "private, max-age=300")
	fmt.Fprint(rw, badgeSVG(label, value))
}

// badgeSVG draws a badge of the familiar two-part shape. The width of the
// text is estimated, since the server cannot measure it.
func badgeSVG(label, value string) string {
	width := func(s string) int {
		w := 0.0
		for _, c := range s {
			switch {
			case strings.ContainsRune("iljI.,:;|!'", c):
				w += 3.3
			case strings.ContainsRune("mwMW", c):
				w += 9.4
			case c >= 'A' && c <= 'Z':
				w += 7.6
			default:
				w += 6.4
			}
		}
		return int(w) + 12
	}
	lw, vw := width(label), width(value)
	label, value = html.EscapeString(label), html.EscapeString(value)
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%[1]d" height="20" role="img" aria-label="%[4]s: %[5]s">`+
		`<title>%[4]s: %[5]s</title>`+
		`<clipPath id="r"><rect width="%[1]d" height="20" rx="3"/></clipPath>`+
		`<g clip-path="url(#r)"><rect width="%[2]d" height="20" fill="#555"/><rect x="%[2]d" width="%[3]d" height="20" fill="#1967d2"/></g>`+
		`<g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" font-size="11">`+
		`<text x="%[6]d" y="14">%[4]s</text><text x="%[7]d" y="14">%[5]s</text></g></svg>`,
		lw+vw, lw, vw, label, value, lw/2, lw+vw/2)
}
