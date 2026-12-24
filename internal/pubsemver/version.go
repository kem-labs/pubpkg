// Package pubsemver parses and orders package versions the way Dart's
// pub_semver package does.
//
// Pub's rules differ from semver.org in ways that change which version a
// client resolves, so a registry has to follow them exactly:
//
//   - build metadata takes part in ordering and equality ("1.0.0+1" is newer
//     than "1.0.0");
//   - leading zeros are accepted ("01.2.3" equals "1.2.3");
//   - a numeric identifier too large for a 64-bit integer is compared as text.
//
// The behaviour here follows pub_semver 2.2.1 (lib/src/version.dart).
package pubsemver

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Version is a parsed pub version. The zero value is not valid; use Parse.
type Version struct {
	Major, Minor, Patch int64

	pre   []part
	build []part
	text  string
}

// part is one dot-separated identifier of a pre-release or build string.
type part struct {
	numeric bool
	num     int64
	str     string
}

func (p part) String() string {
	if p.numeric {
		return strconv.FormatInt(p.num, 10)
	}
	return p.str
}

// Parse parses text as a complete version. It accepts exactly what
// pub_semver's Version.parse accepts.
func Parse(text string) (Version, error) {
	fail := func() (Version, error) {
		return Version{}, fmt.Errorf("pubsemver: could not parse %q", text)
	}

	rest := text
	var nums [3]int64
	for i := range nums {
		if i > 0 {
			if !strings.HasPrefix(rest, ".") {
				return fail()
			}
			rest = rest[1:]
		}
		n := digitPrefix(rest)
		if n == 0 {
			return fail()
		}
		v, err := strconv.ParseInt(rest[:n], 10, 64)
		if err != nil {
			return fail()
		}
		nums[i] = v
		rest = rest[n:]
	}

	var pre, build string
	if strings.HasPrefix(rest, "-") {
		n := identifiersPrefix(rest[1:])
		if n == 0 {
			return fail()
		}
		pre = rest[1 : 1+n]
		rest = rest[1+n:]
	}
	if strings.HasPrefix(rest, "+") {
		n := identifiersPrefix(rest[1:])
		if n == 0 {
			return fail()
		}
		build = rest[1 : 1+n]
		rest = rest[1+n:]
	}
	if rest != "" {
		return fail()
	}

	return Version{
		Major: nums[0],
		Minor: nums[1],
		Patch: nums[2],
		pre:   splitParts(pre),
		build: splitParts(build),
		text:  text,
	}, nil
}

// MustParse is like Parse but panics on error. It is meant for tests and
// constants.
func MustParse(text string) Version {
	v, err := Parse(text)
	if err != nil {
		panic(err)
	}
	return v
}

func digitPrefix(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

func isIdentifierByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-'
}

// identifiersPrefix returns the length of the longest prefix of s that is a
// dot-separated list of non-empty identifiers, or 0 if s does not start with
// one.
func identifiersPrefix(s string) int {
	end := 0
	i := 0
	for {
		start := i
		for i < len(s) && isIdentifierByte(s[i]) {
			i++
		}
		if i == start {
			return end
		}
		end = i
		if i >= len(s) || s[i] != '.' {
			return end
		}
		i++
	}
}

func splitParts(text string) []part {
	if text == "" {
		return nil
	}
	fields := strings.Split(text, ".")
	parts := make([]part, len(fields))
	for i, f := range fields {
		parts[i] = part{str: f}
		if digitPrefix(f) == len(f) {
			// A run of digits that overflows int64 stays a string, as in Dart
			// where int.tryParse returns null.
			if n, err := strconv.ParseInt(f, 10, 64); err == nil {
				parts[i] = part{numeric: true, num: n}
			}
		}
	}
	return parts
}

// String returns the text the version was parsed from, including any leading
// zeros.
func (v Version) String() string { return v.text }

// Canonical returns the version with leading zeros removed. Two versions are
// Equal exactly when their canonical strings are identical, so this is the
// value to enforce uniqueness on.
func (v Version) Canonical() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d.%d.%d", v.Major, v.Minor, v.Patch)
	writeParts(&b, '-', v.pre)
	writeParts(&b, '+', v.build)
	return b.String()
}

func writeParts(b *strings.Builder, sep byte, parts []part) {
	for i, p := range parts {
		if i == 0 {
			b.WriteByte(sep)
		} else {
			b.WriteByte('.')
		}
		b.WriteString(p.String())
	}
}

// PreRelease returns the pre-release identifiers joined with dots, or "".
func (v Version) PreRelease() string { return joinParts(v.pre) }

// Build returns the build identifiers joined with dots, or "".
func (v Version) Build() string { return joinParts(v.build) }

func joinParts(parts []part) string {
	s := make([]string, len(parts))
	for i, p := range parts {
		s[i] = p.String()
	}
	return strings.Join(s, ".")
}

// IsPreRelease reports whether the version has a pre-release string.
func (v Version) IsPreRelease() bool { return len(v.pre) > 0 }

// Compare returns -1, 0 or 1 if v is older than, equal to or newer than o.
func (v Version) Compare(o Version) int {
	if c := compareInt(v.Major, o.Major); c != 0 {
		return c
	}
	if c := compareInt(v.Minor, o.Minor); c != 0 {
		return c
	}
	if c := compareInt(v.Patch, o.Patch); c != 0 {
		return c
	}

	// A pre-release comes before the release it leads up to.
	if !v.IsPreRelease() && o.IsPreRelease() {
		return 1
	}
	if !o.IsPreRelease() && v.IsPreRelease() {
		return -1
	}
	if c := compareParts(v.pre, o.pre); c != 0 {
		return c
	}

	// A build comes after the same version without one.
	if len(v.build) == 0 && len(o.build) > 0 {
		return -1
	}
	if len(o.build) == 0 && len(v.build) > 0 {
		return 1
	}
	return compareParts(v.build, o.build)
}

// Equal reports whether v and o are the same version, ignoring leading zeros.
func (v Version) Equal(o Version) bool { return v.Compare(o) == 0 }

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareParts(a, b []part) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		// A missing part comes before a present one.
		if i >= len(a) {
			return -1
		}
		if i >= len(b) {
			return 1
		}
		x, y := a[i], b[i]
		switch {
		case x.numeric && y.numeric:
			if c := compareInt(x.num, y.num); c != 0 {
				return c
			}
		case x.numeric:
			// Numbers come before strings.
			return -1
		case y.numeric:
			return 1
		default:
			if c := strings.Compare(x.str, y.str); c != 0 {
				return c
			}
		}
	}
	return 0
}

// Prioritize orders versions by how preferable they are: every pre-release
// sorts below every stable release, and within each group newer is higher.
// It matches pub_semver's Version.prioritize.
func Prioritize(a, b Version) int {
	if a.IsPreRelease() && !b.IsPreRelease() {
		return -1
	}
	if !a.IsPreRelease() && b.IsPreRelease() {
		return 1
	}
	return a.Compare(b)
}

// ErrNoVersions is returned by Primary for an empty list.
var ErrNoVersions = errors.New("pubsemver: no versions")

// Primary returns the version to present as "latest": the newest stable
// release, or the newest pre-release when there is no stable release. It
// matches pub_semver's Version.primary.
func Primary(versions []Version) (Version, error) {
	if len(versions) == 0 {
		return Version{}, ErrNoVersions
	}
	primary := versions[0]
	for _, v := range versions[1:] {
		if (!v.IsPreRelease() && primary.IsPreRelease()) ||
			(v.IsPreRelease() == primary.IsPreRelease() && v.Compare(primary) > 0) {
			primary = v
		}
	}
	return primary, nil
}
