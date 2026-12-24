// Package markdown turns the Markdown that packages bring (READMEs,
// changelogs, examples) into HTML that is safe to put in a page.
//
// The text comes from whoever published the package, so the result is
// sanitised: scripts, styles, frames and event handlers are removed, and
// links can only lead to web pages and mail addresses.
package markdown

import (
	"bytes"
	"html/template"
	"io"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
	xhtml "golang.org/x/net/html"
)

// Options says how to render one document.
type Options struct {
	// Repository is the URL of the package's source repository. Relative
	// links and images are taken to point into it. Without one, or with one
	// on a host whose layout is not known, they are removed, because they
	// would otherwise point at pages of this server that do not exist.
	Repository string
}

var (
	engine = goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
			highlighting.NewHighlighting(
				highlighting.WithFormatOptions(chromahtml.WithClasses(true)),
				// Without a style the highlighter writes colours inline.
				highlighting.WithStyle("github"),
			),
		),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		// HTML in the source is kept here and cleaned by the sanitiser.
		goldmark.WithRendererOptions(html.WithUnsafe()),
	)

	sanitiser = newSanitiser()
	formatter = chromahtml.New(chromahtml.WithClasses(true))
)

var (
	classNames = regexp.MustCompile(`^[a-zA-Z0-9 _-]+$`)
	alignment  = regexp.MustCompile(`(?i)^(left|right|center|justify)$`)
	dimension  = regexp.MustCompile(`^[0-9]+%?$`)
	identifier = regexp.MustCompile(`^[a-zA-Z0-9_:.-]+$`)
)

func newSanitiser() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	// What the highlighter and GitHub-style Markdown produce.
	p.AllowAttrs("class").Matching(classNames).OnElements("pre", "code", "span", "div", "input", "li", "ul")
	p.AllowAttrs("id").Matching(identifier).OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowAttrs("align").Matching(alignment).OnElements("p", "div", "img", "td", "th", "h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowAttrs("width", "height").Matching(dimension).OnElements("img")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")
	p.AllowURLSchemes("http", "https", "mailto")
	p.RequireNoFollowOnLinks(true)
	p.RequireNoReferrerOnLinks(true)
	p.AddTargetBlankToFullyQualifiedLinks(true)
	return p
}

// Render returns src as sanitised HTML.
func Render(src string, o Options) template.HTML {
	var raw bytes.Buffer
	if err := engine.Convert([]byte(src), &raw); err != nil {
		// Writing to a buffer does not fail; show the text if it does.
		return template.HTML("<pre>" + template.HTMLEscapeString(src) + "</pre>")
	}
	clean := sanitiser.SanitizeReader(&raw)
	return template.HTML(relink(clean.Bytes(), newBase(o.Repository)))
}

// Code returns source code as a highlighted block. An unknown language is
// shown as plain text.
func Code(src, language string) template.HTML {
	lexer := lexers.Get(language)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	var out bytes.Buffer
	tokens, err := chroma.Coalesce(lexer).Tokenise(nil, src)
	if err == nil {
		err = formatter.Format(&out, styles.Fallback, tokens)
	}
	if err != nil {
		return template.HTML(`<pre class="chroma"><code>` + template.HTMLEscapeString(src) + `</code></pre>`)
	}
	return template.HTML(out.String())
}

// ---- relative links ----

// base is where relative links and images of a document lead.
type base struct {
	links, images *url.URL
}

// newBase works out where files of a repository are shown and served. It
// knows GitHub, GitLab (also self-hosted, by its name) and Bitbucket.
func newBase(repository string) *base {
	u, err := url.Parse(strings.TrimSpace(repository))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) < 2 || parts[0] == "" {
		return nil
	}
	at := func(format string, args ...string) *url.URL {
		for _, a := range args {
			format = strings.Replace(format, "%s", a, 1)
		}
		out, err := url.Parse(format)
		if err != nil {
			return nil
		}
		return out
	}

	switch {
	case host == "github.com" || host == "www.github.com":
		// github.com/owner/repo, optionally /tree/<ref>/<directory>.
		repo, ref, dir := parts[0]+"/"+parts[1], "HEAD", ""
		if len(parts) >= 4 && (parts[2] == "tree" || parts[2] == "blob") {
			ref, dir = parts[3], strings.Join(parts[4:], "/")
		}
		if dir != "" {
			dir += "/"
		}
		return &base{
			links:  at("https://github.com/%s/blob/%s/%s", repo, ref, dir),
			images: at("https://raw.githubusercontent.com/%s/%s/%s", repo, ref, dir),
		}

	case host == "gitlab.com" || strings.HasPrefix(host, "gitlab."):
		// gitlab/<group>/<project>, optionally /-/tree/<ref>/<directory>.
		// Groups nest, so the project is everything before "/-/".
		project, rest, _ := strings.Cut(strings.Join(parts, "/"), "/-/")
		ref, dir := "HEAD", ""
		if sub := strings.Split(rest, "/"); len(sub) >= 2 && (sub[0] == "tree" || sub[0] == "blob") {
			ref, dir = sub[1], strings.Join(sub[2:], "/")
		}
		if dir != "" {
			dir += "/"
		}
		root := u.Scheme + "://" + u.Host + "/" + project
		return &base{
			links:  at("%s/-/blob/%s/%s", root, ref, dir),
			images: at("%s/-/raw/%s/%s", root, ref, dir),
		}

	case host == "bitbucket.org":
		repo, ref, dir := parts[0]+"/"+parts[1], "HEAD", ""
		if len(parts) >= 4 && parts[2] == "src" {
			ref, dir = parts[3], strings.Join(parts[4:], "/")
		}
		if dir != "" {
			dir += "/"
		}
		return &base{
			links:  at("https://bitbucket.org/%s/src/%s/%s", repo, ref, dir),
			images: at("https://bitbucket.org/%s/raw/%s/%s", repo, ref, dir),
		}
	}
	return nil
}

// resolve returns where a link or an image leads, and whether to keep it.
func (b *base) resolve(ref string, image bool) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", false
	}
	if u.Scheme != "" || u.Host != "" {
		return ref, true // already absolute
	}
	if u.Path == "" && !image {
		return ref, true // a place in this document
	}
	if b == nil || b.links == nil || b.images == nil {
		return "", false
	}
	// A path from the root of the repository is still inside it.
	u.Path = strings.TrimLeft(u.Path, "/")
	if image {
		return b.images.ResolveReference(u).String(), true
	}
	return b.links.ResolveReference(u).String(), true
}

// relink rewrites the relative links and images of sanitised HTML.
func relink(doc []byte, b *base) string {
	var out strings.Builder
	z := xhtml.NewTokenizer(bytes.NewReader(doc))
	for {
		switch z.Next() {
		case xhtml.ErrorToken:
			if z.Err() != io.EOF {
				// The sanitiser's output always parses; fail closed.
				return ""
			}
			return out.String()
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			t := z.Token()
			attr, image := "", false
			switch t.Data {
			case "a":
				attr = "href"
			case "img":
				attr, image = "src", true
			}
			if attr != "" {
				kept := t.Attr[:0]
				for _, a := range t.Attr {
					if a.Key == attr {
						resolved, ok := b.resolve(a.Val, image)
						if !ok {
							continue
						}
						a.Val = resolved
					}
					kept = append(kept, a)
				}
				t.Attr = kept
			}
			out.WriteString(t.String())
		default:
			out.Write(z.Raw())
		}
	}
}

// ---- style sheet ----

var cssRule = regexp.MustCompile(`^/\* (.+?) \*/ (.+?) \{ (.*) \}$`)

// rules returns the rules of a highlighting style, one per line, with every
// selector prefixed. The background is left to the page.
func rules(style, prefix string) string {
	var raw bytes.Buffer
	if err := formatter.WriteCSS(&raw, styles.Get(style)); err != nil {
		return ""
	}
	var out strings.Builder
	for _, line := range strings.Split(raw.String(), "\n") {
		m := cssRule.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		var decls []string
		for _, d := range strings.Split(m[3], ";") {
			d = strings.TrimSpace(d)
			if d == "" || strings.HasPrefix(d, "background-color") || strings.HasPrefix(d, "-webkit-text-size-adjust") {
				continue
			}
			decls = append(decls, d)
		}
		if len(decls) == 0 {
			continue
		}
		selectors := strings.Split(m[2], ",")
		for i, s := range selectors {
			selectors[i] = prefix + strings.TrimSpace(s)
		}
		out.WriteString(strings.Join(selectors, ", ") + " { " + strings.Join(decls, "; ") + " }\n")
	}
	return out.String()
}

// CSS returns the style sheet for highlighted code: a light style, and a
// dark one that applies when the page has the class "dark-theme", or when
// the system prefers dark and the page does not have "light-theme".
//
// The dark style does not colour every kind of token that the light one
// does, punctuation for one. Each dark block therefore starts by undoing
// the light colours, or such tokens would be dark on dark.
var CSS = sync.OnceValue(func() string {
	const reset = ".chroma [class] { color: inherit; font-weight: inherit; font-style: inherit }\n"
	system, chosen := ":root:not(.light-theme) ", ".dark-theme "
	return rules("github", "") +
		"@media (prefers-color-scheme: dark) {\n" + system + reset + rules("github-dark", system) + "}\n" +
		chosen + reset + rules("github-dark", chosen)
})
