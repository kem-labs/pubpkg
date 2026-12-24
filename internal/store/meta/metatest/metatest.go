// Package metatest is the contract every meta.Store implementation must pass.
package metatest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// NewVersion returns a valid version record for tests.
func NewVersion(pkg, version string, published time.Time) meta.Version {
	return meta.Version{
		Package:       pkg,
		Version:       version,
		Canonical:     version,
		Pubspec:       json.RawMessage(fmt.Sprintf(`{"name":%q,"version":%q}`, pkg, version)),
		PubspecYAML:   fmt.Sprintf("name: %s\nversion: %s\n", pkg, version),
		Readme:        "# " + pkg,
		Changelog:     "## " + version,
		Example:       "void main() {}",
		ArchiveKey:    "archives/" + pkg + "-" + version + ".tar.gz",
		ArchiveSHA256: "95cbaad58e2cf32d1aa852f20af1fcda1820ead92a4b1447ea7ba1ba18195d27",
		ArchiveSize:   1234,
		Uploader:      "dev@example.com",
		PublishedAt:   published,
	}
}

// Run executes the contract against stores made by newStore, which must
// return an empty store each time it is called. The harness closes the store.
func Run(t *testing.T, newStore func(t *testing.T) meta.Store) {
	t.Helper()

	open := func(t *testing.T) meta.Store {
		t.Helper()
		s := newStore(t)
		t.Cleanup(func() { s.Close() })
		return s
	}
	// Not on a microsecond boundary and not in UTC, to exercise the
	// documented precision and time zone.
	base := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.FixedZone("x", 3*3600))
	stored := func(ts time.Time) time.Time { return ts.Truncate(time.Microsecond).UTC() }

	t.Run("ping", func(t *testing.T) {
		if err := open(t).Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unknown package", func(t *testing.T) {
		s := open(t)
		if _, err := s.GetPackage(t.Context(), "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetPackage error = %v, want ErrNotFound", err)
		}
		if _, err := s.ListVersions(t.Context(), "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("ListVersions error = %v, want ErrNotFound", err)
		}
		if _, err := s.GetVersion(t.Context(), "nope", "1.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetVersion error = %v, want ErrNotFound", err)
		}
	})

	t.Run("create and read back", func(t *testing.T) {
		s := open(t)
		in := NewVersion("foo", "1.0.0", base)
		in.Version = "01.0.0" // as written; differs from the canonical form
		in.Retracted = true
		if err := s.CreateVersion(t.Context(), in); err != nil {
			t.Fatal(err)
		}

		want := in
		want.PublishedAt = stored(base)

		got, err := s.GetVersion(t.Context(), "foo", "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("GetVersion\n got %+v\nwant %+v", got, want)
		}

		list, err := s.ListVersions(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		// A listing carries everything except the long text fields.
		wantListed := want
		wantListed.PubspecYAML, wantListed.Readme, wantListed.Changelog, wantListed.Example = "", "", "", ""
		if len(list) != 1 || !reflect.DeepEqual(list[0], wantListed) {
			t.Errorf("ListVersions\n got %+v\nwant %+v", list, wantListed)
		}

		// Lookup is by canonical form only.
		if _, err := s.GetVersion(t.Context(), "foo", "01.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetVersion by non-canonical form error = %v, want ErrNotFound", err)
		}
		if _, err := s.GetVersion(t.Context(), "foo", "2.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetVersion of a missing version error = %v, want ErrNotFound", err)
		}
	})

	t.Run("first version creates the package", func(t *testing.T) {
		s := open(t)
		if err := s.CreateVersion(t.Context(), NewVersion("foo", "1.0.0", base)); err != nil {
			t.Fatal(err)
		}
		p, err := s.GetPackage(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		want := meta.Package{Name: "foo", CreatedAt: stored(base), UpdatedAt: stored(base)}
		if !reflect.DeepEqual(p, want) {
			t.Errorf("GetPackage\n got %+v\nwant %+v", p, want)
		}
	})

	t.Run("later versions update the package", func(t *testing.T) {
		s := open(t)
		later := base.Add(time.Hour)
		for _, v := range []meta.Version{
			NewVersion("foo", "1.0.0", base),
			NewVersion("foo", "1.1.0", later),
			// Published "earlier" than the previous one: must not move
			// UpdatedAt backwards.
			NewVersion("foo", "1.0.1", base.Add(time.Minute)),
		} {
			if err := s.CreateVersion(t.Context(), v); err != nil {
				t.Fatal(err)
			}
		}
		p, err := s.GetPackage(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		if !p.CreatedAt.Equal(stored(base)) || !p.UpdatedAt.Equal(stored(later)) {
			t.Errorf("CreatedAt = %v, UpdatedAt = %v", p.CreatedAt, p.UpdatedAt)
		}
	})

	t.Run("versions are listed in publish order", func(t *testing.T) {
		s := open(t)
		order := []string{"2.0.0", "1.0.0", "1.5.0-beta", "1.0.0+1"}
		for i, ver := range order {
			if err := s.CreateVersion(t.Context(), NewVersion("foo", ver, base.Add(time.Duration(i)*time.Second))); err != nil {
				t.Fatal(err)
			}
		}
		list, err := s.ListVersions(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, v := range list {
			got = append(got, v.Version)
		}
		if !reflect.DeepEqual(got, order) {
			t.Errorf("order = %v, want %v", got, order)
		}
	})

	t.Run("duplicate version is rejected", func(t *testing.T) {
		s := open(t)
		first := NewVersion("foo", "1.0.0", base)
		if err := s.CreateVersion(t.Context(), first); err != nil {
			t.Fatal(err)
		}

		// Same canonical form, written differently, with different content.
		dup := NewVersion("foo", "1.0.0", base.Add(time.Hour))
		dup.Version = "1.00.0"
		dup.Readme = "replaced"
		if err := s.CreateVersion(t.Context(), dup); !errors.Is(err, meta.ErrVersionExists) {
			t.Fatalf("CreateVersion error = %v, want ErrVersionExists", err)
		}

		got, err := s.GetVersion(t.Context(), "foo", "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if got.Readme != first.Readme || got.Version != first.Version {
			t.Error("the rejected duplicate changed the stored version")
		}
		p, err := s.GetPackage(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		if !p.UpdatedAt.Equal(stored(base)) {
			t.Error("the rejected duplicate changed the package")
		}
	})

	t.Run("packages are independent", func(t *testing.T) {
		s := open(t)
		for _, pkg := range []string{"foo", "bar"} {
			if err := s.CreateVersion(t.Context(), NewVersion(pkg, "1.0.0", base)); err != nil {
				t.Fatal(err)
			}
		}
		list, err := s.ListVersions(t.Context(), "bar")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Package != "bar" {
			t.Errorf("ListVersions(bar) = %+v", list)
		}
	})

	t.Run("invalid records are rejected", func(t *testing.T) {
		s := open(t)
		cases := map[string]func(*meta.Version){
			"no package":   func(v *meta.Version) { v.Package = "" },
			"no version":   func(v *meta.Version) { v.Version = "" },
			"no canonical": func(v *meta.Version) { v.Canonical = "" },
			"no pubspec":   func(v *meta.Version) { v.Pubspec = nil },
			"bad pubspec":  func(v *meta.Version) { v.Pubspec = json.RawMessage(`{`) },
			"no checksum":  func(v *meta.Version) { v.ArchiveSHA256 = "" },
			"no archive":   func(v *meta.Version) { v.ArchiveKey = "" },
			"no time":      func(v *meta.Version) { v.PublishedAt = time.Time{} },
		}
		for name, mutate := range cases {
			v := NewVersion("foo", "1.0.0", base)
			mutate(&v)
			if err := s.CreateVersion(t.Context(), v); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: error = %v, want ErrInvalid", name, err)
			}
		}
		if _, err := s.GetPackage(t.Context(), "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("an invalid record created the package (error = %v)", err)
		}
	})

	t.Run("text is stored verbatim", func(t *testing.T) {
		s := open(t)
		v := NewVersion("foo", "1.0.0", base)
		v.Readme = "línea ✓ 日本語 \U0001F600\n\ttab 'quote' \"double\" % _ \\ ; DROP TABLE versions; --"
		v.Pubspec = json.RawMessage(`{"name":"foo","description":"it's \"quoted\" ✓","n":1.50}`)
		if err := s.CreateVersion(t.Context(), v); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetVersion(t.Context(), "foo", "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if got.Readme != v.Readme {
			t.Errorf("Readme = %q", got.Readme)
		}
		if string(got.Pubspec) != string(v.Pubspec) {
			t.Errorf("Pubspec = %s", got.Pubspec)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		s := open(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.CreateVersion(ctx, NewVersion("foo", "1.0.0", base)); err == nil {
			t.Error("CreateVersion with a cancelled context succeeded")
		}
		if _, err := s.GetPackage(t.Context(), "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetPackage error = %v, want ErrNotFound", err)
		}
	})

	t.Run("racing publishes of one version", func(t *testing.T) {
		s := open(t)
		const racers = 24
		var created, rejected atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v := NewVersion("foo", "1.0.0", base)
				v.Uploader = fmt.Sprintf("racer-%d@example.com", i)
				<-start
				switch err := s.CreateVersion(t.Context(), v); {
				case err == nil:
					created.Add(1)
				case errors.Is(err, meta.ErrVersionExists):
					rejected.Add(1)
				default:
					t.Errorf("CreateVersion: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		if created.Load() != 1 || rejected.Load() != racers-1 {
			t.Errorf("created = %d, rejected = %d; want 1 and %d", created.Load(), rejected.Load(), racers-1)
		}
		list, err := s.ListVersions(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 {
			t.Errorf("%d versions stored, want 1", len(list))
		}
	})

	t.Run("concurrent publishes of different versions", func(t *testing.T) {
		s := open(t)
		const publishers = 24
		var wg sync.WaitGroup
		for i := range publishers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Half share one package, half get their own.
				pkg := "shared"
				if i%2 == 1 {
					pkg = fmt.Sprintf("pkg%d", i)
				}
				if err := s.CreateVersion(t.Context(), NewVersion(pkg, fmt.Sprintf("1.%d.0", i), base)); err != nil {
					t.Errorf("CreateVersion: %v", err)
				}
			}()
		}
		wg.Wait()

		list, err := s.ListVersions(t.Context(), "shared")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != publishers/2 {
			t.Errorf("%d versions of the shared package, want %d", len(list), publishers/2)
		}
	})

	runTokens(t, open, base, stored)
	runUploads(t, open, base, stored)
	runIdentity(t, open, base, stored)
	runCatalog(t, open, base, stored)
	runUpstream(t, open, base, stored)
	runLifecycle(t, open, base, stored)
	runDevice(t, open)
}

// NewUser stores a member with the given email address.
func NewUser(t *testing.T, s meta.Store, email string) meta.User {
	t.Helper()
	u, err := s.CreateUser(t.Context(), meta.User{
		Email: email, Role: meta.RoleMember, Source: meta.SourceLocal,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func runTokens(t *testing.T, openEmpty func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	// Every token belongs to a user.
	var userID int64
	open := func(t *testing.T) meta.Store {
		s := openEmpty(t)
		userID = NewUser(t, s, "dev@example.com").ID
		return s
	}
	newToken := func(name, hash string) meta.Token {
		return meta.Token{Name: name, Owner: "dev@example.com", UserID: userID, Hash: hash, Scope: meta.ScopePublish, CreatedAt: base}
	}

	t.Run("token round trip", func(t *testing.T) {
		s := open(t)
		in := newToken("laptop", "hash-1")
		in.ExpiresAt = base.Add(24 * time.Hour)
		in.Packages = "acme_*"
		got, err := s.CreateToken(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID == 0 {
			t.Error("CreateToken did not assign an ID")
		}
		want := in
		want.ID = got.ID
		want.CreatedAt = stored(in.CreatedAt)
		want.ExpiresAt = stored(in.ExpiresAt)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("CreateToken\n got %+v\nwant %+v", got, want)
		}

		byHash, err := s.GetTokenByHash(t.Context(), "hash-1")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(byHash, want) {
			t.Errorf("GetTokenByHash\n got %+v\nwant %+v", byHash, want)
		}
		if !byHash.LastUsedAt.IsZero() || !byHash.RevokedAt.IsZero() {
			t.Error("unset times must read back as zero")
		}
		byID, err := s.GetToken(t.Context(), got.ID)
		if err != nil || !reflect.DeepEqual(byID, want) {
			t.Errorf("GetToken = %+v, %v", byID, err)
		}
	})

	t.Run("unknown token", func(t *testing.T) {
		s := open(t)
		if _, err := s.GetTokenByHash(t.Context(), "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetTokenByHash error = %v, want ErrNotFound", err)
		}
		if err := s.RevokeToken(t.Context(), 12345, base); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("RevokeToken error = %v, want ErrNotFound", err)
		}
		if _, err := s.GetToken(t.Context(), 12345); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetToken error = %v, want ErrNotFound", err)
		}
		orphan := newToken("x", "h-orphan")
		orphan.UserID = 98765
		if _, err := s.CreateToken(t.Context(), orphan); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("CreateToken for an unknown user: error = %v, want ErrNotFound", err)
		}
	})

	t.Run("token hashes are unique", func(t *testing.T) {
		s := open(t)
		if _, err := s.CreateToken(t.Context(), newToken("a", "same")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateToken(t.Context(), newToken("b", "same")); err == nil {
			t.Error("a second token with the same hash was accepted")
		}
	})

	t.Run("invalid tokens are rejected", func(t *testing.T) {
		s := open(t)
		cases := map[string]func(*meta.Token){
			"no name":   func(tk *meta.Token) { tk.Name = "" },
			"no owner":  func(tk *meta.Token) { tk.Owner = "" },
			"no user":   func(tk *meta.Token) { tk.UserID = 0 },
			"no hash":   func(tk *meta.Token) { tk.Hash = "" },
			"no time":   func(tk *meta.Token) { tk.CreatedAt = time.Time{} },
			"bad scope": func(tk *meta.Token) { tk.Scope = "root" },
			"no scope":  func(tk *meta.Token) { tk.Scope = "" },
		}
		for name, mutate := range cases {
			tk := newToken("x", "h-"+name)
			mutate(&tk)
			if _, err := s.CreateToken(t.Context(), tk); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: error = %v, want ErrInvalid", name, err)
			}
		}
	})

	t.Run("list, touch and revoke", func(t *testing.T) {
		s := open(t)
		a, err := s.CreateToken(t.Context(), newToken("a", "ha"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.CreateToken(t.Context(), newToken("b", "hb"))
		if err != nil {
			t.Fatal(err)
		}
		if a.ID == b.ID {
			t.Fatal("two tokens share an ID")
		}

		used := base.Add(time.Minute)
		if err := s.TouchToken(t.Context(), a.ID, used); err != nil {
			t.Fatal(err)
		}
		revoked := base.Add(time.Hour)
		if err := s.RevokeToken(t.Context(), b.ID, revoked); err != nil {
			t.Fatal(err)
		}
		// Revoking again keeps the first time.
		if err := s.RevokeToken(t.Context(), b.ID, revoked.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		list, err := s.ListTokens(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
			t.Fatalf("ListTokens = %+v", list)
		}
		if !list[0].LastUsedAt.Equal(stored(used)) || !list[0].RevokedAt.IsZero() {
			t.Errorf("token a = %+v", list[0])
		}
		if !list[1].RevokedAt.Equal(stored(revoked)) || !list[1].LastUsedAt.IsZero() {
			t.Errorf("token b = %+v", list[1])
		}

		other := NewUser(t, s, "other@example.com")
		c := newToken("c", "hc")
		c.UserID, c.Owner, c.Scope = other.ID, other.Email, meta.ScopeAdmin
		if _, err := s.CreateToken(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		mine, err := s.ListUserTokens(t.Context(), userID)
		if err != nil || len(mine) != 2 || mine[0].ID != a.ID || mine[1].ID != b.ID {
			t.Errorf("ListUserTokens = %+v, %v", mine, err)
		}
		theirs, err := s.ListUserTokens(t.Context(), other.ID)
		if err != nil || len(theirs) != 1 || theirs[0].Scope != meta.ScopeAdmin {
			t.Errorf("ListUserTokens(other) = %+v, %v", theirs, err)
		}
	})
}

func runUploads(t *testing.T, open func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	newUpload := func(id string, created time.Time) meta.Upload {
		return meta.Upload{
			ID: id, ArchiveKey: "archives/" + id + ".tar.gz", Owner: "dev@example.com", TokenID: 7,
			Size: 100, SHA256: "abc", CreatedAt: created,
		}
	}

	t.Run("upload round trip", func(t *testing.T) {
		s := open(t)
		in := newUpload("u1", base)
		if err := s.CreateUpload(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetUpload(t.Context(), "u1")
		if err != nil {
			t.Fatal(err)
		}
		want := in
		want.CreatedAt = stored(base)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("GetUpload\n got %+v\nwant %+v", got, want)
		}
		if err := s.CreateUpload(t.Context(), in); err == nil {
			t.Error("a second upload with the same ID was accepted")
		}
		if err := s.CreateUpload(t.Context(), meta.Upload{ID: "x"}); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("incomplete upload: error = %v, want ErrInvalid", err)
		}
	})

	t.Run("refused upload", func(t *testing.T) {
		s := open(t)
		in := meta.Upload{ID: "f1", Owner: "dev@example.com", TokenID: 7, CreatedAt: base,
			ErrorCode: "archive_too_large", ErrorMessage: "Too large."}
		if err := s.CreateUpload(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetUpload(t.Context(), "f1")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Failed() || got.ErrorCode != in.ErrorCode || got.ErrorMessage != in.ErrorMessage || got.ArchiveKey != "" {
			t.Errorf("GetUpload = %+v", got)
		}
		if _, err := s.PublishUpload(t.Context(), "f1", NewVersion("foo", "1.0.0", base), meta.PublishOptions{}); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("publishing a refused upload: error = %v, want ErrInvalid", err)
		}
		if _, err := s.GetPackage(t.Context(), "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Error("publishing a refused upload created the package")
		}

		withArchive := in
		withArchive.ID, withArchive.ArchiveKey = "f2", "archives/x"
		if err := s.CreateUpload(t.Context(), withArchive); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("refused upload with an archive: error = %v, want ErrInvalid", err)
		}
	})

	t.Run("unknown upload", func(t *testing.T) {
		s := open(t)
		if _, err := s.GetUpload(t.Context(), "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetUpload error = %v, want ErrNotFound", err)
		}
		if err := s.DeleteUpload(t.Context(), "nope"); err != nil {
			t.Errorf("DeleteUpload of a missing upload: %v", err)
		}
		if _, err := s.PublishUpload(t.Context(), "nope", NewVersion("foo", "1.0.0", base), meta.PublishOptions{}); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("PublishUpload error = %v, want ErrNotFound", err)
		}
		if _, err := s.GetPackage(t.Context(), "foo"); !errors.Is(err, meta.ErrNotFound) {
			t.Error("publishing an unknown upload created the package")
		}
	})

	t.Run("publish marks the upload done", func(t *testing.T) {
		s := open(t)
		if err := s.CreateUpload(t.Context(), newUpload("u1", base)); err != nil {
			t.Fatal(err)
		}
		v := NewVersion("foo", "1.0.0", base)
		already, err := s.PublishUpload(t.Context(), "u1", v, meta.PublishOptions{})
		if err != nil || already {
			t.Fatalf("PublishUpload = %v, %v", already, err)
		}
		if _, err := s.GetVersion(t.Context(), "foo", "1.0.0"); err != nil {
			t.Fatal(err)
		}
		u, err := s.GetUpload(t.Context(), "u1")
		if err != nil {
			t.Fatal(err)
		}
		if !u.Done || u.Package != "foo" || u.Version != "1.0.0" {
			t.Errorf("upload after publish = %+v", u)
		}

		// A repeated finalize is reported as already done and changes nothing.
		already, err = s.PublishUpload(t.Context(), "u1", v, meta.PublishOptions{})
		if err != nil || !already {
			t.Errorf("second PublishUpload = %v, %v; want already done", already, err)
		}
		list, err := s.ListVersions(t.Context(), "foo")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 {
			t.Errorf("%d versions after a repeated publish, want 1", len(list))
		}
	})

	t.Run("publishing an existing version leaves the upload pending", func(t *testing.T) {
		s := open(t)
		if err := s.CreateVersion(t.Context(), NewVersion("foo", "1.0.0", base)); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUpload(t.Context(), newUpload("u2", base)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PublishUpload(t.Context(), "u2", NewVersion("foo", "1.0.0", base), meta.PublishOptions{}); !errors.Is(err, meta.ErrVersionExists) {
			t.Fatalf("PublishUpload error = %v, want ErrVersionExists", err)
		}
		u, err := s.GetUpload(t.Context(), "u2")
		if err != nil {
			t.Fatal(err)
		}
		if u.Done {
			t.Error("a failed publish marked the upload done")
		}
	})

	t.Run("invalid version does not consume the upload", func(t *testing.T) {
		s := open(t)
		if err := s.CreateUpload(t.Context(), newUpload("u3", base)); err != nil {
			t.Fatal(err)
		}
		bad := NewVersion("foo", "1.0.0", base)
		bad.ArchiveSHA256 = ""
		if _, err := s.PublishUpload(t.Context(), "u3", bad, meta.PublishOptions{}); !errors.Is(err, meta.ErrInvalid) {
			t.Fatalf("PublishUpload error = %v, want ErrInvalid", err)
		}
		if u, _ := s.GetUpload(t.Context(), "u3"); u.Done {
			t.Error("upload marked done")
		}
	})

	t.Run("racing finalizes of one upload", func(t *testing.T) {
		s := open(t)
		if err := s.CreateUpload(t.Context(), newUpload("u4", base)); err != nil {
			t.Fatal(err)
		}
		const racers = 16
		var first, repeats atomic.Int32
		var wg sync.WaitGroup
		for range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				already, err := s.PublishUpload(t.Context(), "u4", NewVersion("foo", "1.0.0", base), meta.PublishOptions{})
				switch {
				case err != nil:
					t.Errorf("PublishUpload: %v", err)
				case already:
					repeats.Add(1)
				default:
					first.Add(1)
				}
			}()
		}
		wg.Wait()
		if first.Load() != 1 || repeats.Load() != racers-1 {
			t.Errorf("first = %d, repeats = %d; want 1 and %d", first.Load(), repeats.Load(), racers-1)
		}
	})

	t.Run("list and delete stale uploads", func(t *testing.T) {
		s := open(t)
		for i, id := range []string{"old-b", "old-a", "new"} {
			created := base.Add(time.Duration(i) * time.Minute)
			if err := s.CreateUpload(t.Context(), newUpload(id, created)); err != nil {
				t.Fatal(err)
			}
		}
		stale, err := s.ListUploadsBefore(t.Context(), base.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, u := range stale {
			ids = append(ids, u.ID)
		}
		if !reflect.DeepEqual(ids, []string{"old-b", "old-a"}) {
			t.Errorf("stale uploads = %v, want the two older ones, oldest first", ids)
		}

		if err := s.DeleteUpload(t.Context(), "old-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetUpload(t.Context(), "old-a"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetUpload after delete error = %v, want ErrNotFound", err)
		}
		if _, err := s.GetUpload(t.Context(), "new"); err != nil {
			t.Errorf("deleting one upload removed another: %v", err)
		}
	})
}

func runIdentity(t *testing.T, open func(*testing.T) meta.Store, base time.Time, stored func(time.Time) time.Time) {
	t.Run("user round trip", func(t *testing.T) {
		s := open(t)
		in := meta.User{Email: "ada@example.com", Name: "Ada", Role: meta.RoleAdmin, Source: meta.SourceOIDC, PasswordHash: "h", CreatedAt: base}
		got, err := s.CreateUser(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		want := in
		want.ID, want.CreatedAt = got.ID, stored(base)
		if got.ID == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("CreateUser\n got %+v\nwant %+v", got, want)
		}
		for name, get := range map[string]func() (meta.User, error){
			"GetUser":        func() (meta.User, error) { return s.GetUser(t.Context(), got.ID) },
			"GetUserByEmail": func() (meta.User, error) { return s.GetUserByEmail(t.Context(), "ada@example.com") },
		} {
			if u, err := get(); err != nil || !reflect.DeepEqual(u, want) {
				t.Errorf("%s = %+v, %v", name, u, err)
			}
		}

		if _, err := s.CreateUser(t.Context(), in); !errors.Is(err, meta.ErrExists) {
			t.Errorf("duplicate email: error = %v, want ErrExists", err)
		}

		want.Name, want.Role, want.Disabled, want.PasswordHash, want.Source = "Ada L.", meta.RoleMember, true, "", meta.SourceLocal
		if err := s.UpdateUser(t.Context(), want); err != nil {
			t.Fatal(err)
		}
		login := base.Add(time.Hour)
		if err := s.TouchUserLogin(t.Context(), got.ID, login); err != nil {
			t.Fatal(err)
		}
		want.LastLoginAt = stored(login)
		if u, _ := s.GetUser(t.Context(), got.ID); !reflect.DeepEqual(u, want) {
			t.Errorf("after update\n got %+v\nwant %+v", u, want)
		}

		NewUser(t, s, "aaron@example.com")
		list, err := s.ListUsers(t.Context())
		if err != nil || len(list) != 2 || list[0].Email != "aaron@example.com" || list[1].Email != "ada@example.com" {
			t.Errorf("ListUsers = %+v, %v", list, err)
		}
	})

	t.Run("unknown and invalid users", func(t *testing.T) {
		s := open(t)
		if _, err := s.GetUser(t.Context(), 99); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetUser error = %v", err)
		}
		if _, err := s.GetUserByEmail(t.Context(), "nobody@example.com"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetUserByEmail error = %v", err)
		}
		valid := meta.User{ID: 99, Email: "x@example.com", Role: meta.RoleMember, Source: meta.SourceLocal, CreatedAt: base}
		if err := s.UpdateUser(t.Context(), valid); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("UpdateUser error = %v", err)
		}
		for name, mutate := range map[string]func(*meta.User){
			"no email":        func(u *meta.User) { u.Email = "" },
			"uppercase email": func(u *meta.User) { u.Email = "X@example.com" },
			"padded email":    func(u *meta.User) { u.Email = " x@example.com" },
			"bad role":        func(u *meta.User) { u.Role = "owner" },
			"bad source":      func(u *meta.User) { u.Source = "ldap" },
			"no time":         func(u *meta.User) { u.CreatedAt = time.Time{} },
		} {
			u := valid
			mutate(&u)
			if _, err := s.CreateUser(t.Context(), u); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: error = %v, want ErrInvalid", name, err)
			}
		}
		if list, _ := s.ListUsers(t.Context()); len(list) != 0 {
			t.Errorf("invalid users were stored: %+v", list)
		}
	})

	t.Run("groups and members", func(t *testing.T) {
		s := open(t)
		ada, bob := NewUser(t, s, "ada@example.com"), NewUser(t, s, "bob@example.com")
		mobile, err := s.CreateGroup(t.Context(), "mobile", base)
		if err != nil || mobile.ID == 0 || mobile.Name != "mobile" || !mobile.CreatedAt.Equal(stored(base)) {
			t.Fatalf("CreateGroup = %+v, %v", mobile, err)
		}
		if _, err := s.CreateGroup(t.Context(), "mobile", base); !errors.Is(err, meta.ErrExists) {
			t.Errorf("duplicate group: error = %v, want ErrExists", err)
		}
		if _, err := s.CreateGroup(t.Context(), "", base); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("unnamed group: error = %v, want ErrInvalid", err)
		}
		backend, _ := s.CreateGroup(t.Context(), "backend", base)

		for _, u := range []meta.User{bob, ada, ada} { // adding twice is fine
			if err := s.AddGroupMember(t.Context(), mobile.ID, u.ID, meta.MemberManual); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.AddGroupMember(t.Context(), backend.ID, ada.ID, meta.MemberManual); err != nil {
			t.Fatal(err)
		}
		if err := s.AddGroupMember(t.Context(), 999, ada.ID, meta.MemberManual); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("unknown group: error = %v", err)
		}
		if err := s.AddGroupMember(t.Context(), mobile.ID, 999, meta.MemberManual); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("unknown user: error = %v", err)
		}
		if err := s.AddGroupMember(t.Context(), mobile.ID, ada.ID, "magic"); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("unknown source: error = %v", err)
		}

		members, err := s.ListGroupMembers(t.Context(), mobile.ID)
		if err != nil || len(members) != 2 || members[0].Email != "ada@example.com" || members[1].Email != "bob@example.com" {
			t.Errorf("ListGroupMembers = %+v, %v", members, err)
		}
		groups, err := s.ListUserGroups(t.Context(), ada.ID)
		if err != nil || len(groups) != 2 || groups[0].Name != "backend" || groups[1].Name != "mobile" {
			t.Errorf("ListUserGroups = %+v, %v", groups, err)
		}

		if err := s.RemoveGroupMember(t.Context(), mobile.ID, ada.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveGroupMember(t.Context(), mobile.ID, ada.ID); err != nil {
			t.Errorf("removing a non-member: %v", err)
		}
		if groups, _ := s.ListUserGroups(t.Context(), ada.ID); len(groups) != 1 || groups[0].Name != "backend" {
			t.Errorf("after removal: %+v", groups)
		}

		all, err := s.ListGroups(t.Context())
		if err != nil || len(all) != 2 || all[0].Name != "backend" {
			t.Errorf("ListGroups = %+v, %v", all, err)
		}
		if err := s.DeleteGroup(t.Context(), "mobile"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteGroup(t.Context(), "mobile"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("deleting twice: error = %v", err)
		}
		if _, err := s.GetGroup(t.Context(), "mobile"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetGroup after delete: error = %v", err)
		}
		if groups, _ := s.ListUserGroups(t.Context(), bob.ID); len(groups) != 0 {
			t.Errorf("membership survived its group: %+v", groups)
		}
	})

	t.Run("group sync from an identity provider", func(t *testing.T) {
		s := open(t)
		ada := NewUser(t, s, "ada@example.com")
		ids := map[string]int64{}
		for _, name := range []string{"mobile", "backend", "design", "ops"} {
			g, err := s.CreateGroup(t.Context(), name, base)
			if err != nil {
				t.Fatal(err)
			}
			ids[name] = g.ID
		}
		names := func() []string {
			groups, err := s.ListUserGroups(t.Context(), ada.ID)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, g := range groups {
				out = append(out, g.Name)
			}
			return out
		}
		if err := s.AddGroupMember(t.Context(), ids["ops"], ada.ID, meta.MemberManual); err != nil {
			t.Fatal(err)
		}

		// Groups that do not exist here are ignored, not created.
		if err := s.SyncUserGroups(t.Context(), ada.ID, []string{"mobile", "backend", "unknown-at-pubpkg"}); err != nil {
			t.Fatal(err)
		}
		if got := names(); !reflect.DeepEqual(got, []string{"backend", "mobile", "ops"}) {
			t.Errorf("after first sync: %v", got)
		}
		if all, _ := s.ListGroups(t.Context()); len(all) != 4 {
			t.Errorf("sync created groups: %+v", all)
		}

		// Leaves backend, joins design, and a claim naming ops does not
		// turn the manual membership into a synced one.
		if err := s.SyncUserGroups(t.Context(), ada.ID, []string{"mobile", "design", "ops"}); err != nil {
			t.Fatal(err)
		}
		if got := names(); !reflect.DeepEqual(got, []string{"design", "mobile", "ops"}) {
			t.Errorf("after second sync: %v", got)
		}

		// No groups claimed: only the manual membership stays.
		if err := s.SyncUserGroups(t.Context(), ada.ID, nil); err != nil {
			t.Fatal(err)
		}
		if got := names(); !reflect.DeepEqual(got, []string{"ops"}) {
			t.Errorf("after empty sync: %v", got)
		}
	})

	t.Run("grants", func(t *testing.T) {
		s := open(t)
		ada, bob := NewUser(t, s, "ada@example.com"), NewUser(t, s, "bob@example.com")
		mobile, _ := s.CreateGroup(t.Context(), "mobile", base)
		if err := s.AddGroupMember(t.Context(), mobile.ID, ada.ID, meta.MemberManual); err != nil {
			t.Fatal(err)
		}

		g1, err := s.PutGrant(t.Context(), meta.Grant{Pattern: "acme_*", GroupID: mobile.ID, Level: meta.LevelPublish, CreatedAt: base, CreatedBy: "root@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		want := meta.Grant{ID: g1.ID, Pattern: "acme_*", GroupID: mobile.ID, Level: meta.LevelPublish, CreatedAt: stored(base), CreatedBy: "root@example.com", Group: "mobile"}
		if g1.ID == 0 || !reflect.DeepEqual(g1, want) {
			t.Errorf("PutGrant\n got %+v\nwant %+v", g1, want)
		}
		g2, err := s.PutGrant(t.Context(), meta.Grant{Pattern: "foo", UserID: bob.ID, Level: meta.LevelRead, CreatedAt: base})
		if err != nil || g2.User != "bob@example.com" || g2.GroupID != 0 {
			t.Fatalf("PutGrant(user) = %+v, %v", g2, err)
		}

		// The same pattern and subject again changes the level in place.
		again, err := s.PutGrant(t.Context(), meta.Grant{Pattern: "foo", UserID: bob.ID, Level: meta.LevelAdmin, CreatedAt: base.Add(time.Hour)})
		if err != nil || again.ID != g2.ID || again.Level != meta.LevelAdmin {
			t.Errorf("second PutGrant = %+v, %v; want grant %d at admin", again, err, g2.ID)
		}
		// The same pattern for a different subject is a different grant.
		g3, err := s.PutGrant(t.Context(), meta.Grant{Pattern: "foo", UserID: ada.ID, Level: meta.LevelRead, CreatedAt: base})
		if err != nil || g3.ID == g2.ID {
			t.Errorf("PutGrant for another user = %+v, %v", g3, err)
		}

		all, err := s.ListGrants(t.Context())
		if err != nil || len(all) != 3 || all[0].Pattern != "acme_*" {
			t.Errorf("ListGrants = %+v, %v", all, err)
		}
		// Ada has her own grant and her group's; Bob only his own.
		forAda, err := s.ListUserGrants(t.Context(), ada.ID)
		if err != nil || len(forAda) != 2 || forAda[0].ID != g1.ID || forAda[1].ID != g3.ID {
			t.Errorf("ListUserGrants(ada) = %+v, %v", forAda, err)
		}
		forBob, _ := s.ListUserGrants(t.Context(), bob.ID)
		if len(forBob) != 1 || forBob[0].ID != g2.ID {
			t.Errorf("ListUserGrants(bob) = %+v", forBob)
		}

		if got, err := s.GetGrant(t.Context(), g1.ID); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("GetGrant = %+v, %v", got, err)
		}
		if err := s.DeleteGrant(t.Context(), g3.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteGrant(t.Context(), g3.ID); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("deleting twice: error = %v", err)
		}
		if _, err := s.GetGrant(t.Context(), g3.ID); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("GetGrant after delete: error = %v", err)
		}

		// A group's grants go with the group.
		if err := s.DeleteGroup(t.Context(), "mobile"); err != nil {
			t.Fatal(err)
		}
		if forAda, _ := s.ListUserGrants(t.Context(), ada.ID); len(forAda) != 0 {
			t.Errorf("grants survived their group: %+v", forAda)
		}

		for name, g := range map[string]meta.Grant{
			"no pattern":   {UserID: bob.ID, Level: meta.LevelRead, CreatedAt: base},
			"no subject":   {Pattern: "x", Level: meta.LevelRead, CreatedAt: base},
			"two subjects": {Pattern: "x", UserID: bob.ID, GroupID: 1, Level: meta.LevelRead, CreatedAt: base},
			"bad level":    {Pattern: "x", UserID: bob.ID, Level: "owner", CreatedAt: base},
			"no time":      {Pattern: "x", UserID: bob.ID, Level: meta.LevelRead},
		} {
			if _, err := s.PutGrant(t.Context(), g); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: error = %v, want ErrInvalid", name, err)
			}
		}
		if _, err := s.PutGrant(t.Context(), meta.Grant{Pattern: "x", UserID: 999, Level: meta.LevelRead, CreatedAt: base}); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("grant for an unknown user: error = %v, want ErrNotFound", err)
		}
	})

	t.Run("publishing a new package grants its owner", func(t *testing.T) {
		s := open(t)
		ada, bob := NewUser(t, s, "ada@example.com"), NewUser(t, s, "bob@example.com")
		upload := func(id string) {
			t.Helper()
			err := s.CreateUpload(t.Context(), meta.Upload{ID: id, ArchiveKey: "archives/" + id, Owner: "x", TokenID: 1, Size: 1, SHA256: "aa", CreatedAt: base})
			if err != nil {
				t.Fatal(err)
			}
		}
		upload("u1")
		if _, err := s.PublishUpload(t.Context(), "u1", NewVersion("foo", "1.0.0", base), meta.PublishOptions{RequireNew: true, OwnerUserID: ada.ID}); err != nil {
			t.Fatal(err)
		}
		grants, _ := s.ListUserGrants(t.Context(), ada.ID)
		if len(grants) != 1 || grants[0].Pattern != "foo" || grants[0].Level != meta.LevelAdmin {
			t.Fatalf("owner grants = %+v", grants)
		}

		// Bob believed the package was new. It is not, so nothing happens.
		upload("u2")
		_, err := s.PublishUpload(t.Context(), "u2", NewVersion("foo", "1.1.0", base), meta.PublishOptions{RequireNew: true, OwnerUserID: bob.ID})
		if !errors.Is(err, meta.ErrPackageExists) {
			t.Fatalf("error = %v, want ErrPackageExists", err)
		}
		if _, err := s.GetVersion(t.Context(), "foo", "1.1.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Error("the refused publish stored its version")
		}
		if u, _ := s.GetUpload(t.Context(), "u2"); u.Done {
			t.Error("the refused publish consumed its upload")
		}

		// A later version by someone with access adds no grant.
		if _, err := s.PublishUpload(t.Context(), "u2", NewVersion("foo", "1.1.0", base), meta.PublishOptions{OwnerUserID: bob.ID}); err != nil {
			t.Fatal(err)
		}
		if grants, _ := s.ListUserGrants(t.Context(), bob.ID); len(grants) != 0 {
			t.Errorf("a later version granted ownership: %+v", grants)
		}
	})

	t.Run("racing creators of one package", func(t *testing.T) {
		s := open(t)
		const racers = 8
		users := make([]meta.User, racers)
		for i := range users {
			users[i] = NewUser(t, s, fmt.Sprintf("u%d@example.com", i))
			err := s.CreateUpload(t.Context(), meta.Upload{ID: fmt.Sprint("r", i), ArchiveKey: fmt.Sprint("archives/r", i), Owner: "x", TokenID: 1, Size: 1, SHA256: "aa", CreatedAt: base})
			if err != nil {
				t.Fatal(err)
			}
		}
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := range users {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Different versions, so only the package's newness conflicts.
				_, err := s.PublishUpload(t.Context(), fmt.Sprint("r", i), NewVersion("foo", fmt.Sprintf("1.%d.0", i), base),
					meta.PublishOptions{RequireNew: true, OwnerUserID: users[i].ID})
				switch {
				case err == nil:
					wins.Add(1)
				case !errors.Is(err, meta.ErrPackageExists):
					t.Errorf("error = %v", err)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d creators succeeded, want 1", wins.Load())
		}
		all, _ := s.ListGrants(t.Context())
		if len(all) != 1 {
			t.Errorf("%d owner grants, want 1: %+v", len(all), all)
		}
	})

	t.Run("sessions", func(t *testing.T) {
		s := open(t)
		ada, bob := NewUser(t, s, "ada@example.com"), NewUser(t, s, "bob@example.com")
		in := meta.Session{ID: "s1", UserID: ada.ID, CSRF: "c1", CreatedAt: base, ExpiresAt: base.Add(time.Hour)}
		if err := s.CreateSession(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		want := in
		want.CreatedAt, want.ExpiresAt = stored(in.CreatedAt), stored(in.ExpiresAt)
		if got, err := s.GetSession(t.Context(), "s1"); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("GetSession = %+v, %v", got, err)
		}
		if _, err := s.GetSession(t.Context(), "nope"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("unknown session: error = %v", err)
		}
		if err := s.CreateSession(t.Context(), meta.Session{ID: "sx", UserID: 999, CSRF: "c", CreatedAt: base, ExpiresAt: base}); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("session for an unknown user: error = %v", err)
		}
		if err := s.CreateSession(t.Context(), meta.Session{ID: "sx", UserID: ada.ID, CreatedAt: base, ExpiresAt: base}); !errors.Is(err, meta.ErrInvalid) {
			t.Errorf("session without a CSRF token: error = %v", err)
		}

		for id, sess := range map[string]meta.Session{
			"s2": {UserID: ada.ID, ExpiresAt: base.Add(2 * time.Hour)},
			"s3": {UserID: bob.ID, ExpiresAt: base.Add(time.Hour)},
			"s4": {UserID: bob.ID, ExpiresAt: base.Add(3 * time.Hour)},
		} {
			sess.ID, sess.CSRF, sess.CreatedAt = id, "c", base
			if err := s.CreateSession(t.Context(), sess); err != nil {
				t.Fatal(err)
			}
		}
		present := func(id string) bool {
			_, err := s.GetSession(t.Context(), id)
			return err == nil
		}

		if n, err := s.DeleteExpiredSessions(t.Context(), base.Add(90*time.Minute)); err != nil || n != 2 {
			t.Errorf("DeleteExpiredSessions = %d, %v; want 2", n, err)
		}
		if present("s1") || !present("s2") || present("s3") || !present("s4") {
			t.Error("the wrong sessions expired")
		}
		if err := s.DeleteUserSessions(t.Context(), bob.ID); err != nil {
			t.Fatal(err)
		}
		if !present("s2") || present("s4") {
			t.Error("DeleteUserSessions removed the wrong sessions")
		}
		if err := s.DeleteSession(t.Context(), "s2"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteSession(t.Context(), "s2"); err != nil {
			t.Errorf("deleting twice: %v", err)
		}
		if present("s2") {
			t.Error("the session survived DeleteSession")
		}
	})

	t.Run("audit log", func(t *testing.T) {
		s := open(t)
		for i := range 5 {
			actor := "ada@example.com"
			if i%2 == 1 {
				actor = "bob@example.com"
			}
			err := s.AppendAudit(t.Context(), meta.AuditEvent{
				Time: base.Add(time.Duration(i) * time.Minute), Actor: actor, Action: []string{"token.create", "package.publish"}[i%2],
				Target: fmt.Sprint("t", i), Details: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)), RequestID: "req", RemoteAddr: "10.0.0.1",
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := s.AppendAudit(t.Context(), meta.AuditEvent{Time: base, Actor: "cli", Action: "user.create"}); err != nil {
			t.Fatalf("event without details: %v", err)
		}

		all, err := s.ListAudit(t.Context(), meta.AuditFilter{})
		if err != nil || len(all) != 6 {
			t.Fatalf("ListAudit = %d events, %v", len(all), err)
		}
		// Newest first.
		if all[0].Action != "user.create" || string(all[0].Details) != "{}" || all[1].Target != "t4" || all[5].Target != "t0" {
			t.Errorf("order or content: %+v", all)
		}
		first := all[5]
		if !first.Time.Equal(stored(base)) || first.Actor != "ada@example.com" || string(first.Details) != `{"n":0}` || first.RequestID != "req" || first.RemoteAddr != "10.0.0.1" {
			t.Errorf("event = %+v", first)
		}

		page, _ := s.ListAudit(t.Context(), meta.AuditFilter{Limit: 2})
		if len(page) != 2 || page[1].Target != "t4" {
			t.Errorf("first page = %+v", page)
		}
		next, _ := s.ListAudit(t.Context(), meta.AuditFilter{Limit: 2, Before: page[1].ID})
		if len(next) != 2 || next[0].Target != "t3" || next[1].Target != "t2" {
			t.Errorf("second page = %+v", next)
		}

		for name, c := range map[string]struct {
			f    meta.AuditFilter
			want int
		}{
			"actor":            {meta.AuditFilter{Actor: "bob@example.com"}, 2},
			"action":           {meta.AuditFilter{Action: "token.create"}, 3},
			"target":           {meta.AuditFilter{Target: "t3"}, 1},
			"actor and action": {meta.AuditFilter{Actor: "ada@example.com", Action: "package.publish"}, 0},
		} {
			if got, err := s.ListAudit(t.Context(), c.f); err != nil || len(got) != c.want {
				t.Errorf("filter by %s: %d events, %v; want %d", name, len(got), err, c.want)
			}
		}

		for name, e := range map[string]meta.AuditEvent{
			"no time":     {Actor: "a", Action: "b"},
			"no actor":    {Time: base, Action: "b"},
			"no action":   {Time: base, Actor: "a"},
			"bad details": {Time: base, Actor: "a", Action: "b", Details: json.RawMessage("{")},
		} {
			if err := s.AppendAudit(t.Context(), e); !errors.Is(err, meta.ErrInvalid) {
				t.Errorf("%s: error = %v, want ErrInvalid", name, err)
			}
		}
	})
}
