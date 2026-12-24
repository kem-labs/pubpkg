package markdown

import (
	"strings"
	"testing"
)

func render(src, repo string) string { return string(Render(src, Options{Repository: repo})) }

func TestRendersMarkdown(t *testing.T) {
	got := render("# Title\n\nSome *text* and `code`.\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n- [x] done\n- [ ] todo\n\n~~old~~ https://example.com\n", "")
	for _, want := range []string{
		`<h1 id="title">Title</h1>`, `<em>text</em>`, `<code>code</code>`, `<table>`, `<td>1</td>`,
		`type="checkbox"`, `<del>old</del>`, `href="https://example.com"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestHighlightsCode(t *testing.T) {
	got := render("```dart\nvoid main() { print('hi'); }\n```\n\n```\nplain\n```\n", "")
	if !strings.Contains(got, `class="chroma"`) || !strings.Contains(got, `<span class="kt">void</span>`) {
		t.Errorf("no highlighting:\n%s", got)
	}
	// Classes, not inline colours: the pages forbid inline styles.
	if strings.Contains(got, "style=") {
		t.Errorf("inline style:\n%s", got)
	}
	if !strings.Contains(got, "plain") {
		t.Errorf("plain block lost:\n%s", got)
	}

	code := string(Code("import 'dart:io';\n", "dart"))
	if !strings.Contains(code, `class="chroma"`) || strings.Contains(code, "style=") {
		t.Errorf("Code: %s", code)
	}
	if got := string(Code("<script>alert(1)</script>", "no-such-language")); strings.Contains(got, "<script>") {
		t.Errorf("Code does not escape: %s", got)
	}
}

func TestRemovesWhatCouldHarm(t *testing.T) {
	for _, src := range []string{
		`<script>alert(1)</script>`,
		`<img src="x" onerror="alert(1)">`,
		`<a href="javascript:alert(1)">x</a>`,
		`[x](javascript:alert(1))`,
		`[x](data:text/html;base64,PHNjcmlwdD4=)`,
		`![x](data:image/svg+xml;base64,PHN2Zz4=)`,
		`<iframe src="https://example.com"></iframe>`,
		`<style>body { display: none }</style>`,
		`<p style="position:fixed">x</p>`,
		`<form action="https://evil.example"><input name="password"></form>`,
		`<object data="x"></object><embed src="x">`,
		`<a href="https://example.com" onclick="alert(1)">x</a>`,
		`<svg onload="alert(1)"></svg>`,
		`<meta http-equiv="refresh" content="0;url=https://evil.example">`,
		`<base href="https://evil.example/">`,
		"```\"><script>alert(1)</script>\ncode\n```",
		`<div class="x" id="y"><span class='a" onmouseover="alert(1)'>x</span></div>`,
		`<a href="vbscript:msgbox(1)">x</a>`,
		`<link rel="stylesheet" href="https://evil.example/x.css">`,
	} {
		got := strings.ToLower(render(src, "https://github.com/o/r"))
		for _, bad := range []string{"<script", "onerror", "javascript:", "data:", "<iframe", "<style", "style=", "<form", "<input name",
			"<object", "<embed", "onclick", "<svg", "onload", "<meta", "<base", "onmouseover=\"", "vbscript:", "<link"} {
			if strings.Contains(got, bad) {
				t.Errorf("%q survives in the rendering of %q:\n%s", bad, src, got)
			}
		}
	}
}

func TestLinksGetSafeAttributes(t *testing.T) {
	got := render("[site](https://example.com/page)", "")
	for _, want := range []string{`href="https://example.com/page"`, `nofollow`, `noreferrer`, `target="_blank"`, `noopener`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestRelativeLinks(t *testing.T) {
	const src = "[doc](doc/guide.md) [top](/CONTRIBUTING.md) [here](#usage) [abs](https://example.com/x) " +
		"![shot](images/shot.png) <img src=\"/logo.png\" width=\"100\"> [mail](mailto:a@example.com)"
	for _, tc := range []struct {
		repo string
		want []string
		not  []string
	}{
		{"https://github.com/acme/widgets", []string{
			`href="https://github.com/acme/widgets/blob/HEAD/doc/guide.md"`,
			`href="https://github.com/acme/widgets/blob/HEAD/CONTRIBUTING.md"`,
			`href="#usage"`, `href="https://example.com/x"`, `href="mailto:a@example.com"`,
			`src="https://raw.githubusercontent.com/acme/widgets/HEAD/images/shot.png"`,
			`src="https://raw.githubusercontent.com/acme/widgets/HEAD/logo.png"`, `width="100"`,
		}, nil},
		{"https://github.com/acme/mono/tree/main/packages/widgets", []string{
			`href="https://github.com/acme/mono/blob/main/packages/widgets/doc/guide.md"`,
			`src="https://raw.githubusercontent.com/acme/mono/main/packages/widgets/images/shot.png"`,
		}, nil},
		{"https://github.com/acme/widgets.git", []string{`href="https://github.com/acme/widgets/blob/HEAD/doc/guide.md"`}, nil},
		{"https://gitlab.example.com/team/sub/widgets", []string{
			`href="https://gitlab.example.com/team/sub/widgets/-/blob/HEAD/doc/guide.md"`,
			`src="https://gitlab.example.com/team/sub/widgets/-/raw/HEAD/images/shot.png"`,
		}, nil},
		{"https://gitlab.com/team/widgets/-/tree/dev/pkg", []string{
			`href="https://gitlab.com/team/widgets/-/blob/dev/pkg/doc/guide.md"`,
			`src="https://gitlab.com/team/widgets/-/raw/dev/pkg/images/shot.png"`,
		}, nil},
		{"https://bitbucket.org/acme/widgets", []string{
			`href="https://bitbucket.org/acme/widgets/src/HEAD/doc/guide.md"`,
			`src="https://bitbucket.org/acme/widgets/raw/HEAD/images/shot.png"`,
		}, nil},
		// Nowhere to point: the links and images lose their targets, the
		// text stays, and what was absolute is untouched.
		{"", []string{`>doc</a>`, `href="#usage"`, `href="https://example.com/x"`, `alt="shot"`},
			[]string{"guide.md", "shot.png", "logo.png", "CONTRIBUTING"}},
		{"https://code.example.com/acme/widgets", []string{`>doc</a>`}, []string{"guide.md", "shot.png"}},
		{"javascript:alert(1)", []string{`>doc</a>`}, []string{"guide.md", "javascript"}},
		{"not a url", []string{`>doc</a>`}, []string{"guide.md"}},
	} {
		got := render(src, tc.repo)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("repository %q: missing %q in\n%s", tc.repo, want, got)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(got, not) {
				t.Errorf("repository %q: %q should be gone from\n%s", tc.repo, not, got)
			}
		}
	}
}

func TestRelativeLinkCannotLeaveTheRepositoryHost(t *testing.T) {
	got := render("[x](//evil.example/a) ![y](//evil.example/b.png) [z](../../../../../../etc)", "https://github.com/acme/widgets")
	// A link that names another host is absolute and is kept as written;
	// one that climbs stays on the repository's host.
	if !strings.Contains(got, `href="https://github.com/`) {
		t.Errorf("climbing link: %s", got)
	}
	if strings.Contains(got, "raw.githubusercontent.com/evil") {
		t.Errorf("host swallowed into a path: %s", got)
	}
}

func TestCSS(t *testing.T) {
	css := CSS()
	for _, want := range []string{".chroma .k {", "@media (prefers-color-scheme: dark)", ":root:not(.light-theme) .chroma .k {", ".dark-theme .chroma .k {"} {
		if !strings.Contains(css, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(css, "background-color") {
		t.Error("the style sheet sets a background")
	}
}

func FuzzRender(f *testing.F) {
	f.Add("# hi\n<script>alert(1)</script>", "https://github.com/a/b")
	f.Add("[x](javascript:alert(1)) ![y](z.png)", "")
	f.Add("<img src=x onerror=alert(1)>", "https://gitlab.com/a/b")
	f.Fuzz(func(t *testing.T, src, repo string) {
		got := strings.ToLower(render(src, repo))
		for _, bad := range []string{"<script", "<iframe", "<style", "<object", "<embed", "<form", "<base", "<meta", "<link"} {
			if strings.Contains(got, bad) {
				t.Fatalf("%q in the rendering of %q", bad, src)
			}
		}
	})
}
