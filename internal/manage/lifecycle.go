package manage

import (
	"context"
	"errors"
	"strings"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/events"
	"github.com/kem-labs/pubpkg/internal/pubsemver"
	"github.com/kem-labs/pubpkg/internal/pubspec"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// packageAdmin checks that pkg exists and that the actor administers it.
// Someone who may not even read the package is told it does not exist.
func (s *Service) packageAdmin(ctx context.Context, by *access.Actor, pkg string) error {
	missing := notFound("There is no package %q.", pkg)
	if _, err := s.Meta.GetPackage(ctx, pkg); errors.Is(err, meta.ErrNotFound) {
		return missing
	} else if err != nil {
		return err
	}
	if isAdmin(by) {
		return nil
	}
	level, err := s.Access.Level(ctx, by, pkg)
	if err != nil {
		return err
	}
	switch {
	case level >= access.Admin:
		return nil
	case level >= access.Read:
		return &Error{Status: ErrForbidden.Status, Code: ErrForbidden.Code,
			Message: "You are not allowed to do this. It needs an administrator of " + pkg + "."}
	}
	return missing
}

// version finds the version of pkg that text names, written with or without
// leading zeros.
func (s *Service) version(ctx context.Context, pkg, text string) (meta.Version, error) {
	missing := notFound("Package %s has no version %q.", pkg, text)
	pv, err := pubsemver.Parse(strings.TrimSpace(text))
	if err != nil {
		return meta.Version{}, missing
	}
	v, err := s.Meta.GetVersion(ctx, pkg, pv.Canonical())
	if errors.Is(err, meta.ErrNotFound) {
		return meta.Version{}, missing
	}
	return v, err
}

// reindex brings the search entry of a package up to date after a change
// to its versions. A failure is logged: the change itself has been made,
// and the index is rebuilt when the server next starts.
func (s *Service) reindex(ctx context.Context, pkg string) {
	if s.Reindex == nil {
		return
	}
	if err := s.Reindex(context.WithoutCancel(ctx), pkg); err != nil && s.Logger != nil {
		s.Logger.ErrorContext(ctx, "could not index a changed package", "package", pkg, "error", err)
	}
}

// SetRetracted retracts a version, or takes a retraction back. A retracted
// version stays downloadable, so that builds pinned to it keep working, but
// the pub client no longer picks it when resolving and warns those who have
// it. It needs an administrator of the package.
func (s *Service) SetRetracted(ctx context.Context, by *access.Actor, pkg, version string, retracted bool) error {
	if err := s.packageAdmin(ctx, by, pkg); err != nil {
		return err
	}
	v, err := s.version(ctx, pkg, version)
	if err != nil {
		return err
	}
	if v.Retracted == retracted {
		return nil
	}
	if err := s.Meta.SetRetracted(ctx, pkg, v.Canonical, retracted, s.now()); errors.Is(err, meta.ErrNotFound) {
		return notFound("Package %s has no version %q.", pkg, version)
	} else if err != nil {
		return err
	}
	s.reindex(ctx, pkg)
	action, event := "version.retract", events.VersionRetracted
	if !retracted {
		action, event = "version.restore", events.VersionRestored
	}
	s.Audit.Record(ctx, audit.ActorName(by), action, pkg, map[string]any{"version": v.Version})
	s.Events.Emit(ctx, events.Event{Type: event, Actor: audit.ActorName(by), Package: pkg, Version: v.Version})
	return nil
}

// SetDiscontinued marks a package as no longer maintained, optionally naming
// the package to use instead, or takes the mark back. The pub client then
// tells those who depend on it. It needs an administrator of the package.
func (s *Service) SetDiscontinued(ctx context.Context, by *access.Actor, pkg string, discontinued bool, replacedBy string) error {
	if err := s.packageAdmin(ctx, by, pkg); err != nil {
		return err
	}
	replacedBy = strings.TrimSpace(replacedBy)
	if !discontinued {
		replacedBy = ""
	}
	if replacedBy != "" {
		if err := pubspec.ValidateName(replacedBy); err != nil {
			return invalid("The replacement %q is not a package name.", replacedBy)
		}
		if replacedBy == pkg {
			return invalid("A package cannot be replaced by itself.")
		}
	}
	if err := s.Meta.SetDiscontinued(ctx, pkg, discontinued, replacedBy, s.now()); errors.Is(err, meta.ErrNotFound) {
		return notFound("There is no package %q.", pkg)
	} else if err != nil {
		return err
	}
	s.reindex(ctx, pkg)
	if discontinued {
		s.Audit.Record(ctx, audit.ActorName(by), "package.discontinue", pkg, map[string]any{"replaced_by": replacedBy})
		e := events.Event{Type: events.PackageDiscontinued, Actor: audit.ActorName(by), Package: pkg}
		if replacedBy != "" {
			e.Details = map[string]any{"replaced_by": replacedBy}
		}
		s.Events.Emit(ctx, e)
	} else {
		s.Audit.Record(ctx, audit.ActorName(by), "package.restore", pkg, nil)
		s.Events.Emit(ctx, events.Event{Type: events.PackageRestored, Actor: audit.ActorName(by), Package: pkg})
	}
	return nil
}

// deleteArchives removes the archives of deleted versions and returns how
// many could not be removed. Those are left behind in storage and logged;
// nothing refers to them any more.
func (s *Service) deleteArchives(ctx context.Context, versions []meta.Version) (left int) {
	if s.Blobs == nil {
		return 0
	}
	for _, v := range versions {
		if s.Docs != nil {
			if err := s.Docs.Delete(context.WithoutCancel(ctx), v.Package, v.Version); err != nil && s.Logger != nil {
				s.Logger.ErrorContext(ctx, "could not delete the documentation of a deleted version",
					"package", v.Package, "version", v.Version, "error", err)
			}
		}
		if v.ArchiveKey == "" {
			continue
		}
		if err := s.Blobs.Delete(context.WithoutCancel(ctx), v.ArchiveKey); err != nil {
			left++
			if s.Logger != nil {
				s.Logger.ErrorContext(ctx, "could not delete the archive of a deleted version",
					"package", v.Package, "version", v.Version, "key", v.ArchiveKey, "error", err)
			}
		}
	}
	return left
}

// DeleteVersion removes one version for good: its archive, its pages and
// its entry in the listing. Builds that depend on it stop working. Its
// number cannot be published again. Deleting the only version of a package
// deletes the package. It needs a server administrator; retracting is the
// gentler tool and is open to the package's own administrators.
func (s *Service) DeleteVersion(ctx context.Context, by *access.Actor, pkg, version string) (packageGone bool, err error) {
	if !isAdmin(by) {
		return false, ErrForbidden
	}
	if _, err := s.Meta.GetPackage(ctx, pkg); errors.Is(err, meta.ErrNotFound) {
		return false, notFound("There is no package %q.", pkg)
	} else if err != nil {
		return false, err
	}
	v, err := s.version(ctx, pkg, version)
	if err != nil {
		return false, err
	}
	removed, gone, err := s.Meta.DeleteVersion(ctx, pkg, v.Canonical, s.now())
	if errors.Is(err, meta.ErrNotFound) {
		return false, notFound("Package %s has no version %q.", pkg, version)
	} else if err != nil {
		return false, err
	}
	left := s.deleteArchives(ctx, []meta.Version{removed})
	if !gone {
		s.reindex(ctx, pkg)
	}
	details := map[string]any{"version": removed.Version, "sha256": removed.ArchiveSHA256, "package_deleted": gone}
	if left > 0 {
		details["archives_left_in_storage"] = left
	}
	s.Audit.Record(ctx, audit.ActorName(by), "version.delete", pkg, details)
	s.Events.Emit(ctx, events.Event{Type: events.VersionDeleted, Actor: audit.ActorName(by), Package: pkg, Version: removed.Version,
		Details: map[string]any{"archive_sha256": removed.ArchiveSHA256}})
	if gone {
		s.Events.Emit(ctx, events.Event{Type: events.PackageDeleted, Actor: audit.ActorName(by), Package: pkg,
			Details: map[string]any{"versions": []string{removed.Version}}})
	}
	return gone, nil
}

// DeletePackage removes a package for good, with every version, the grants
// on its name and its download counts. The name is free afterwards. It
// needs a server administrator.
func (s *Service) DeletePackage(ctx context.Context, by *access.Actor, pkg string) (versions int, err error) {
	if !isAdmin(by) {
		return 0, ErrForbidden
	}
	removed, err := s.Meta.DeletePackage(ctx, pkg)
	if errors.Is(err, meta.ErrNotFound) {
		return 0, notFound("There is no package %q.", pkg)
	} else if err != nil {
		return 0, err
	}
	left := s.deleteArchives(ctx, removed)
	names := make([]string, len(removed))
	for i, v := range removed {
		names[i] = v.Version
	}
	details := map[string]any{"versions": names}
	if left > 0 {
		details["archives_left_in_storage"] = left
	}
	s.Audit.Record(ctx, audit.ActorName(by), "package.delete", pkg, details)
	s.Events.Emit(ctx, events.Event{Type: events.PackageDeleted, Actor: audit.ActorName(by), Package: pkg,
		Details: map[string]any{"versions": names}})
	return len(removed), nil
}
