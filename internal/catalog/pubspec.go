// Package catalog derives what the web pages show about packages from what
// was published: a summary of the pubspec, tags to filter by, the name of
// the license, and the search index.
package catalog

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Platforms are the platforms a package can be tagged with, in the order
// they are shown.
var Platforms = []string{"android", "ios", "linux", "macos", "web", "windows"}

// Dependency is one entry of a pubspec's dependencies.
type Dependency struct {
	Name string
	// Constraint is the version constraint, or a word for where the package
	// comes from, such as "sdk: flutter" or "git".
	Constraint string
	// SDK is set for a package that comes with an SDK, such as flutter.
	SDK string
}

// Summary is the part of a pubspec that the pages use.
type Summary struct {
	Name         string
	Description  string
	Homepage     string
	Repository   string
	IssueTracker string
	// Documentation is where the pubspec says the documentation is.
	Documentation string
	Funding       []string
	Topics        []string
	Dependencies  []Dependency
	// DartSDK is the constraint on the Dart SDK, as written.
	DartSDK string
	// Flutter says that the package needs the Flutter SDK.
	Flutter bool
	// Plugin says that the package is a Flutter plugin, and PluginPlatforms
	// lists the platforms it implements.
	Plugin          bool
	PluginPlatforms []string
	// DeclaredPlatforms is the pubspec's own "platforms" list.
	DeclaredPlatforms []string
}

// str returns v if it is a string.
func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// known keeps the names that are platforms, in display order.
func known(names []string) []string {
	var out []string
	for _, p := range Platforms {
		if slices.Contains(names, p) {
			out = append(out, p)
		}
	}
	return out
}

// Summarize reads a pubspec in the JSON form the registry stores. A pubspec
// that does not parse, or a field of an unexpected type, gives empty fields:
// the pages must still render for a package whose pubspec is odd.
func Summarize(pubspec json.RawMessage) Summary {
	var doc map[string]any
	if json.Unmarshal(pubspec, &doc) != nil {
		return Summary{}
	}
	s := Summary{
		Name:          str(doc["name"]),
		Description:   str(doc["description"]),
		Homepage:      str(doc["homepage"]),
		Repository:    str(doc["repository"]),
		IssueTracker:  str(doc["issue_tracker"]),
		Documentation: str(doc["documentation"]),
	}
	list := func(v any) []string {
		var out []string
		items, _ := v.([]any)
		for _, item := range items {
			if text := str(item); text != "" {
				out = append(out, text)
			}
		}
		return out
	}
	s.Funding = list(doc["funding"])
	for _, topic := range list(doc["topics"]) {
		s.Topics = append(s.Topics, strings.ToLower(topic))
	}

	env := object(doc["environment"])
	s.DartSDK = str(env["sdk"])
	_, s.Flutter = env["flutter"]

	deps := object(doc["dependencies"])
	for _, name := range keys(deps) {
		d := Dependency{Name: name}
		switch v := deps[name].(type) {
		case string:
			d.Constraint = strings.TrimSpace(v)
		case map[string]any:
			switch {
			case str(v["sdk"]) != "":
				d.SDK = str(v["sdk"])
				d.Constraint = "sdk: " + d.SDK
			case v["git"] != nil:
				d.Constraint = "git"
			case v["path"] != nil:
				d.Constraint = "path"
			default:
				d.Constraint = str(v["version"])
			}
		}
		if d.Constraint == "" {
			d.Constraint = "any"
		}
		if d.SDK == "flutter" {
			s.Flutter = true
		}
		s.Dependencies = append(s.Dependencies, d)
	}

	if plugin, ok := object(doc["flutter"])["plugin"]; ok {
		s.Plugin, s.Flutter = true, true
		s.PluginPlatforms = known(keys(object(object(plugin)["platforms"])))
	}
	s.DeclaredPlatforms = known(keys(object(doc["platforms"])))
	return s
}

var firstVersion = regexp.MustCompile(`(\d+)\.(\d+)`)

// MinSDK returns the lowest Dart SDK a constraint such as ">=3.5.0 <4.0.0"
// or "^3.5.0" allows, as "3.5"; empty if the constraint names none.
func MinSDK(constraint string) string {
	c := strings.TrimSpace(constraint)
	if c == "" || c == "any" || strings.HasPrefix(c, "<") {
		return ""
	}
	return firstVersion.FindString(c)
}

// Libraries that only exist on some platforms. A package whose own
// libraries import one of them is taken not to work elsewhere.
var (
	webOnly    = []string{"html", "js", "js_util", "js_interop", "js_interop_unsafe", "indexed_db", "svg", "web_audio", "web_gl", "web_sql"}
	nativeOnly = []string{"io", "ffi", "isolate", "cli", "mirrors", "developer"}
)

// PlatformsOf returns the platforms a version supports, in display order.
// What the pubspec declares wins; a plugin supports what it implements; any
// other Flutter package runs wherever Flutter does. A Dart package is judged
// by the dart: libraries it imports, which is only known if the archive was
// analyzed; without that the answer is nil, meaning unknown.
func PlatformsOf(s Summary, imports []string, analyzed bool) []string {
	switch {
	case len(s.DeclaredPlatforms) > 0:
		return s.DeclaredPlatforms
	case s.Plugin:
		return s.PluginPlatforms
	case !analyzed:
		return nil
	}
	uses := func(libs []string) bool {
		return slices.ContainsFunc(imports, func(lib string) bool { return slices.Contains(libs, lib) })
	}
	web, native := uses(webOnly), uses(nativeOnly)
	var out []string
	for _, p := range Platforms {
		// A package that imports both kinds usually chooses between them
		// with conditional imports, and runs everywhere.
		if (p == "web" && native && !web) || (p != "web" && web && !native) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// SDKsOf returns the SDKs a version can be used with: a package that needs
// Flutter only with Flutter, any other with both.
func SDKsOf(s Summary) []string {
	if s.Flutter {
		return []string{"flutter"}
	}
	return []string{"dart", "flutter"}
}

// tagValue makes a value safe to be part of a tag: lower case, no spaces.
func tagValue(v string) string {
	return strings.Join(strings.Fields(strings.ToLower(v)), "-")
}

// Tags returns the tags of a package, given the summary of its latest
// version, that version's platforms, the name of its license and the people
// who uploaded any of its versions.
func Tags(s Summary, platforms []string, license string, uploaders []string) []string {
	var tags []string
	add := func(kind, value string) {
		if value = tagValue(value); value != "" {
			tags = append(tags, kind+":"+value)
		}
	}
	for _, sdk := range SDKsOf(s) {
		add("sdk", sdk)
	}
	for _, p := range platforms {
		add("platform", p)
	}
	for _, topic := range s.Topics {
		add("topic", topic)
	}
	for _, d := range s.Dependencies {
		add("dependency", d.Name)
	}
	for _, u := range uploaders {
		add("uploader", u)
	}
	add("license", license)
	if s.Plugin {
		add("is", "plugin")
	}
	sort.Strings(tags)
	return slices.Compact(tags)
}

// tagKinds are the kinds of tag a search may filter by.
var tagKinds = []string{"sdk", "platform", "topic", "dependency", "uploader", "license", "is"}

// ParseQuery splits what was typed into the search box into free text and
// tags. A word such as "sdk:flutter" is a tag; everything else is text.
func ParseQuery(q string) (text string, tags []string) {
	var words []string
	for _, word := range strings.Fields(q) {
		kind, value, ok := strings.Cut(word, ":")
		if ok && value != "" && slices.Contains(tagKinds, strings.ToLower(kind)) {
			if tag := strings.ToLower(word); !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
			continue
		}
		words = append(words, word)
	}
	return strings.Join(words, " "), tags
}

// FormatQuery is the inverse of ParseQuery: tags first, then the text.
func FormatQuery(text string, tags []string) string {
	return strings.TrimSpace(strings.Join(tags, " ") + " " + text)
}

// ToggleTag returns q with the tag added if it was absent and removed if it
// was present.
func ToggleTag(q, tag string) string {
	text, tags := ParseQuery(q)
	if i := slices.Index(tags, tag); i >= 0 {
		tags = slices.Delete(tags, i, i+1)
	} else {
		tags = append(tags, tag)
	}
	return FormatQuery(text, tags)
}
