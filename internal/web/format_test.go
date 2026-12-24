package web

import (
	"strings"
	"testing"
	"time"
)

func TestAgo(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for d, want := range map[time.Duration]string{
		0: "in the last minute", 59 * time.Second: "in the last minute", -time.Hour: "in the last minute",
		time.Minute: "1 minute ago", 59 * time.Minute: "59 minutes ago",
		time.Hour: "1 hour ago", 23 * time.Hour: "23 hours ago",
		day: "1 day ago", 12 * day: "12 days ago", 59 * day: "59 days ago",
		60 * day: "2 months ago", 400 * day: "13 months ago",
		2 * 365 * day: "2 years ago", 3650 * day: "10 years ago",
	} {
		if got := ago(now, now.Add(-d)); got != want {
			t.Errorf("%v ago: %q, want %q", d, got, want)
		}
	}
}

func TestCompact(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0", 7: "7", 999: "999", 1000: "1.00k", 1234: "1.23k", 8489: "8.48k", 12345: "12.3k", 123456: "123k",
		999999: "999k", 1_000_000: "1.00M", 19_150_000: "19.1M", 2_500_000_000: "2.50B",
	} {
		if got := compact(n); got != want {
			t.Errorf("compact(%d) = %q, want %q", n, got, want)
		}
	}
	// The templates hold counts as other kinds of number too.
	if compact(42) != "42" || compact(uint8(9)) != "9" || compact("x") != "0" || compact(nil) != "0" {
		t.Error("compact does not take every kind of integer")
	}
	if plural(1, "version", "versions") != "version" || plural(int64(0), "version", "versions") != "versions" {
		t.Error("plural")
	}
}

func TestSizeAndDict(t *testing.T) {
	for n, want := range map[int64]string{0: "0 bytes", 1023: "1023 bytes", 1024: "1.0 KB", 1536: "1.5 KB", 5 << 20: "5.0 MB"} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q, want %q", n, got, want)
		}
	}
	m, err := dict("a", 1, "b", "two")
	if err != nil || m["a"] != 1 || m["b"] != "two" {
		t.Errorf("dict = %v, %v", m, err)
	}
	if _, err := dict("a"); err == nil {
		t.Error("dict with a name and no value")
	}
	if _, err := dict(1, 2); err == nil {
		t.Error("dict with a name that is not a string")
	}
}

func TestSparkline(t *testing.T) {
	for name, counts := range map[string][]int64{
		"nothing": nil, "one week": {5}, "all zero": make([]int64, 26), "rising": {0, 1, 4, 9, 16, 25}, "huge": {1 << 60, 0, 1 << 62},
	} {
		svg := string(sparkline(counts))
		if !strings.HasPrefix(svg, "<svg") || !strings.HasSuffix(strings.TrimSpace(svg), "</svg>") {
			t.Errorf("%s: not an SVG element: %.60s", name, svg)
		}
		for _, bad := range []string{"NaN", "Inf", "style=", "<script"} {
			if strings.Contains(svg, bad) {
				t.Errorf("%s: the chart has %q", name, bad)
			}
		}
	}
}

func TestSafeNext(t *testing.T) {
	for next, want := range map[string]string{
		"/packages": "/packages", "/packages?q=a&page=2": "/packages?q=a&page=2", "/": "/",
		"": "", "packages": "", "//evil.example": "", `/\evil.example`: "", "https://evil.example": "",
		"/a\r\nSet-Cookie: x": "", "/a\tb": "", "javascript:alert(1)": "",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
}
