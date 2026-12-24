package metatest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func runUpstream(t *testing.T, open func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	ctx := context.Background()

	t.Run("upstream packages", func(t *testing.T) {
		s := open(t)
		if _, err := s.GetUpstreamPackage(ctx, "http"); !errors.Is(err, meta.ErrNotFound) {
			t.Fatalf("a name never asked about: %v", err)
		}
		for name, p := range map[string]meta.UpstreamPackage{
			"no name":    {Found: true, Listing: []byte(`{}`), FetchedAt: base, CheckedAt: base},
			"no listing": {Name: "http", Found: true, FetchedAt: base, CheckedAt: base},
			"no times":   {Name: "http", Found: true, Listing: []byte(`{}`)},
		} {
			if err := s.PutUpstreamPackage(ctx, p); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: %v, want ErrInvalid", name, err)
			}
		}
		for _, err := range []error{
			s.TouchUpstreamPackage(ctx, "http", base),
			s.PutUpstreamAdvisories(ctx, "http", []byte(`{}`), base),
		} {
			if !errors.Is(err, meta.ErrNotFound) {
				t.Errorf("changing a name that is not cached: %v", err)
			}
		}

		p := meta.UpstreamPackage{Name: "http", Found: true, Listing: []byte(`{"name":"http"}`), ETag: `"v1"`, FetchedAt: base, CheckedAt: base}
		if err := s.PutUpstreamPackage(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetUpstreamPackage(ctx, "http")
		p.FetchedAt, p.CheckedAt = stored(base), stored(base)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("got %+v, %v\nwant %+v", got, err, p)
		}

		later := base.Add(time.Hour)
		if err := s.TouchUpstreamPackage(ctx, "http", later); err != nil {
			t.Fatal(err)
		}
		if err := s.PutUpstreamAdvisories(ctx, "http", []byte(`{"advisories":[]}`), later); err != nil {
			t.Fatal(err)
		}
		got, _ = s.GetUpstreamPackage(ctx, "http")
		if !got.CheckedAt.Equal(stored(later)) || !got.FetchedAt.Equal(stored(base)) || string(got.Advisories) != `{"advisories":[]}` || !got.AdvisoriesCheckedAt.Equal(stored(later)) {
			t.Errorf("after a touch and advisories: %+v", got)
		}

		// A new listing replaces the old one and keeps the advisories.
		p2 := meta.UpstreamPackage{Name: "http", Found: true, Listing: []byte(`{"name":"http","v":2}`), ETag: `"v2"`, FetchedAt: later, CheckedAt: later}
		if err := s.PutUpstreamPackage(ctx, p2); err != nil {
			t.Fatal(err)
		}
		got, _ = s.GetUpstreamPackage(ctx, "http")
		if string(got.Listing) != `{"name":"http","v":2}` || got.ETag != `"v2"` || string(got.Advisories) != `{"advisories":[]}` {
			t.Errorf("after a new listing: %+v", got)
		}

		// A name upstream does not have.
		if err := s.PutUpstreamPackage(ctx, meta.UpstreamPackage{Name: "nope", FetchedAt: base, CheckedAt: base}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetUpstreamPackage(ctx, "nope"); err != nil || got.Found || len(got.Listing) != 0 {
			t.Errorf("a name upstream does not have: %+v, %v", got, err)
		}
		// It can turn up later.
		if err := s.PutUpstreamPackage(ctx, meta.UpstreamPackage{Name: "nope", Found: true, Listing: []byte(`{}`), FetchedAt: later, CheckedAt: later}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetUpstreamPackage(ctx, "nope"); !got.Found {
			t.Error("a name that turned up is still not found")
		}
	})

	t.Run("upstream archives and the list", func(t *testing.T) {
		s := open(t)
		for _, name := range []string{"http", "http_parser", "retry", "a_b", "a%b"} {
			if err := s.PutUpstreamPackage(ctx, meta.UpstreamPackage{Name: name, Found: true, Listing: []byte(`{}`), FetchedAt: base, CheckedAt: base}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.PutUpstreamPackage(ctx, meta.UpstreamPackage{Name: "http_missing", FetchedAt: base, CheckedAt: base}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetUpstreamArchive(ctx, "http", "1.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Fatalf("an archive that is not cached: %v", err)
		}
		if err := s.PutUpstreamArchive(ctx, meta.UpstreamArchive{Package: "http", Version: "1.0.0"}); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("an archive without a checksum: %v", err)
		}
		archive := func(pkg, version string, size int64) meta.UpstreamArchive {
			return meta.UpstreamArchive{Package: pkg, Version: version, SHA256: "sha-" + version, Size: size, BlobKey: "upstream/" + pkg + "/" + version + ".tar.gz", FetchedAt: base}
		}
		for _, a := range []meta.UpstreamArchive{archive("http", "1.0.0", 100), archive("http", "1.1.0+1", 250), archive("retry", "3.0.0", 7)} {
			if err := s.PutUpstreamArchive(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		want := archive("http", "1.1.0+1", 250)
		want.FetchedAt = stored(base)
		if got, err := s.GetUpstreamArchive(ctx, "http", "1.1.0+1"); err != nil || got != want {
			t.Errorf("got %+v, %v; want %+v", got, err, want)
		}
		// Fetching one again replaces the record.
		again := archive("http", "1.0.0", 120)
		if err := s.PutUpstreamArchive(ctx, again); err != nil {
			t.Fatal(err)
		}

		names := func(list []meta.UpstreamSummary) []string {
			out := []string{}
			for _, u := range list {
				out = append(out, u.Name)
			}
			return out
		}
		list, total, err := s.ListUpstream(ctx, "", 10, 0)
		if err != nil || total != 5 || !reflect.DeepEqual(names(list), []string{"a%b", "a_b", "http", "http_parser", "retry"}) {
			t.Fatalf("the list: %v of %d, %v", names(list), total, err)
		}
		if h := list[2]; h.Archives != 2 || h.Bytes != 370 || !h.CheckedAt.Equal(stored(base)) {
			t.Errorf("http in the list: %+v", h)
		}
		if p := list[3]; p.Archives != 0 || p.Bytes != 0 {
			t.Errorf("a package without archives: %+v", p)
		}
		if list, total, _ := s.ListUpstream(ctx, "http", 1, 1); total != 2 || !reflect.DeepEqual(names(list), []string{"http_parser"}) {
			t.Errorf("the second page of a search: %v of %d", names(list), total)
		}
		// The characters LIKE gives a meaning to are searched for as written.
		if list, _, _ := s.ListUpstream(ctx, "_", 10, 0); !reflect.DeepEqual(names(list), []string{"a_b", "http_parser"}) {
			t.Errorf("searching for an underscore: %v", names(list))
		}
		if list, _, _ := s.ListUpstream(ctx, "%", 10, 0); !reflect.DeepEqual(names(list), []string{"a%b"}) {
			t.Errorf("searching for a percent sign: %v", names(list))
		}
		if totals, err := s.UpstreamTotals(ctx); err != nil || totals != (meta.UpstreamTotals{Packages: 5, Archives: 3, Bytes: 377}) {
			t.Errorf("totals: %+v, %v", totals, err)
		}

		keys, err := s.DeleteUpstreamPackage(ctx, "http")
		if err != nil || !reflect.DeepEqual(keys, []string{"upstream/http/1.0.0.tar.gz", "upstream/http/1.1.0+1.tar.gz"}) {
			t.Fatalf("deleting: %v, %v", keys, err)
		}
		if _, err := s.GetUpstreamPackage(ctx, "http"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("the package after deleting: %v", err)
		}
		if _, err := s.GetUpstreamArchive(ctx, "http", "1.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("an archive after deleting: %v", err)
		}
		if keys, err := s.DeleteUpstreamPackage(ctx, "http"); err != nil || len(keys) != 0 {
			t.Errorf("deleting again: %v, %v", keys, err)
		}
		if totals, _ := s.UpstreamTotals(ctx); totals != (meta.UpstreamTotals{Packages: 4, Archives: 1, Bytes: 7}) {
			t.Errorf("totals after deleting: %+v", totals)
		}
	})
}
