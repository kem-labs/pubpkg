package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kem-labs/pubpkg/internal/markdown"
)

// Site is how the pages present this server: its name, its logo and
// colours, and where to find replacements for the built-in templates and
// files.
type Site struct {
	// Title names the server in the header and in page titles. Empty means
	// "pubpkg".
	Title string
	// Tagline is the sentence under the search box of the start page.
	Tagline string
	// LogoFile is an image shown in place of the built-in mark and the
	// title: an SVG, PNG, JPEG or WebP file.
	LogoFile string
	// Colors replaces colours of the pages. The keys are those of
	// BrandColors; the values are CSS hex colours such as "#1967d2".
	Colors map[string]string
	// TemplatesDir holds templates that replace built-in ones of the same
	// name, such as layout.html.
	TemplatesDir string
	// StaticDir holds files that are served under /static/ in place of, or
	// in addition to, the built-in ones.
	StaticDir string
	// Version is this server's version, shown in the footer.
	Version string
}

// BrandColors maps the names that Site.Colors accepts to the custom
// properties of the style sheet that they set.
var BrandColors = map[string][]string{
	"primary":      {"--link-light", "--button-bg"}, // links and buttons on a light background
	"primary_dark": {"--link-dark"},                 // links on a dark background
	"header":       {"--header-bg"},                 // the bar at the top
	"banner":       {"--banner-bg"},                 // the band with the search box
	"footer":       {"--footer-bg"},
}

var hexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// ValidColor reports whether s can be used as a colour in Site.Colors.
func ValidColor(s string) bool { return hexColor.MatchString(s) }

// logoTypes are the kinds of image a logo may be.
var logoTypes = map[string]string{
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
}

// templateNames are the templates a page is made of besides its own.
var sharedTemplates = []string{"layout.html", "partials.html"}

// pageNames are the pages; each has a template of the same name.
var pageNames = []string{"login", "account", "home", "packages", "package", "error", "help", "admin", "device"}

// siteView is what the layout needs to know about the site.
type siteView struct {
	Title, Tagline, Version string
	// Logo says that there is a logo image; Branded that there is a
	// brand.css.
	Logo, Branded bool
	// Assets changes whenever a static file does, so that browsers fetch
	// the new one.
	Assets string
}

// assets is what Load prepares.
type assets struct {
	pages    map[string]*template.Template
	view     siteView
	brandCSS []byte
	logo     []byte
	logoType string
	static   http.Handler
}

// Load reads the templates and the site's own files. It reports a template
// that does not parse or a file that cannot be used, so that a mistake in
// an override stops the server at start-up instead of breaking a page later.
func (w *Web) Load() error {
	a := &assets{pages: map[string]*template.Template{}}
	site := w.Site
	a.view = siteView{Title: site.Title, Tagline: site.Tagline, Version: site.Version}
	if a.view.Title == "" {
		a.view.Title = "pubpkg"
	}
	if a.view.Tagline == "" {
		a.view.Tagline = "The package repository of this team, for Dart and Flutter."
	}
	if a.view.Version == "" {
		a.view.Version = "dev"
	}
	stamp := sha256.New()

	read := func(name string) (string, error) {
		if site.TemplatesDir != "" {
			data, err := os.ReadFile(filepath.Join(site.TemplatesDir, name))
			if err == nil {
				return string(data), nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return "", fmt.Errorf("template %s: %w", name, err)
			}
		}
		data, err := templateFS.ReadFile("templates/" + name)
		return string(data), err
	}
	for _, page := range pageNames {
		t := template.New(page).Funcs(templateFuncs)
		for _, name := range append([]string{page + ".html"}, sharedTemplates...) {
			text, err := read(name)
			if err != nil {
				return err
			}
			if _, err := t.Parse(text); err != nil {
				return fmt.Errorf("template %s: %w", name, err)
			}
			stamp.Write([]byte(text))
		}
		if t.Lookup("layout") == nil || t.Lookup("main") == nil {
			return fmt.Errorf(`template %s.html: the page needs the templates "layout" and "main"`, page)
		}
		a.pages[page] = t
	}

	// Colours, in a fixed order so that the file is the same every time.
	var css strings.Builder
	for _, name := range []string{"primary", "primary_dark", "header", "banner", "footer"} {
		value, ok := site.Colors[name]
		if !ok || value == "" {
			continue
		}
		if !ValidColor(value) {
			return fmt.Errorf("colour %s: %q is not a hex colour such as #1967d2", name, value)
		}
		for _, property := range BrandColors[name] {
			fmt.Fprintf(&css, "  %s: %s;\n", property, value)
		}
	}
	for name := range site.Colors {
		if _, ok := BrandColors[name]; !ok {
			return fmt.Errorf("colour %q is not one that can be set", name)
		}
	}
	if css.Len() > 0 {
		a.brandCSS = []byte(":root {\n" + css.String() + "}\n")
		a.view.Branded = true
		stamp.Write(a.brandCSS)
	}

	if site.LogoFile != "" {
		kind, ok := logoTypes[strings.ToLower(filepath.Ext(site.LogoFile))]
		if !ok {
			return fmt.Errorf("logo %s: the file must be an .svg, .png, .jpg or .webp image", site.LogoFile)
		}
		data, err := os.ReadFile(site.LogoFile)
		if err != nil {
			return fmt.Errorf("logo: %w", err)
		}
		a.logo, a.logoType, a.view.Logo = data, kind, true
		stamp.Write(data)
	}

	embedded, _ := fs.Sub(staticFS, "static")
	a.static = http.FileServerFS(embedded)
	fs.WalkDir(embedded, ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := fs.ReadFile(embedded, name)
			stamp.Write(data)
		}
		return nil
	})
	if site.StaticDir != "" {
		info, err := os.Stat(site.StaticDir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("static directory %s is not a directory that can be read", site.StaticDir)
		}
		// Files there can change while the server runs; the start time of
		// the process is not available here, so the directory's name and
		// time of change stand in for its contents.
		stamp.Write([]byte(site.StaticDir + info.ModTime().String()))
	}
	stamp.Write([]byte(markdown.CSS()))
	a.view.Assets = hex.EncodeToString(stamp.Sum(nil))[:10]
	w.assets = a
	return nil
}

// static serves the files under /static/: the site's own first, then the
// generated ones, then those built in.
func (w *Web) staticFile(rw http.ResponseWriter, r *http.Request) {
	h := rw.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	// A file that is opened on its own, such as an SVG logo, may not run
	// script or load anything.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	// The pages name these files with a query that changes when they do.
	h.Set("Cache-Control", "public, max-age=3600")

	name := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/static/"))[1:]
	write := func(kind string, body []byte) {
		h.Set("Content-Type", kind)
		rw.Write(body)
	}
	if name == "" {
		// Not a list of the files.
		http.NotFound(rw, r)
		return
	}
	if dir := w.Site.StaticDir; dir != "" {
		// http.Dir refuses names that would leave the directory.
		if f, err := http.Dir(dir).Open(name); err == nil {
			defer f.Close()
			if info, err := f.Stat(); err == nil && !info.IsDir() {
				if kind := mime.TypeByExtension(path.Ext(name)); kind != "" {
					h.Set("Content-Type", kind)
				}
				http.ServeContent(rw, r, name, info.ModTime(), f)
				return
			}
		}
	}
	switch {
	case name == "highlight.css":
		write("text/css; charset=utf-8", []byte(markdown.CSS()))
	case name == "brand.css" && w.assets.brandCSS != nil:
		write("text/css; charset=utf-8", w.assets.brandCSS)
	case name == "brand/logo" && w.assets.logo != nil:
		write(w.assets.logoType, w.assets.logo)
	default:
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + name
		w.assets.static.ServeHTTP(rw, r2)
	}
}
