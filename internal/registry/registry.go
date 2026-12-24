// Package registry implements what the package repository does: accepting
// uploads, publishing them, and serving versions and archives. It knows
// nothing about HTTP.
package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/policy"
	"github.com/kem-labs/pubpkg/internal/pubsemver"
	"github.com/kem-labs/pubpkg/internal/pubspec"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Error is a failure caused by the request, with a message meant for the
// person who made it. Any other error from this package is an internal
// failure whose details must not be shown to clients.
type Error struct {
	// Status is the HTTP status that fits the failure.
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func userError(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// Service is the registry.
type Service struct {
	Meta   meta.Store
	Blobs  blob.Store
	Logger *slog.Logger
	// MaxArchiveBytes is the largest archive accepted, compressed.
	MaxArchiveBytes int64
	// Limits bounds the work done while reading an archive.
	Limits archive.Limits

	// Access decides who may publish what.
	Access *access.Engine
	// Rules are the configured publish rules; nil allows everything.
	Rules *policy.Rules
	// Upstream, if set, makes publishing a new package fail when the
	// upstream repository already has one of that name.
	Upstream *policy.Upstream
	// Webhook, if set, is asked about every publish.
	Webhook *policy.Webhook
	// Audit records publishes and refusals; nil records nothing.
	Audit *audit.Recorder
	// OnPublish, if set, is called after a version is published, with the
	// package's name. It keeps what is derived from packages up to date.
	OnPublish func(ctx context.Context, pkg string)
	// Notify, if set, is told about each published version after
	// OnPublish: whoever wants to know that it happened.
	Notify func(ctx context.Context, v meta.Version, newPackage bool)
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Upload stores an archive read from body as a pending upload and returns
// its ID. Nothing is published until Finalize is called with that ID.
func (s *Service) Upload(ctx context.Context, p *access.Actor, body io.Reader) (string, error) {
	var raw [16]byte
	rand.Read(raw[:]) // never fails; see crypto/rand
	id := hex.EncodeToString(raw[:])
	key := "archives/" + id[:2] + "/" + id + ".tar.gz"

	// Read one byte past the limit to tell "exactly at the limit" from "over".
	hash := sha256.New()
	limited := io.LimitReader(body, s.MaxArchiveBytes+1)
	info, err := s.Blobs.Put(ctx, key, io.TeeReader(limited, hash))
	if err != nil {
		return "", fmt.Errorf("storing upload: %w", err)
	}

	switch {
	case info.Size > s.MaxArchiveBytes:
		s.deleteBlob(ctx, key)
		return "", userError(http.StatusRequestEntityTooLarge, "archive_too_large",
			"The package archive is larger than the %s this server accepts.", formatSize(s.MaxArchiveBytes))
	case info.Size == 0:
		s.deleteBlob(ctx, key)
		return "", userError(http.StatusBadRequest, "invalid_archive", "The uploaded package archive is empty.")
	}

	err = s.Meta.CreateUpload(ctx, meta.Upload{
		ID:         id,
		ArchiveKey: key,
		Owner:      p.User.Email,
		TokenID:    p.TokenID,
		Size:       info.Size,
		SHA256:     hex.EncodeToString(hash.Sum(nil)),
		CreatedAt:  s.now(),
	})
	if err != nil {
		s.deleteBlob(ctx, key)
		return "", fmt.Errorf("recording upload: %w", err)
	}
	return id, nil
}

// RecordFailure stores a refused upload and returns its ID, so that Finalize
// can report the reason. The dart client shows a server's message only for
// the finalize request; an error returned for the upload itself would reach
// the user as a bare "Failed to upload the package."
func (s *Service) RecordFailure(ctx context.Context, p *access.Actor, reason *Error) (string, error) {
	var raw [16]byte
	rand.Read(raw[:]) // never fails; see crypto/rand
	id := hex.EncodeToString(raw[:])
	err := s.Meta.CreateUpload(ctx, meta.Upload{
		ID:           id,
		Owner:        p.User.Email,
		TokenID:      p.TokenID,
		CreatedAt:    s.now(),
		ErrorCode:    reason.Code,
		ErrorMessage: reason.Message,
	})
	if err != nil {
		return "", fmt.Errorf("recording refused upload: %w", err)
	}
	return id, nil
}

// Published identifies a version that Finalize published.
type Published struct {
	Package string
	Version string
}

// Finalize validates a pending upload and publishes it, if the actor may
// publish that package and the publish rules allow it. Calling it again for
// an upload that was already published returns the same result, so a client
// that retries after a lost response is told the truth. selfURL is this
// server's public address.
func (s *Service) Finalize(ctx context.Context, p *access.Actor, uploadID, selfURL string) (Published, error) {
	u, err := s.Meta.GetUpload(ctx, uploadID)
	if errors.Is(err, meta.ErrNotFound) {
		return Published{}, userError(http.StatusBadRequest, "upload_not_found",
			"This upload is unknown or has expired. Run the publish command again.")
	}
	if err != nil {
		return Published{}, fmt.Errorf("loading upload: %w", err)
	}
	if u.TokenID != p.TokenID {
		// Do not reveal that the ID exists.
		return Published{}, userError(http.StatusBadRequest, "upload_not_found",
			"This upload is unknown or has expired. Run the publish command again.")
	}
	if u.Done {
		return Published{Package: u.Package, Version: u.Version}, nil
	}
	if u.Failed() {
		// Kept until it expires, so a retried finalize gets the same answer.
		return Published{}, &Error{Status: http.StatusBadRequest, Code: u.ErrorCode, Message: u.ErrorMessage}
	}

	rc, _, err := s.Blobs.Open(ctx, u.ArchiveKey)
	if err != nil {
		return Published{}, fmt.Errorf("opening upload: %w", err)
	}
	contents, err := archive.Read(rc, s.Limits)
	rc.Close()
	if err != nil {
		var inv *archive.InvalidError
		if errors.As(err, &inv) {
			s.discard(ctx, u)
			return Published{}, userError(http.StatusBadRequest, "invalid_archive", "Package rejected: %s.", inv.Error())
		}
		return Published{}, err
	}

	spec, err := pubspec.Parse(contents.Pubspec)
	if err != nil {
		s.discard(ctx, u)
		return Published{}, userError(http.StatusBadRequest, "invalid_pubspec", "Package rejected: %s.", err.Error())
	}

	v := meta.Version{
		Package:       spec.Name,
		Version:       spec.Version.String(),
		Canonical:     spec.Version.Canonical(),
		Pubspec:       spec.JSON,
		PubspecYAML:   string(contents.Pubspec),
		Readme:        contents.Readme,
		Changelog:     contents.Changelog,
		Example:       contents.Example,
		ExamplePath:   contents.ExamplePath,
		License:       contents.License,
		Imports:       contents.Imports,
		Analyzed:      true,
		ArchiveKey:    u.ArchiveKey,
		ArchiveSHA256: u.SHA256,
		ArchiveSize:   u.Size,
		Uploader:      p.User.Email,
		PublishedAt:   s.now(),
	}
	request := policy.Publish{
		Package: v.Package, Version: v.Version, PreRelease: spec.Version.IsPreRelease(), Uploader: v.Uploader,
		Pubspec: v.Pubspec, ArchiveSHA256: v.ArchiveSHA256, ArchiveSize: v.ArchiveSize, SelfURL: selfURL,
	}

	// Whether the package exists decides which rules apply, and can change
	// between the check and the publish. The publish then fails with
	// ErrPackageExists and the checks run again.
	for attempt := 0; ; attempt++ {
		opts, err := s.authorize(ctx, p, &request)
		if err != nil {
			var refused *Error
			if errors.As(err, &refused) {
				s.discard(ctx, u)
				s.Audit.Record(ctx, v.Uploader, "publish.refuse", v.Package,
					map[string]any{"version": v.Version, "code": refused.Code, "reason": refused.Message})
			}
			return Published{}, err
		}

		already, err := s.Meta.PublishUpload(ctx, u.ID, v, opts)
		switch {
		case errors.Is(err, meta.ErrPackageExists) && attempt < 2:
			continue
		case errors.Is(err, meta.ErrVersionExists):
			s.discard(ctx, u)
			return Published{}, userError(http.StatusBadRequest, "version_exists",
				"Version %s of package %s already exists. A published version cannot be replaced; increase the version number and publish again.",
				v.Version, v.Package)
		case errors.Is(err, meta.ErrVersionDeleted):
			s.discard(ctx, u)
			return Published{}, userError(http.StatusBadRequest, "version_deleted",
				"Version %s of package %s was published before and then deleted. A version number is never used twice; increase it and publish again.",
				v.Version, v.Package)
		case errors.Is(err, meta.ErrNotFound):
			// The upload was discarded by a concurrent request.
			return Published{}, userError(http.StatusBadRequest, "upload_not_found",
				"This upload is unknown or has expired. Run the publish command again.")
		case err != nil:
			return Published{}, fmt.Errorf("publishing: %w", err)
		}
		if already {
			// A concurrent finalize of the same upload won; report its result.
			if done, err := s.Meta.GetUpload(ctx, u.ID); err == nil && done.Done {
				return Published{Package: done.Package, Version: done.Version}, nil
			}
			return Published{Package: v.Package, Version: v.Version}, nil
		}
		details := map[string]any{
			"version": v.Version, "sha256": v.ArchiveSHA256, "size": v.ArchiveSize, "new_package": request.NewPackage,
		}
		if p != nil && p.Workload != "" {
			// Published by a CI job with its platform's identity token.
			details["workload"] = p.Workload
		}
		s.Audit.Record(ctx, v.Uploader, "package.publish", v.Package, details)
		break
	}

	if s.OnPublish != nil {
		s.OnPublish(ctx, v.Package)
	}
	if s.Notify != nil {
		s.Notify(ctx, v, request.NewPackage)
	}
	s.Logger.InfoContext(ctx, "package published",
		"package", v.Package, "version", v.Version, "uploader", v.Uploader,
		"size", v.ArchiveSize, "sha256", v.ArchiveSHA256)
	return Published{Package: v.Package, Version: v.Version}, nil
}

// authorize decides whether the actor may publish what request describes,
// filling in request.NewPackage. A refusal is an *Error.
func (s *Service) authorize(ctx context.Context, p *access.Actor, request *policy.Publish) (meta.PublishOptions, error) {
	_, err := s.Meta.GetPackage(ctx, request.Package)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		request.NewPackage = true
	case err != nil:
		return meta.PublishOptions{}, fmt.Errorf("loading package: %w", err)
	default:
		request.NewPackage = false
	}

	if request.NewPackage {
		ok, err := s.Access.CanCreate(ctx, p, request.Package)
		if err != nil {
			return meta.PublishOptions{}, fmt.Errorf("checking access: %w", err)
		}
		if !ok {
			return meta.PublishOptions{}, s.forbidden(p, request.Package,
				"Package %s does not exist yet and you are not allowed to create it. Ask an administrator of this server for publish access to that name.")
		}
	} else {
		level, err := s.Access.Level(ctx, p, request.Package)
		if err != nil {
			return meta.PublishOptions{}, fmt.Errorf("checking access: %w", err)
		}
		if level < access.Publish {
			return meta.PublishOptions{}, s.forbidden(p, request.Package,
				"You are not allowed to publish package %s. Ask one of its administrators, or an administrator of this server, for publish access.")
		}
	}

	if err := s.Rules.Check(*request); err != nil {
		return meta.PublishOptions{}, refusal(err)
	}

	if request.NewPackage && s.Upstream != nil {
		taken, err := s.Upstream.Exists(ctx, request.Package)
		if err != nil {
			// Not knowing is not a reason to let the name through.
			s.Logger.WarnContext(ctx, "upstream name check failed", "package", request.Package, "error", err)
			return meta.PublishOptions{}, userError(http.StatusBadRequest, "upstream_unavailable",
				"This server checks new package names against %s before accepting them, and that check could not be made. Try again later.", s.Upstream.URL)
		}
		if taken {
			return meta.PublishOptions{}, userError(http.StatusBadRequest, "name_taken_upstream",
				"A package named %s already exists on %s. This server does not accept a private package of the same name, because a client could be given the wrong one. Choose another name.",
				request.Package, s.Upstream.URL)
		}
	}

	if s.Webhook != nil {
		if err := s.Webhook.Check(ctx, *request); err != nil {
			var v *policy.Violation
			if errors.As(err, &v) {
				return meta.PublishOptions{}, refusal(err)
			}
			s.Logger.WarnContext(ctx, "validation webhook failed", "package", request.Package, "error", err)
			return meta.PublishOptions{}, userError(http.StatusBadRequest, "webhook_unavailable",
				"This server checks every publish with an external service, and that check could not be made. Try again later.")
		}
	}

	opts := meta.PublishOptions{RequireNew: request.NewPackage}
	if request.NewPackage {
		opts.OwnerUserID = p.User.ID
	}
	return opts, nil
}

// forbidden explains a refusal. If the token itself is the reason, that is
// said, because a different token would then work.
func (s *Service) forbidden(p *access.Actor, pkg, format string) *Error {
	if p.Packages != "" && !access.Match(p.Packages, pkg) {
		return userError(http.StatusForbidden, "insufficient_permissions",
			"This token is limited to packages matching %q, which %s does not. Use another token.", p.Packages, pkg)
	}
	return userError(http.StatusForbidden, "insufficient_permissions", format, pkg)
}

func refusal(err error) *Error {
	var v *policy.Violation
	if errors.As(err, &v) {
		return &Error{Status: http.StatusBadRequest, Code: v.Code, Message: v.Message}
	}
	return userError(http.StatusBadRequest, "policy_violation", "%s", err.Error())
}

// discard removes a rejected upload and its archive.
func (s *Service) discard(ctx context.Context, u meta.Upload) {
	// The request may be cancelled, but the cleanup should still happen.
	ctx = context.WithoutCancel(ctx)
	s.deleteBlob(ctx, u.ArchiveKey)
	if err := s.Meta.DeleteUpload(ctx, u.ID); err != nil {
		s.Logger.WarnContext(ctx, "could not delete upload record", "upload", u.ID, "error", err)
	}
}

func (s *Service) deleteBlob(ctx context.Context, key string) {
	if err := s.Blobs.Delete(context.WithoutCancel(ctx), key); err != nil {
		s.Logger.WarnContext(ctx, "could not delete archive", "key", key, "error", err)
	}
}

// CleanUploads removes uploads older than maxAge: abandoned ones together
// with their archives, and the records of published ones, which are only
// kept to answer repeated finalize requests. It returns how many it removed.
func (s *Service) CleanUploads(ctx context.Context, maxAge time.Duration) (int, error) {
	stale, err := s.Meta.ListUploadsBefore(ctx, s.now().Add(-maxAge))
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, u := range stale {
		if !u.Done && u.ArchiveKey != "" {
			// Not published, so no version refers to the archive.
			if err := s.Blobs.Delete(ctx, u.ArchiveKey); err != nil {
				s.Logger.WarnContext(ctx, "could not delete abandoned archive", "key", u.ArchiveKey, "error", err)
				continue
			}
		}
		if err := s.Meta.DeleteUpload(ctx, u.ID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// ErrNotFound is returned when a package or version does not exist.
var ErrNotFound = errors.New("registry: not found")

// Listing is a package with its versions, oldest first.
type Listing struct {
	Package  meta.Package
	Versions []meta.Version
	// Latest is the version clients should treat as current: the newest
	// stable release that is not retracted, falling back to pre-releases and
	// then to retracted versions when there is nothing better.
	Latest meta.Version
}

// Exists reports whether a package of this name is hosted here.
func (s *Service) Exists(ctx context.Context, name string) (bool, error) {
	_, err := s.Meta.GetPackage(ctx, name)
	if errors.Is(err, meta.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Package returns a package and all its versions, or ErrNotFound.
func (s *Service) Package(ctx context.Context, name string) (*Listing, error) {
	pkg, err := s.Meta.GetPackage(ctx, name)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	versions, err := s.Meta.ListVersions(ctx, name)
	if errors.Is(err, meta.ErrNotFound) || (err == nil && len(versions) == 0) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	parsed := make(map[string]pubsemver.Version, len(versions))
	for _, v := range versions {
		pv, err := pubsemver.Parse(v.Version)
		if err != nil {
			return nil, fmt.Errorf("stored version %s %q does not parse: %w", name, v.Version, err)
		}
		parsed[v.Canonical] = pv
	}
	sort.SliceStable(versions, func(i, j int) bool {
		return parsed[versions[i].Canonical].Compare(parsed[versions[j].Canonical]) < 0
	})

	latest := versions[0]
	better := func(a, b meta.Version) bool {
		// Not retracted beats retracted; then pub's own preference order.
		if a.Retracted != b.Retracted {
			return !a.Retracted
		}
		return pubsemver.Prioritize(parsed[a.Canonical], parsed[b.Canonical]) > 0
	}
	for _, v := range versions[1:] {
		if better(v, latest) {
			latest = v
		}
	}
	return &Listing{Package: pkg, Versions: versions, Latest: latest}, nil
}

// Version returns one version of a package, or ErrNotFound. The version may
// be written with or without leading zeros.
func (s *Service) Version(ctx context.Context, name, version string) (meta.Version, error) {
	pv, err := pubsemver.Parse(version)
	if err != nil {
		return meta.Version{}, ErrNotFound
	}
	v, err := s.Meta.GetVersion(ctx, name, pv.Canonical())
	if errors.Is(err, meta.ErrNotFound) {
		return meta.Version{}, ErrNotFound
	}
	return v, err
}

// OpenArchive returns a reader for a version's archive. The caller must
// close it.
func (s *Service) OpenArchive(ctx context.Context, name, version string) (io.ReadCloser, meta.Version, error) {
	v, err := s.Version(ctx, name, version)
	if err != nil {
		return nil, meta.Version{}, err
	}
	rc, _, err := s.Blobs.Open(ctx, v.ArchiveKey)
	if err != nil {
		return nil, meta.Version{}, fmt.Errorf("opening archive of %s %s: %w", name, version, err)
	}
	return rc, v, nil
}

// formatSize writes a number of bytes for a person, such as "100 MiB" or
// "1.5 GiB".
func formatSize(n int64) string {
	units := []struct {
		name string
		size int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}
	for _, u := range units {
		if n >= u.size {
			v := math.Round(float64(n)/float64(u.size)*10) / 10
			return strconv.FormatFloat(v, 'f', -1, 64) + " " + u.name
		}
	}
	return strconv.FormatInt(n, 10) + " bytes"
}
