package metatest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func runLifecycle(t *testing.T, open func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	ctx := context.Background()

	publish := func(t *testing.T, s meta.Store, pkg string, versions ...string) {
		t.Helper()
		for i, v := range versions {
			if err := s.CreateVersion(ctx, NewVersion(pkg, v, base.Add(time.Duration(i)*time.Minute))); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("retract", func(t *testing.T) {
		s := open(t)
		publish(t, s, "foo", "1.0.0", "1.1.0")
		later := base.Add(time.Hour)

		if err := s.SetRetracted(ctx, "foo", "9.9.9", true, later); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("retracting an unknown version: %v", err)
		}
		if err := s.SetRetracted(ctx, "nope", "1.0.0", true, later); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("retracting in an unknown package: %v", err)
		}
		if err := s.SetRetracted(ctx, "foo", "1.1.0", true, later); err != nil {
			t.Fatal(err)
		}
		v, err := s.GetVersion(ctx, "foo", "1.1.0")
		if err != nil || !v.Retracted {
			t.Errorf("after retracting: %+v, %v", v.Retracted, err)
		}
		if other, _ := s.GetVersion(ctx, "foo", "1.0.0"); other.Retracted {
			t.Error("retracting one version retracted another")
		}
		list, _ := s.ListVersions(ctx, "foo")
		if len(list) != 2 || list[0].Retracted || !list[1].Retracted {
			t.Errorf("listing after retracting: %+v", list)
		}
		if p, _ := s.GetPackage(ctx, "foo"); !p.UpdatedAt.Equal(stored(later)) {
			t.Errorf("package updated at %v, want %v", p.UpdatedAt, stored(later))
		}

		if err := s.SetRetracted(ctx, "foo", "1.1.0", false, later); err != nil {
			t.Fatal(err)
		}
		if v, _ := s.GetVersion(ctx, "foo", "1.1.0"); v.Retracted {
			t.Error("the retraction was not taken back")
		}
	})

	t.Run("discontinue", func(t *testing.T) {
		s := open(t)
		publish(t, s, "foo", "1.0.0")
		later := base.Add(time.Hour)

		if err := s.SetDiscontinued(ctx, "nope", true, "", later); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("discontinuing an unknown package: %v", err)
		}
		if err := s.SetDiscontinued(ctx, "foo", true, "bar", later); err != nil {
			t.Fatal(err)
		}
		p, err := s.GetPackage(ctx, "foo")
		if err != nil || !p.Discontinued || p.ReplacedBy != "bar" || !p.UpdatedAt.Equal(stored(later)) {
			t.Errorf("after discontinuing: %+v, %v", p, err)
		}
		// Taking the mark away also forgets the replacement.
		if err := s.SetDiscontinued(ctx, "foo", false, "bar", later); err != nil {
			t.Fatal(err)
		}
		if p, _ := s.GetPackage(ctx, "foo"); p.Discontinued || p.ReplacedBy != "" {
			t.Errorf("after continuing: %+v", p)
		}
	})

	t.Run("delete a version", func(t *testing.T) {
		s := open(t)
		publish(t, s, "foo", "1.0.0", "1.1.0")
		publish(t, s, "bar", "1.0.0")
		day := base.Truncate(24 * time.Hour)
		if err := s.AddDownloads(ctx, []meta.Download{
			{Package: "foo", Version: "1.0.0", Day: day, Count: 3},
			{Package: "foo", Version: "1.1.0", Day: day, Count: 5},
			{Package: "bar", Version: "1.0.0", Day: day, Count: 7},
		}); err != nil {
			t.Fatal(err)
		}
		later := base.Add(time.Hour)

		if _, _, err := s.DeleteVersion(ctx, "foo", "9.9.9", later); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("deleting an unknown version: %v", err)
		}
		removed, gone, err := s.DeleteVersion(ctx, "foo", "1.1.0", later)
		if err != nil || gone || removed.ArchiveKey != "archives/foo-1.1.0.tar.gz" {
			t.Fatalf("DeleteVersion = %+v, %v, %v", removed.ArchiveKey, gone, err)
		}
		if _, err := s.GetVersion(ctx, "foo", "1.1.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("the deleted version can still be read: %v", err)
		}
		if list, _ := s.ListVersions(ctx, "foo"); len(list) != 1 || list[0].Canonical != "1.0.0" {
			t.Errorf("versions left: %+v", list)
		}
		totals, _ := s.DownloadTotals(ctx, []string{"foo", "bar"}, day)
		if totals["foo"] != 3 || totals["bar"] != 7 {
			t.Errorf("download totals after deleting a version: %v", totals)
		}

		// The number is spent: neither a plain create nor a publish reuses it.
		again := NewVersion("foo", "1.1.0", later)
		if err := s.CreateVersion(ctx, again); !errors.Is(err, meta.ErrVersionDeleted) {
			t.Errorf("creating a deleted version again: %v", err)
		}
		up := meta.Upload{ID: "u1", ArchiveKey: "uploads/u1", Owner: "dev@example.com", Size: 1, SHA256: "aa", CreatedAt: later}
		if err := s.CreateUpload(ctx, up); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PublishUpload(ctx, "u1", again, meta.PublishOptions{}); !errors.Is(err, meta.ErrVersionDeleted) {
			t.Errorf("publishing a deleted version again: %v", err)
		}
		// Another package's version of the same number is unaffected.
		if err := s.CreateVersion(ctx, NewVersion("bar", "1.1.0", later)); err != nil {
			t.Errorf("publishing the same number in another package: %v", err)
		}
	})

	t.Run("deleting the last version deletes the package", func(t *testing.T) {
		s := open(t)
		publish(t, s, "foo", "1.0.0")
		removed, gone, err := s.DeleteVersion(ctx, "foo", "1.0.0", base.Add(time.Hour))
		if err != nil || !gone || removed.Canonical != "1.0.0" {
			t.Fatalf("DeleteVersion = %+v, %v, %v", removed.Canonical, gone, err)
		}
		if _, err := s.GetPackage(ctx, "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("the package is still there: %v", err)
		}
		// With the package gone its name and numbers are free again.
		if err := s.CreateVersion(ctx, NewVersion("foo", "1.0.0", base.Add(2*time.Hour))); err != nil {
			t.Errorf("publishing under the freed name: %v", err)
		}
	})

	t.Run("delete a package", func(t *testing.T) {
		s := open(t)
		publish(t, s, "foo", "1.0.0", "1.1.0", "2.0.0")
		publish(t, s, "foo_extra", "1.0.0")
		u, err := s.CreateUser(ctx, meta.User{Email: "ada@example.com", Role: meta.RoleMember, Source: meta.SourceLocal, CreatedAt: base})
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range []string{"foo", "foo_extra", "foo*"} {
			if _, err := s.PutGrant(ctx, meta.Grant{Pattern: pattern, UserID: u.ID, Level: meta.LevelAdmin, CreatedAt: base}); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"foo", "foo_extra"} {
			if err := s.PutIndex(ctx, meta.IndexEntry{Package: name, Latest: "1.0.0", Description: "shared words", PublishedAt: base,
				VersionCount: 1, Tags: []string{"sdk:dart"}, Readme: "readme text"}); err != nil {
				t.Fatal(err)
			}
		}
		day := base.Truncate(24 * time.Hour)
		if err := s.AddDownloads(ctx, []meta.Download{{Package: "foo", Version: "1.0.0", Day: day, Count: 3}}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.DeleteVersion(ctx, "foo", "1.1.0", base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		if _, err := s.DeletePackage(ctx, "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("deleting an unknown package: %v", err)
		}
		removed, err := s.DeletePackage(ctx, "foo")
		if err != nil || len(removed) != 2 || removed[0].ArchiveKey != "archives/foo-1.0.0.tar.gz" || removed[1].Canonical != "2.0.0" {
			t.Fatalf("DeletePackage = %+v, %v", removed, err)
		}
		if _, err := s.GetPackage(ctx, "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("the package is still there: %v", err)
		}
		if names, _ := s.ListPackageNames(ctx); len(names) != 1 || names[0] != "foo_extra" {
			t.Errorf("packages left: %v", names)
		}
		found, err := s.SearchIndex(ctx, meta.IndexQuery{Text: "shared"})
		if err != nil || len(found) != 1 || found[0] != "foo_extra" {
			t.Errorf("search after deleting: %v, %v", found, err)
		}
		if found, _ := s.SearchIndex(ctx, meta.IndexQuery{Tags: []string{"sdk:dart"}}); len(found) != 1 {
			t.Errorf("tag search after deleting: %v", found)
		}
		if totals, _ := s.DownloadTotals(ctx, []string{"foo"}, day); totals["foo"] != 0 {
			t.Errorf("download totals of the deleted package: %v", totals)
		}
		grants, _ := s.ListGrants(ctx)
		var patterns []string
		for _, g := range grants {
			patterns = append(patterns, g.Pattern)
		}
		if len(patterns) != 2 || patterns[0] != "foo*" || patterns[1] != "foo_extra" {
			t.Errorf("grants left: %v", patterns)
		}
		// The name is free, including the version deleted before.
		if err := s.CreateVersion(ctx, NewVersion("foo", "1.1.0", base.Add(2*time.Hour))); err != nil {
			t.Errorf("publishing under the freed name: %v", err)
		}
		if _, err := s.DeletePackage(ctx, "foo"); err != nil {
			t.Errorf("deleting a package that has no index entry: %v", err)
		}
	})

	t.Run("attempts", func(t *testing.T) {
		s := open(t)
		window := 15 * time.Minute
		if _, err := s.AddAttempt(ctx, "", base, base.Add(-window)); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("an attempt without a key: %v", err)
		}
		if n, err := s.Attempts(ctx, "a", base.Add(-window)); err != nil || n != 0 {
			t.Errorf("attempts for an unknown key = %d, %v", n, err)
		}
		for want := 1; want <= 3; want++ {
			at := base.Add(time.Duration(want) * time.Minute)
			if n, err := s.AddAttempt(ctx, "a", at, at.Add(-window)); err != nil || n != want {
				t.Fatalf("attempt %d: count %d, %v", want, n, err)
			}
		}
		if n, _ := s.AddAttempt(ctx, "b", base, base.Add(-window)); n != 1 {
			t.Errorf("a second key started at %d", n)
		}
		at := base.Add(10 * time.Minute)
		if n, _ := s.Attempts(ctx, "a", at.Add(-window)); n != 3 {
			t.Errorf("attempts within the window = %d, want 3", n)
		}
		// Once the first attempt is older than the window, counting restarts.
		at = base.Add(time.Minute + window + time.Second)
		if n, _ := s.Attempts(ctx, "a", at.Add(-window)); n != 0 {
			t.Errorf("attempts after the window = %d, want 0", n)
		}
		if n, _ := s.AddAttempt(ctx, "a", at, at.Add(-window)); n != 1 {
			t.Errorf("the count after the window restarted at %d", n)
		}
		if err := s.ClearAttempts(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if n, _ := s.Attempts(ctx, "a", time.Time{}); n != 0 {
			t.Errorf("attempts after clearing = %d", n)
		}
		if err := s.DeleteAttemptsBefore(ctx, base.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if n, _ := s.Attempts(ctx, "b", time.Time{}); n != 0 {
			t.Errorf("an old count survived the clean-up: %d", n)
		}

		// Attempts from several processes at once are all counted.
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if _, err := s.AddAttempt(ctx, "c", base, base.Add(-window)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n, _ := s.Attempts(ctx, "c", base.Add(-window)); n != 20 {
			t.Errorf("concurrent attempts counted = %d, want 20", n)
		}
	})
}

func runDevice(t *testing.T, open func(t *testing.T) meta.Store) {
	t.Run("device requests", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		u, err := s.CreateUser(ctx, meta.User{Email: "ada@example.com", Role: meta.RoleMember, Source: meta.SourceLocal, CreatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		req := meta.DeviceRequest{DeviceHash: "hash-1", UserCode: "ABCD-EFGH", Client: "203.0.113.9", CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
		if err := s.CreateDeviceRequest(ctx, req); err != nil {
			t.Fatal(err)
		}
		dup := req
		dup.DeviceHash = "hash-2"
		if err := s.CreateDeviceRequest(ctx, dup); !errors.Is(err, meta.ErrExists) {
			t.Errorf("a second request with the same user code: %v", err)
		}
		if err := s.CreateDeviceRequest(ctx, meta.DeviceRequest{}); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("an empty request: %v", err)
		}
		got, err := s.GetDeviceRequest(ctx, "ABCD-EFGH")
		if err != nil || got.Status != meta.DevicePending || got.Client != "203.0.113.9" || !got.ExpiresAt.Equal(req.ExpiresAt) {
			t.Errorf("get: %+v, %v", got, err)
		}
		if _, err := s.GetDeviceRequest(ctx, "NOPE-NOPE"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("get of an unknown code: %v", err)
		}

		// Pending: the command keeps waiting, and the request stays.
		for range 2 {
			if got, err := s.TakeDeviceRequest(ctx, "hash-1", now); err != nil || got.Status != meta.DevicePending {
				t.Fatalf("take while pending: %+v, %v", got, err)
			}
		}
		if _, err := s.TakeDeviceRequest(ctx, "unknown", now); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("take with an unknown secret: %v", err)
		}

		if err := s.DecideDeviceRequest(ctx, "ABCD-EFGH", "maybe", u.ID, "", now); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("an undefined decision: %v", err)
		}
		if err := s.DecideDeviceRequest(ctx, "ABCD-EFGH", meta.DeviceApproved, u.ID, meta.ScopePublish, now); err != nil {
			t.Fatal(err)
		}
		// Decided once: it cannot be changed.
		if err := s.DecideDeviceRequest(ctx, "ABCD-EFGH", meta.DeviceDenied, u.ID, "", now); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("deciding twice: %v", err)
		}
		got, err = s.TakeDeviceRequest(ctx, "hash-1", now)
		if err != nil || got.Status != meta.DeviceApproved || got.UserID != u.ID || got.Scope != meta.ScopePublish {
			t.Errorf("take after approval: %+v, %v", got, err)
		}
		// Taken once: the approval yields nothing a second time.
		if _, err := s.TakeDeviceRequest(ctx, "hash-1", now); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("take twice: %v", err)
		}

		// An expired request cannot be approved, and is removed when taken
		// or cleaned up.
		old := meta.DeviceRequest{DeviceHash: "hash-3", UserCode: "OLD1-OLD2", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
		if err := s.CreateDeviceRequest(ctx, old); err != nil {
			t.Fatal(err)
		}
		later := now.Add(2 * time.Minute)
		if err := s.DecideDeviceRequest(ctx, "OLD1-OLD2", meta.DeviceApproved, u.ID, meta.ScopeRead, later); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("approving an expired request: %v", err)
		}
		if got, err := s.TakeDeviceRequest(ctx, "hash-3", later); err != nil || got.Status != meta.DevicePending || got.ExpiresAt.After(later) {
			t.Errorf("take of an expired request: %+v, %v", got, err)
		}
		if _, err := s.GetDeviceRequest(ctx, "OLD1-OLD2"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("an expired request is still there after it was taken: %v", err)
		}
		// One client may have only so many waiting; another is not affected,
		// and expired ones make room.
		for i := range meta.MaxDeviceRequestsPerClient {
			d := meta.DeviceRequest{DeviceHash: fmt.Sprintf("flood-%d", i), UserCode: fmt.Sprintf("FLOOD-%d", i), Client: "198.51.100.7", CreatedAt: later, ExpiresAt: later.Add(10 * time.Minute)}
			if err := s.CreateDeviceRequest(ctx, d); err != nil {
				t.Fatalf("request %d of one client: %v", i, err)
			}
		}
		more := meta.DeviceRequest{DeviceHash: "flood-more", UserCode: "FLOOD-MORE", Client: "198.51.100.7", CreatedAt: later, ExpiresAt: later.Add(10 * time.Minute)}
		if err := s.CreateDeviceRequest(ctx, more); !errors.Is(err, meta.ErrTooMany) {
			t.Errorf("one more than a client may have: %v", err)
		}
		other := more
		other.Client = "198.51.100.8"
		if err := s.CreateDeviceRequest(ctx, other); err != nil {
			t.Errorf("another client while one is at its limit: %v", err)
		}
		muchLater := later.Add(time.Hour)
		more.DeviceHash, more.UserCode, more.CreatedAt, more.ExpiresAt = "flood-later", "FLOOD-LATER", muchLater, muchLater.Add(10*time.Minute)
		if err := s.CreateDeviceRequest(ctx, more); err != nil {
			t.Errorf("after the client's requests expired: %v", err)
		}
		later = muchLater.Add(time.Hour)

		old.CreatedAt, old.ExpiresAt = later.Add(-2*time.Minute), later.Add(-time.Minute)
		old.DeviceHash, old.UserCode = "hash-4", "OLD3-OLD4"
		if err := s.CreateDeviceRequest(ctx, old); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteDeviceRequestsBefore(ctx, later); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetDeviceRequest(ctx, "OLD3-OLD4"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("an expired request survived the cleanup: %v", err)
		}
	})
}
