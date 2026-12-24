package manage_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/metatest"
)

// lifecycle is an env with blob storage and a record of what was reindexed.
type lifecycle struct {
	*env
	blobs     blob.Store
	reindexed []string
}

func newLifecycle(t *testing.T) *lifecycle {
	e := &lifecycle{env: newEnv(t)}
	blobs, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.blobs = blobs
	e.svc.Blobs = blobs
	e.svc.Reindex = func(_ context.Context, pkg string) error {
		e.reindexed = append(e.reindexed, pkg)
		return nil
	}
	return e
}

// add publishes another version of a package, with an archive in storage.
func (e *lifecycle) add(name, version string) {
	e.t.Helper()
	v := metatest.NewVersion(name, version, now)
	if _, err := e.blobs.Put(e.t.Context(), v.ArchiveKey, strings.NewReader("archive")); err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.CreateVersion(e.t.Context(), v); err != nil {
		e.t.Fatal(err)
	}
}

func status(err error) int {
	var me *manage.Error
	if errors.As(err, &me) {
		return me.Status
	}
	if err == nil {
		return 0
	}
	return -1
}

func TestRetract(t *testing.T) {
	e := newLifecycle(t)
	ctx := t.Context()
	e.pkg("foo", e.ada)
	e.add("foo", "1.1.0")
	if _, err := e.svc.PutGrant(ctx, e.root, manage.GrantInput{Pattern: "foo", User: "bob@example.com", Level: meta.LevelPublish}); err != nil {
		t.Fatal(err)
	}
	carol := e.user("carol@example.com", meta.RoleMember)

	// Publishing is not enough, and someone without access learns nothing.
	if got := status(e.svc.SetRetracted(ctx, e.bob, "foo", "1.1.0", true)); got != http.StatusForbidden {
		t.Errorf("a publisher retracting: status %d", got)
	}
	e.svc.Access.Policy.ReadMode = access.ReadRestricted
	if got := status(e.svc.SetRetracted(ctx, carol, "foo", "1.1.0", true)); got != http.StatusNotFound {
		t.Errorf("a stranger retracting: status %d", got)
	}
	for _, c := range []struct{ pkg, version string }{{"nope", "1.0.0"}, {"foo", "9.9.9"}, {"foo", "not a version"}} {
		if got := status(e.svc.SetRetracted(ctx, e.ada, c.pkg, c.version, true)); got != http.StatusNotFound {
			t.Errorf("retracting %s %s: status %d", c.pkg, c.version, got)
		}
	}

	// The version may be written as the client would write it.
	if err := e.svc.SetRetracted(ctx, e.ada, "foo", "01.1.0", true); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.store.GetVersion(ctx, "foo", "1.1.0"); !v.Retracted {
		t.Error("the version is not retracted")
	}
	// Doing it again changes and records nothing.
	if err := e.svc.SetRetracted(ctx, e.ada, "foo", "1.1.0", true); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetRetracted(ctx, nil, "foo", "1.1.0", false); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.store.GetVersion(ctx, "foo", "1.1.0"); v.Retracted {
		t.Error("the retraction was not taken back")
	}
	if got := strings.Join(e.reindexed, " "); got != "foo foo" {
		t.Errorf("reindexed %q, want twice", got)
	}
	actions := e.audited()
	if got := actions[len(actions)-2:]; got[0] != "ada@example.com version.retract foo" || got[1] != "cli version.restore foo" {
		t.Errorf("audit log ends with %v", got)
	}
}

func TestDiscontinue(t *testing.T) {
	e := newLifecycle(t)
	ctx := t.Context()
	e.pkg("foo", e.ada)

	if got := status(e.svc.SetDiscontinued(ctx, e.bob, "foo", true, "")); got != http.StatusNotFound && got != http.StatusForbidden {
		t.Errorf("someone else discontinuing: status %d", got)
	}
	for _, bad := range []string{"Not-A-Name", "foo", "has space"} {
		if got := status(e.svc.SetDiscontinued(ctx, e.ada, "foo", true, bad)); got != http.StatusBadRequest {
			t.Errorf("replacement %q: status %d", bad, got)
		}
	}
	if err := e.svc.SetDiscontinued(ctx, e.ada, "foo", true, " foo_next "); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.store.GetPackage(ctx, "foo"); !p.Discontinued || p.ReplacedBy != "foo_next" {
		t.Errorf("package = %+v", p)
	}
	if err := e.svc.SetDiscontinued(ctx, e.ada, "foo", false, "ignored"); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.store.GetPackage(ctx, "foo"); p.Discontinued || p.ReplacedBy != "" {
		t.Errorf("package = %+v", p)
	}
	actions := e.audited()
	if got := actions[len(actions)-2:]; got[0] != "ada@example.com package.discontinue foo" || got[1] != "ada@example.com package.restore foo" {
		t.Errorf("audit log ends with %v", got)
	}
}

func TestDeleteVersion(t *testing.T) {
	e := newLifecycle(t)
	ctx := t.Context()
	e.pkg("foo", e.ada)
	e.add("foo", "1.1.0")
	key := metatest.NewVersion("foo", "1.1.0", now).ArchiveKey

	// Even the package's own administrator may not delete.
	if _, err := e.svc.DeleteVersion(ctx, e.ada, "foo", "1.1.0"); status(err) != http.StatusForbidden {
		t.Errorf("a package administrator deleting: %v", err)
	}
	if _, err := e.svc.DeleteVersion(ctx, e.root, "foo", "9.9.9"); status(err) != http.StatusNotFound {
		t.Errorf("deleting an unknown version: %v", err)
	}
	if _, err := e.svc.DeleteVersion(ctx, e.root, "nope", "1.0.0"); status(err) != http.StatusNotFound {
		t.Errorf("deleting in an unknown package: %v", err)
	}

	gone, err := e.svc.DeleteVersion(ctx, e.root, "foo", "1.1.0")
	if err != nil || gone {
		t.Fatalf("DeleteVersion = %v, %v", gone, err)
	}
	if _, err := e.blobs.Stat(ctx, key); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("the archive is still in storage: %v", err)
	}
	if _, err := e.store.GetVersion(ctx, "foo", "1.1.0"); !errors.Is(err, meta.ErrNotFound) {
		t.Errorf("the version is still there: %v", err)
	}
	if !slices.Contains(e.reindexed, "foo") {
		t.Error("the package was not reindexed")
	}
	if actions := e.audited(); actions[len(actions)-1] != "root@example.com version.delete foo" {
		t.Errorf("audit log ends with %v", actions[len(actions)-1])
	}

	// The last version takes the package with it, and its owner's grant.
	e.reindexed = nil
	gone, err = e.svc.DeleteVersion(ctx, nil, "foo", "1.0.0")
	if err != nil || !gone {
		t.Fatalf("deleting the last version = %v, %v", gone, err)
	}
	if _, err := e.store.GetPackage(ctx, "foo"); !errors.Is(err, meta.ErrNotFound) {
		t.Errorf("the package is still there: %v", err)
	}
	if grants, _ := e.store.ListGrants(ctx); len(grants) != 0 {
		t.Errorf("grants left: %+v", grants)
	}
	if len(e.reindexed) != 0 {
		t.Errorf("a deleted package was reindexed: %v", e.reindexed)
	}
}

func TestDeletePackage(t *testing.T) {
	e := newLifecycle(t)
	ctx := t.Context()
	e.pkg("foo", e.ada)
	e.add("foo", "1.1.0")
	e.add("foo", "2.0.0")
	e.pkg("bar", e.bob)

	if _, err := e.svc.DeletePackage(ctx, e.ada, "foo"); status(err) != http.StatusForbidden {
		t.Errorf("a package administrator deleting: %v", err)
	}
	if _, err := e.svc.DeletePackage(ctx, e.root, "nope"); status(err) != http.StatusNotFound {
		t.Errorf("deleting an unknown package: %v", err)
	}
	n, err := e.svc.DeletePackage(ctx, e.root, "foo")
	if err != nil || n != 3 {
		t.Fatalf("DeletePackage = %d, %v", n, err)
	}
	for _, version := range []string{"1.1.0", "2.0.0"} {
		if _, err := e.blobs.Stat(ctx, metatest.NewVersion("foo", version, now).ArchiveKey); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("the archive of %s is still in storage: %v", version, err)
		}
	}
	if names, _ := e.store.ListPackageNames(ctx); len(names) != 1 || names[0] != "bar" {
		t.Errorf("packages left: %v", names)
	}
	events, _ := e.store.ListAudit(ctx, meta.AuditFilter{Action: "package.delete"})
	if len(events) != 1 || events[0].Target != "foo" || events[0].Actor != "root@example.com" ||
		!strings.Contains(string(events[0].Details), `"2.0.0"`) {
		t.Errorf("audit = %+v", events)
	}
}
