package pubsemver

// The cases in this file are adapted from the test suite of Dart's pub_semver
// package (test/version_test.dart, version 2.2.1), which is distributed under
// the BSD 3-Clause license reproduced in LICENSE.pub_semver.

import (
	"errors"
	"reflect"
	"testing"
)

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func TestPrioritize(t *testing.T) {
	// Sorted in order of increasing priority.
	versions := []string{
		"1.0.0-alpha",
		"2.0.0-alpha",
		"1.0.0",
		"1.0.0+build",
		"1.0.1",
		"1.1.0",
		"2.0.0",
	}
	for i, a := range versions {
		for j, b := range versions {
			if got, want := Prioritize(MustParse(a), MustParse(b)), sign(i-j); got != want {
				t.Errorf("Prioritize(%s, %s) = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestCompare(t *testing.T) {
	// Sorted oldest to newest.
	versions := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0-rc.1+build.1",
		"1.0.0",
		"1.0.0+0.3.7",
		"1.3.7+build",
		"1.3.7+build.2.b8f12d7",
		"1.3.7+build.11.e0f985a",
		"2.0.0",
		"2.1.0",
		"2.2.0",
		"2.11.0",
		"2.11.1",
	}
	for i, a := range versions {
		for j, b := range versions {
			va, vb := MustParse(a), MustParse(b)
			if got, want := va.Compare(vb), sign(i-j); got != want {
				t.Errorf("%s.Compare(%s) = %d, want %d", a, b, got, want)
			}
			if got, want := va.Equal(vb), i == j; got != want {
				t.Errorf("%s.Equal(%s) = %v, want %v", a, b, got, want)
			}
		}
	}
}

func TestEquality(t *testing.T) {
	equal := [][2]string{
		{"01.2.3", "1.2.3"},
		{"1.02.3", "1.2.3"},
		{"1.2.03", "1.2.3"},
		{"1.2.3-01", "1.2.3-1"},
		{"1.2.3+01", "1.2.3+1"},
	}
	for _, c := range equal {
		if !MustParse(c[0]).Equal(MustParse(c[1])) {
			t.Errorf("%s should equal %s", c[0], c[1])
		}
	}

	different := [][2]string{
		{"1.0.0-0xA", "1.0.0-10"},
		{"1.0.0+0xFF", "1.0.0+255"},
		{"1.0.0", "1.0.0+1"},
	}
	for _, c := range different {
		if MustParse(c[0]).Equal(MustParse(c[1])) {
			t.Errorf("%s should not equal %s", c[0], c[1])
		}
	}
}

func TestNumericVersusAlphanumericIdentifiers(t *testing.T) {
	// A numeric identifier sorts before an alphanumeric one. "0xA" and "-1"
	// are not numbers.
	ordered := [][2]string{
		{"1.0.0-10", "1.0.0-0xA"},
		{"2.0.0-0", "2.0.0--1"},
	}
	for _, c := range ordered {
		lo, hi := MustParse(c[0]), MustParse(c[1])
		if lo.Compare(hi) != -1 || hi.Compare(lo) != 1 {
			t.Errorf("want %s < %s", c[0], c[1])
		}
	}
}

func TestOverflowingIdentifierIsText(t *testing.T) {
	// 2^63 does not fit in int64, so it is compared as a string and sorts
	// after any number.
	big := MustParse("1.0.0-9223372036854775808")
	small := MustParse("1.0.0-9223372036854775807")
	if small.Compare(big) != -1 {
		t.Errorf("want %s < %s", small, big)
	}
	if got := big.Canonical(); got != "1.0.0-9223372036854775808" {
		t.Errorf("Canonical() = %q", got)
	}
	if _, err := Parse("9223372036854775808.0.0"); err == nil {
		t.Error("a major version that overflows int64 should not parse")
	}
}

func TestParse(t *testing.T) {
	type want struct {
		major, minor, patch int64
		pre, build          string
	}
	valid := map[string]want{
		"0.0.0":                {0, 0, 0, "", ""},
		"12.34.56":             {12, 34, 56, "", ""},
		"1.2.3-alpha.1":        {1, 2, 3, "alpha.1", ""},
		"1.2.3-x.7.z-92":       {1, 2, 3, "x.7.z-92", ""},
		"1.2.3+build.1":        {1, 2, 3, "", "build.1"},
		"1.2.3+x.7.z-92":       {1, 2, 3, "", "x.7.z-92"},
		"1.0.0-rc-1+build-1":   {1, 0, 0, "rc-1", "build-1"},
		"1.0.0-0xA+0xFF":       {1, 0, 0, "0xA", "0xFF"},
		"2.0.0--1+-2":          {2, 0, 0, "-1", "-2"},
		"1.0.0-alpha.1.0xA.-1": {1, 0, 0, "alpha.1.0xA.-1", ""},
	}
	for text, w := range valid {
		v, err := Parse(text)
		if err != nil {
			t.Errorf("Parse(%q): %v", text, err)
			continue
		}
		got := want{v.Major, v.Minor, v.Patch, v.PreRelease(), v.Build()}
		if got != w {
			t.Errorf("Parse(%q) = %+v, want %+v", text, got, w)
		}
		if v.String() != text {
			t.Errorf("Parse(%q).String() = %q", text, v.String())
		}
	}

	numeric := func(parts []part) []bool {
		out := make([]bool, len(parts))
		for i, p := range parts {
			out[i] = p.numeric
		}
		return out
	}
	if got, want := numeric(MustParse("1.0.0-alpha.1.0xA.-1").pre), []bool{false, true, false, false}; !reflect.DeepEqual(got, want) {
		t.Errorf("numeric identifiers = %v, want %v", got, want)
	}

	invalid := []string{
		"",
		"1.0",
		"1a2b3",
		"1.2.3.4",
		"1234",
		"-2.3.4",
		"1.3-pre",
		"1.3+build",
		"1.3+bu?!3ild",
		"1.2.3-",
		"1.2.3+",
		"1.2.3-a..b",
		"1.2.3-a.",
		"1.2.3+a+b",
		"1.2.3 ",
		" 1.2.3",
		"1.2.3\n",
		"v1.2.3",
		"1.2.3-é",
	}
	for _, text := range invalid {
		if v, err := Parse(text); err == nil {
			t.Errorf("Parse(%q) = %v, want an error", text, v)
		}
	}
}

func TestCanonical(t *testing.T) {
	cases := map[string]string{
		"0.0.0":                      "0.0.0",
		"12.34.56":                   "12.34.56",
		"1.2.3-alpha.1":              "1.2.3-alpha.1",
		"1.2.3-x.7.z-92":             "1.2.3-x.7.z-92",
		"1.2.3+build.1":              "1.2.3+build.1",
		"1.2.3-pre+bui":              "1.2.3-pre+bui",
		"001.02.0003-01.dev+pre.002": "1.2.3-1.dev+pre.2",
		"01.02.03-01.dev+pre.02":     "1.2.3-1.dev+pre.2",
	}
	for text, want := range cases {
		v := MustParse(text)
		got := v.Canonical()
		if got != want {
			t.Errorf("%s.Canonical() = %q, want %q", text, got, want)
		}
		if !MustParse(got).Equal(v) {
			t.Errorf("canonical form %q of %q does not parse back to an equal version", got, text)
		}
	}
}

func TestPrimary(t *testing.T) {
	cases := []struct {
		name     string
		versions []string
		want     string
	}{
		{"single", []string{"1.2.3"}, "1.2.3"},
		{"normal", []string{"1.2.3", "1.2.2"}, "1.2.3"},
		{"all prerelease", []string{"1.2.2-dev.1", "1.2.2-dev.2"}, "1.2.2-dev.2"},
		{"later prerelease", []string{"1.2.3", "1.2.3-dev"}, "1.2.3"},
		{"newer prerelease does not win", []string{"1.0.0", "2.0.0-beta"}, "1.0.0"},
		{"build is newer", []string{"1.0.0+1", "1.0.0", "1.0.0+2"}, "1.0.0+2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vs := make([]Version, len(c.versions))
			for i, s := range c.versions {
				vs[i] = MustParse(s)
			}
			got, err := Primary(vs)
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != c.want {
				t.Errorf("Primary(%v) = %s, want %s", c.versions, got, c.want)
			}
		})
	}

	if _, err := Primary(nil); !errors.Is(err, ErrNoVersions) {
		t.Errorf("Primary(nil) error = %v, want ErrNoVersions", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{"1.2.3", "01.02.03-01.dev+pre.02", "1.0.0--1+-2", "1.2", "1.2.3-a..b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		v, err := Parse(text)
		if err != nil {
			return
		}
		if v.String() != text {
			t.Fatalf("String() = %q, want %q", v.String(), text)
		}
		c, err := Parse(v.Canonical())
		if err != nil {
			t.Fatalf("canonical form %q of %q does not parse: %v", v.Canonical(), text, err)
		}
		if !c.Equal(v) {
			t.Fatalf("canonical form %q of %q is not equal to it", v.Canonical(), text)
		}
		if c.Canonical() != v.Canonical() {
			t.Fatalf("Canonical is not idempotent for %q", text)
		}
	})
}
