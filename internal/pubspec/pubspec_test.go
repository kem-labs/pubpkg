package pubspec

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func decode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("JSON output is invalid: %v\n%s", err, raw)
	}
	return m
}

func TestParseTypicalPubspec(t *testing.T) {
	p, err := Parse([]byte(`
name: my_package
description: A <b>useful</b> package & more.
version: 1.2.3-beta.1+4
homepage: https://example.com
environment:
  sdk: ^3.0.0
  flutter: ">=3.10.0"
dependencies:
  flutter:
    sdk: flutter
  http: ^1.2.0
  internal_ui:
    hosted: https://pub.example.com
    version: ^2.0.0
  any_version:
dev_dependencies:
  test: any
flutter:
  uses-material-design: true
  assets:
    - assets/logo.png
`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "my_package" || p.Version.String() != "1.2.3-beta.1+4" {
		t.Errorf("Name = %q, Version = %q", p.Name, p.Version)
	}

	got := decode(t, p.JSON)
	want := map[string]any{
		"name":        "my_package",
		"description": "A <b>useful</b> package & more.",
		"version":     "1.2.3-beta.1+4",
		"homepage":    "https://example.com",
		"environment": map[string]any{"sdk": "^3.0.0", "flutter": ">=3.10.0"},
		"dependencies": map[string]any{
			"flutter":     map[string]any{"sdk": "flutter"},
			"http":        "^1.2.0",
			"internal_ui": map[string]any{"hosted": "https://pub.example.com", "version": "^2.0.0"},
			"any_version": nil,
		},
		"dev_dependencies": map[string]any{"test": "any"},
		"flutter": map[string]any{
			"uses-material-design": true,
			"assets":               []any{"assets/logo.png"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("JSON\n got %v\nwant %v", got, want)
	}
	if strings.Contains(string(p.JSON), `\u003c`) {
		t.Errorf("JSON escapes HTML characters: %s", p.JSON)
	}
}

func TestScalarTypesFollowDart(t *testing.T) {
	p, err := Parse([]byte(`
name: pkg
version: 1.0.0
a_date: 2001-12-14
a_timestamp: 2001-12-14t21:59:43.10-05:00
int: 42
negative: -7
plus: +7
hex: 0x1F
octal: 0o17
underscores: 1_000
binary: 0b11
leading_zero: 0777
float: 1.0
exponent: 1e3
dot_five: .5
inf: .inf
nan: .NaN
yes_word: yes
on_word: on
true_word: true
True_word: True
null_tilde: ~
null_word: null
empty:
quoted_number: "42"
quoted_bool: 'true'
tagged: !!str 12
"<<": literal merge key
multi: |
  line one
  line two
`))
	if err != nil {
		t.Fatal(err)
	}
	raw := string(p.JSON)
	got := decode(t, p.JSON)

	want := map[string]any{
		"a_date":        "2001-12-14",
		"a_timestamp":   "2001-12-14t21:59:43.10-05:00",
		"int":           float64(42),
		"negative":      float64(-7),
		"plus":          float64(7),
		"hex":           float64(31),
		"octal":         float64(15),
		"underscores":   "1_000",
		"binary":        "0b11",
		"leading_zero":  float64(777),
		"float":         float64(1),
		"exponent":      float64(1000),
		"dot_five":      0.5,
		"inf":           ".inf",
		"nan":           ".NaN",
		"yes_word":      "yes",
		"on_word":       "on",
		"true_word":     true,
		"True_word":     true,
		"null_tilde":    nil,
		"null_word":     nil,
		"empty":         nil,
		"quoted_number": "42",
		"quoted_bool":   "true",
		"tagged":        "12",
		"<<":            "literal merge key",
		"multi":         "line one\nline two\n",
	}
	for key, w := range want {
		if g, ok := got[key]; !ok || !reflect.DeepEqual(g, w) {
			t.Errorf("%s = %#v, want %#v", key, g, w)
		}
	}
	// The text of a float is preserved.
	if !strings.Contains(raw, `"float":1.0`) {
		t.Errorf("1.0 was not kept as written: %s", raw)
	}
}

func TestAliasesAreExpanded(t *testing.T) {
	p, err := Parse([]byte(`
name: pkg
version: 1.0.0
base: &base
  sdk: ^3.0.0
environment: *base
`))
	if err != nil {
		t.Fatal(err)
	}
	got := decode(t, p.JSON)
	if !reflect.DeepEqual(got["environment"], map[string]any{"sdk": "^3.0.0"}) {
		t.Errorf("environment = %v", got["environment"])
	}
}

func TestRejects(t *testing.T) {
	valid := "name: pkg\nversion: 1.0.0\n"
	cases := map[string]struct{ input, wantErr string }{
		"empty":                  {"", "empty"},
		"only comments":          {"# nothing\n", "empty"},
		"not a mapping":          {"- a\n- b\n", "must be a mapping"},
		"scalar document":        {"just text\n", "must be a mapping"},
		"malformed":              {"name: [unclosed\n", "not valid YAML"},
		"invalid utf-8":          {"name: pkg\xff\nversion: 1.0.0\n", "UTF-8"},
		"no name":                {"version: 1.0.0\n", `missing the "name"`},
		"null name":              {"name:\nversion: 1.0.0\n", `missing the "name"`},
		"numeric name":           {"name: 42\nversion: 1.0.0\n", `"name" must be a string`},
		"uppercase name":         {"name: MyPackage\nversion: 1.0.0\n", "not valid"},
		"hyphenated name":        {"name: my-package\nversion: 1.0.0\n", "not valid"},
		"name starts with digit": {"name: 2fast\nversion: 1.0.0\n", "not valid"},
		"name with dot":          {"name: a.b\nversion: 1.0.0\n", "not valid"},
		"name with slash":        {"name: ../etc\nversion: 1.0.0\n", "not valid"},
		"name with space":        {"name: 'a b'\nversion: 1.0.0\n", "not valid"},
		"empty name":             {"name: ''\nversion: 1.0.0\n", "not valid"},
		"unicode name":           {"name: pakét\nversion: 1.0.0\n", "not valid"},
		"reserved word":          {"name: class\nversion: 1.0.0\n", "reserved word"},
		"long name":              {"name: " + strings.Repeat("a", 65) + "\nversion: 1.0.0\n", "longer than 64"},
		"no version":             {"name: pkg\n", `missing the "version"`},
		"float version":          {"name: pkg\nversion: 1.0\n", `"version" must be a string`},
		"int version":            {"name: pkg\nversion: 1\n", `"version" must be a string`},
		"two-part version":       {"name: pkg\nversion: '1.0'\n", "is not valid"},
		"v-prefixed version":     {"name: pkg\nversion: v1.0.0\n", "is not valid"},
		"duplicate key":          {valid + "name: other\n", `duplicate key "name"`},
		"nested duplicate key":   {valid + "dependencies:\n  a: ^1.0.0\n  a: ^2.0.0\n", `duplicate key "a"`},
		"complex key":            {valid + "? [a, b]\n: value\n", "key must be a plain value"},
		"dependencies list":      {valid + "dependencies:\n  - http\n", `"dependencies" must be a mapping`},
		"dependency number":      {valid + "dependencies:\n  http: 1\n", "dependencies.http must be"},
		"dependency list":        {valid + "dev_dependencies:\n  http: [1]\n", "dev_dependencies.http must be"},
		"description mapping":    {valid + "description:\n  a: b\n", `"description" must be a string`},
		"environment string":     {valid + "environment: sdk\n", `"environment" must be a mapping`},
	}
	for name, c := range cases {
		p, err := Parse([]byte(c.input))
		if err == nil {
			t.Errorf("%s: accepted as %s", name, p.JSON)
			continue
		}
		if !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: error %q does not mention %q", name, err, c.wantErr)
		}
	}
}

func TestLongestNameIsAccepted(t *testing.T) {
	if _, err := Parse([]byte("name: " + strings.Repeat("a", 64) + "\nversion: 1.0.0\n")); err != nil {
		t.Error(err)
	}
}

func TestAliasBombIsRejectedQuickly(t *testing.T) {
	// Each level refers to the previous one nine times: 9^12 nodes if fully
	// expanded.
	var b strings.Builder
	b.WriteString("name: pkg\nversion: 1.0.0\nl0: &l0 [x, x, x, x, x, x, x, x, x]\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&b, "l%d: &l%d [", i, i)
		for j := 0; j < 9; j++ {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*l%d", i-1)
		}
		b.WriteString("]\n")
	}
	_, err := Parse([]byte(b.String()))
	if err == nil {
		t.Fatal("an exponentially expanding document was accepted")
	}
	if !strings.Contains(err.Error(), "too large") && !strings.Contains(err.Error(), "not valid YAML") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestDeepNestingIsRejected(t *testing.T) {
	doc := "name: pkg\nversion: 1.0.0\ndeep: " + strings.Repeat("[", 200) + strings.Repeat("]", 200) + "\n"
	if _, err := Parse([]byte(doc)); err == nil {
		t.Error("a 200-level nested document was accepted")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("name: pkg\nversion: 1.0.0\n"))
	f.Add([]byte("name: pkg\nversion: 1.0.0\na: &a [1, 2]\nb: *a\n"))
	f.Add([]byte("? [a]\n: b\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := Parse(data)
		if err != nil {
			return
		}
		if !json.Valid(p.JSON) {
			t.Fatalf("accepted pubspec produced invalid JSON: %s", p.JSON)
		}
		var m map[string]any
		if err := json.Unmarshal(p.JSON, &m); err != nil {
			t.Fatal(err)
		}
		if m["name"] != p.Name || m["version"] != p.Version.String() {
			t.Fatalf("JSON name/version disagree with the parsed fields: %s", p.JSON)
		}
	})
}
