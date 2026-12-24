package metatest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func runCatalog(t *testing.T, open func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	ctx := context.Background()

	publish := func(t *testing.T, s meta.Store, pkg, version string, at time.Time) {
		t.Helper()
		if err := s.CreateVersion(ctx, NewVersion(pkg, version, at)); err != nil {
			t.Fatal(err)
		}
	}
	index := func(t *testing.T, s meta.Store, e meta.IndexEntry) {
		t.Helper()
		if e.Latest == "" {
			e.Latest = "1.0.0"
		}
		if err := s.PutIndex(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	search := func(t *testing.T, s meta.Store, q meta.IndexQuery) []string {
		t.Helper()
		names, err := s.SearchIndex(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	same := func(t *testing.T, got, want []string) {
		t.Helper()
		if len(got) == 0 && len(want) == 0 {
			return
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	t.Run("package names", func(t *testing.T) {
		s := open(t)
		names, err := s.ListPackageNames(ctx)
		if err != nil || len(names) != 0 {
			t.Fatalf("empty store: %v, %v", names, err)
		}
		publish(t, s, "zeta", "1.0.0", base)
		publish(t, s, "alpha", "1.0.0", base)
		publish(t, s, "alpha", "1.1.0", base)
		names, err = s.ListPackageNames(ctx)
		if err != nil {
			t.Fatal(err)
		}
		same(t, names, []string{"alpha", "zeta"})
	})

	t.Run("analysis", func(t *testing.T) {
		s := open(t)
		v := NewVersion("pkg", "1.0.0", base)
		v.Example = ""
		if err := s.CreateVersion(ctx, v); err != nil {
			t.Fatal(err)
		}
		done := NewVersion("pkg", "2.0.0", base)
		done.Analyzed, done.Imports, done.License, done.ExamplePath = true, []string{"io"}, "MIT text", "example/main.dart"
		if err := s.CreateVersion(ctx, done); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetVersion(ctx, "pkg", "2.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Analyzed || !reflect.DeepEqual(got.Imports, []string{"io"}) || got.License != "MIT text" || got.ExamplePath != "example/main.dart" {
			t.Fatalf("stored analysis: %+v", got)
		}

		todo, err := s.ListUnanalyzed(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(todo) != 1 || todo[0].Version != "1.0.0" || todo[0].ArchiveKey == "" || todo[0].Readme != "" {
			t.Fatalf("unanalyzed: %+v", todo)
		}
		a := meta.Analysis{Example: "main() {}", ExamplePath: "example/lib/main.dart", License: "BSD", Imports: []string{"ffi", "io"}}
		if err := s.SetAnalysis(ctx, "pkg", "1.0.0", a); err != nil {
			t.Fatal(err)
		}
		got, err = s.GetVersion(ctx, "pkg", "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Analyzed || got.Example != a.Example || got.ExamplePath != a.ExamplePath || got.License != a.License ||
			!reflect.DeepEqual(got.Imports, a.Imports) {
			t.Fatalf("after SetAnalysis: %+v", got)
		}
		if got.Readme != v.Readme {
			t.Fatalf("SetAnalysis changed the readme: %q", got.Readme)
		}
		listed, err := s.ListVersions(ctx, "pkg")
		if err != nil {
			t.Fatal(err)
		}
		if listed[0].License != "" || !reflect.DeepEqual(listed[0].Imports, a.Imports) || listed[0].ExamplePath != a.ExamplePath {
			t.Fatalf("listed version: %+v", listed[0])
		}
		if todo, _ := s.ListUnanalyzed(ctx, 10); len(todo) != 0 {
			t.Fatalf("still unanalyzed: %+v", todo)
		}
		if err := s.SetAnalysis(ctx, "pkg", "9.9.9", a); !errors.Is(err, meta.ErrNotFound) {
			t.Fatalf("unknown version: %v", err)
		}
	})

	t.Run("index round trip", func(t *testing.T) {
		s := open(t)
		if err := s.PutIndex(ctx, meta.IndexEntry{Package: "ghost", Latest: "1.0.0"}); !errors.Is(err, meta.ErrNotFound) {
			t.Fatalf("index of an unknown package: %v", err)
		}
		publish(t, s, "http_client", "1.0.0", base)
		for _, bad := range []meta.IndexEntry{
			{Package: "http_client"},
			{Latest: "1.0.0"},
			{Package: "http_client", Latest: "1.0.0", Tags: []string{"two words"}},
			{Package: "http_client", Latest: "1.0.0", Tags: []string{""}},
		} {
			if err := s.PutIndex(ctx, bad); !errors.Is(err, meta.ErrInvalid) {
				t.Fatalf("PutIndex(%+v): %v", bad, err)
			}
		}
		e := meta.IndexEntry{
			Package: "http_client", Latest: "1.0.0", Description: "Talks to servers.", License: "MIT",
			PublishedAt: base, VersionCount: 1, Tags: []string{"sdk:dart", "topic:network", "sdk:dart"},
			Readme: "A long text about sockets.",
		}
		index(t, s, e)
		got, err := s.GetIndex(ctx, []string{"http_client", "missing"})
		if err != nil {
			t.Fatal(err)
		}
		want := e
		want.Readme, want.Tags = "", []string{"sdk:dart", "topic:network"}
		want.PublishedAt, want.CreatedAt = stored(base), stored(base)
		if len(got) != 1 || !reflect.DeepEqual(got["http_client"], want) {
			t.Fatalf("got %+v\nwant %+v", got, want)
		}

		// Replacing the entry replaces what is searched.
		same(t, search(t, s, meta.IndexQuery{Text: "sockets"}), []string{"http_client"})
		same(t, search(t, s, meta.IndexQuery{Tags: []string{"topic:network"}}), []string{"http_client"})
		e.Readme, e.Tags, e.Latest, e.VersionCount = "Nothing of note.", []string{"sdk:flutter"}, "2.0.0", 2
		index(t, s, e)
		same(t, search(t, s, meta.IndexQuery{Text: "sockets"}), nil)
		same(t, search(t, s, meta.IndexQuery{Tags: []string{"topic:network"}}), nil)
		same(t, search(t, s, meta.IndexQuery{Tags: []string{"sdk:flutter"}}), []string{"http_client"})
		got, _ = s.GetIndex(ctx, []string{"http_client"})
		if got["http_client"].Latest != "2.0.0" || got["http_client"].VersionCount != 2 {
			t.Fatalf("after replacing: %+v", got)
		}
		if got, err := s.GetIndex(ctx, nil); err != nil || len(got) != 0 {
			t.Fatalf("GetIndex(nil): %v, %v", got, err)
		}
	})

	t.Run("search", func(t *testing.T) {
		s := open(t)
		for i, e := range []meta.IndexEntry{
			{Package: "bloc", Description: "State management.", Tags: []string{"sdk:dart", "sdk:flutter"}},
			{Package: "flutter_bloc", Description: "Widgets for bloc.", Tags: []string{"sdk:flutter", "dependency:bloc"}},
			{Package: "blocks", Description: "Building blocks.", Tags: []string{"sdk:dart"}},
			{Package: "superbloc", Description: "Unrelated.", Tags: []string{"sdk:dart"}},
			{Package: "http", Description: "Requests.", Readme: "Works well with bloc and other 100%_odd things.", Tags: []string{"sdk:dart"}},
			{Package: "unindexed"},
		} {
			at := base.Add(time.Duration(i) * time.Hour)
			publish(t, s, e.Package, "1.0.0", at)
			if e.Package == "unindexed" {
				continue
			}
			e.PublishedAt = at
			index(t, s, e)
		}

		// Without text: every indexed package, by name.
		same(t, search(t, s, meta.IndexQuery{}), []string{"bloc", "blocks", "flutter_bloc", "http", "superbloc"})
		// The exact name, then names starting with the text, then the rest.
		got := search(t, s, meta.IndexQuery{Text: "Bloc"})
		if len(got) != 5 || got[0] != "bloc" || got[1] != "blocks" {
			t.Fatalf("search for bloc: %v", got)
		}
		same(t, search(t, s, meta.IndexQuery{Text: "flutter bloc"}), []string{"flutter_bloc"})
		same(t, search(t, s, meta.IndexQuery{Text: "flutter_bloc"}), []string{"flutter_bloc"})
		same(t, search(t, s, meta.IndexQuery{Text: "manag"}), []string{"bloc"})
		same(t, search(t, s, meta.IndexQuery{Text: "nothing-like-this"}), nil)
		// Characters that mean something to the search syntax are only text.
		for _, odd := range []string{`"`, `*`, `bloc" OR "http`, `AND`, `NEAR(`, `%`, `_`, `100%_odd`, `(`, `-bloc`, `a:b`, `^`} {
			if _, err := s.SearchIndex(ctx, meta.IndexQuery{Text: odd}); err != nil {
				t.Fatalf("search for %q: %v", odd, err)
			}
		}
		same(t, search(t, s, meta.IndexQuery{Text: "%"}), nil)
		same(t, search(t, s, meta.IndexQuery{Text: "100%_odd"}), []string{"http"})

		same(t, search(t, s, meta.IndexQuery{Tags: []string{"sdk:flutter"}}), []string{"bloc", "flutter_bloc"})
		same(t, search(t, s, meta.IndexQuery{Tags: []string{"sdk:flutter", "dependency:bloc"}}), []string{"flutter_bloc"})
		same(t, search(t, s, meta.IndexQuery{Text: "bloc", Tags: []string{"dependency:bloc"}}), []string{"flutter_bloc"})
		same(t, search(t, s, meta.IndexQuery{Tags: []string{"sdk:none"}}), nil)

		same(t, search(t, s, meta.IndexQuery{Sort: meta.SortUpdated}), []string{"http", "superbloc", "blocks", "flutter_bloc", "bloc"})
		same(t, search(t, s, meta.IndexQuery{Sort: meta.SortCreated, Text: "bloc", Tags: []string{"sdk:dart"}}),
			[]string{"http", "superbloc", "blocks", "bloc"})

		today := base.Add(100 * 24 * time.Hour)
		err := s.AddDownloads(ctx, []meta.Download{
			{Package: "http", Version: "1.0.0", Day: today, Count: 5},
			{Package: "blocks", Version: "1.0.0", Day: today, Count: 9},
			{Package: "bloc", Version: "1.0.0", Day: today.Add(-60 * 24 * time.Hour), Count: 1000},
		})
		if err != nil {
			t.Fatal(err)
		}
		same(t, search(t, s, meta.IndexQuery{Sort: meta.SortDownloads, DownloadsSince: today.Add(-30 * 24 * time.Hour)}),
			[]string{"blocks", "http", "bloc", "flutter_bloc", "superbloc"})
	})

	t.Run("downloads", func(t *testing.T) {
		s := open(t)
		day := func(n int) time.Time { return time.Date(2026, 5, n, 0, 0, 0, 0, time.UTC) }
		if err := s.AddDownloads(ctx, nil); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []meta.Download{
			{Version: "1.0.0", Day: day(1), Count: 1},
			{Package: "a", Day: day(1), Count: 1},
			{Package: "a", Version: "1.0.0", Day: day(1)},
			{Package: "a", Version: "1.0.0", Day: day(1), Count: -1},
		} {
			if err := s.AddDownloads(ctx, []meta.Download{bad}); !errors.Is(err, meta.ErrInvalid) {
				t.Fatalf("AddDownloads(%+v): %v", bad, err)
			}
		}
		// Late in the evening and early in the morning in another zone are
		// counted on their UTC days.
		east := time.FixedZone("east", 5*3600)
		err := s.AddDownloads(ctx, []meta.Download{
			{Package: "a", Version: "1.0.0", Day: day(1).Add(23 * time.Hour), Count: 2},
			{Package: "a", Version: "1.0.0", Day: day(1), Count: 3},
			{Package: "a", Version: "2.0.0", Day: day(1), Count: 10},
			{Package: "a", Version: "2.0.0", Day: time.Date(2026, 5, 3, 2, 0, 0, 0, east), Count: 7},
			{Package: "b", Version: "1.0.0", Day: day(4), Count: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AddDownloads(ctx, []meta.Download{{Package: "a", Version: "1.0.0", Day: day(1), Count: 1}}); err != nil {
			t.Fatal(err)
		}

		daily, err := s.DailyDownloads(ctx, "a", day(1))
		if err != nil {
			t.Fatal(err)
		}
		want := []meta.DayCount{{Day: day(1), Count: 16}, {Day: day(2), Count: 7}}
		if !reflect.DeepEqual(daily, want) {
			t.Fatalf("daily: %+v, want %+v", daily, want)
		}
		if daily, _ := s.DailyDownloads(ctx, "a", day(2)); len(daily) != 1 || daily[0].Count != 7 {
			t.Fatalf("daily since the 2nd: %+v", daily)
		}
		if daily, err := s.DailyDownloads(ctx, "none", day(1)); err != nil || len(daily) != 0 {
			t.Fatalf("daily of an unknown package: %+v, %v", daily, err)
		}

		totals, err := s.DownloadTotals(ctx, []string{"a", "b", "c"}, day(1))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(totals, map[string]int64{"a": 23, "b": 1}) {
			t.Fatalf("totals: %v", totals)
		}
		totals, _ = s.DownloadTotals(ctx, []string{"a", "b"}, day(2))
		if !reflect.DeepEqual(totals, map[string]int64{"a": 7, "b": 1}) {
			t.Fatalf("totals since the 2nd: %v", totals)
		}
		if totals, err := s.DownloadTotals(ctx, nil, day(1)); err != nil || len(totals) != 0 {
			t.Fatalf("totals of nothing: %v, %v", totals, err)
		}
	})
}
