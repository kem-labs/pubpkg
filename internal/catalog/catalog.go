package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// DownloadWindow is the period that the download count of a package covers.
const DownloadWindow = 30 * 24 * time.Hour

// Catalog keeps the search index and answers searches.
type Catalog struct {
	Meta     meta.Store
	Blobs    blob.Store
	Registry *registry.Service
	Access   *access.Engine
	// Limits bounds the work done while reading an archive again.
	Limits archive.Limits
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (c *Catalog) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Index writes the index entry of a package from its versions.
func (c *Catalog) Index(ctx context.Context, name string) error {
	listing, err := c.Registry.Package(ctx, name)
	if err != nil {
		return fmt.Errorf("indexing %s: %w", name, err)
	}
	// The listing leaves out the long text.
	latest, err := c.Meta.GetVersion(ctx, name, listing.Latest.Canonical)
	if err != nil {
		return fmt.Errorf("indexing %s: %w", name, err)
	}
	var uploaders []string
	for _, v := range listing.Versions {
		if v.Uploader != "" && !slices.Contains(uploaders, v.Uploader) {
			uploaders = append(uploaders, v.Uploader)
		}
	}
	summary := Summarize(latest.Pubspec)
	license := LicenseName(latest.License)
	err = c.Meta.PutIndex(ctx, meta.IndexEntry{
		Package:      name,
		Latest:       latest.Version,
		Description:  summary.Description,
		License:      license,
		PublishedAt:  latest.PublishedAt,
		VersionCount: len(listing.Versions),
		Tags:         Tags(summary, PlatformsOf(summary, latest.Imports, latest.Analyzed), license, uploaders),
		Readme:       latest.Readme,
	})
	if err != nil {
		return fmt.Errorf("indexing %s: %w", name, err)
	}
	return nil
}

// Published is for registry.Service.OnPublish: it indexes the package, and
// logs a failure instead of returning it, because the publish has already
// succeeded. Rebuild repairs the index the next time the server starts.
func (c *Catalog) Published(ctx context.Context, name string) {
	// The index must be written even if the client has gone away.
	if err := c.Index(context.WithoutCancel(ctx), name); err != nil {
		c.Logger.ErrorContext(ctx, "could not index a published package", "package", name, "error", err)
	}
}

// analyze reads a version's archive again for what the pages show. An
// archive that cannot be read is recorded as having nothing to show, so
// that it is not tried again on every start.
func (c *Catalog) analyze(ctx context.Context, v meta.Version) error {
	var a meta.Analysis
	rc, _, err := c.Blobs.Open(ctx, v.ArchiveKey)
	if err == nil {
		var contents *archive.Contents
		contents, err = archive.Read(rc, c.Limits)
		rc.Close()
		if err == nil {
			a = meta.Analysis{
				Example: contents.Example, ExamplePath: contents.ExamplePath,
				License: contents.License, Imports: contents.Imports,
			}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.Logger.WarnContext(ctx, "could not read an archive again; its example and license are not shown",
			"package", v.Package, "version", v.Version, "error", err)
	}
	return c.Meta.SetAnalysis(ctx, v.Package, v.Canonical, a)
}

// Rebuild brings everything derived from packages up to date: it reads the
// archives of versions published before the server knew to, then writes the
// index entry of every package. It is safe to run at any time.
func (c *Catalog) Rebuild(ctx context.Context) error {
	analyzed := 0
	for {
		versions, err := c.Meta.ListUnanalyzed(ctx, 50)
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			break
		}
		for _, v := range versions {
			if err := c.analyze(ctx, v); err != nil {
				return err
			}
			analyzed++
		}
	}
	names, err := c.Meta.ListPackageNames(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.Index(ctx, name); err != nil {
			failed = append(failed, err)
		}
	}
	c.Logger.InfoContext(ctx, "search index rebuilt", "packages", len(names), "archives_read", analyzed, "failed", len(failed))
	return errors.Join(failed...)
}

// Query is a search as the pages ask for it.
type Query struct {
	// Q is the text of the search box, tags included.
	Q    string
	Sort string
	// Page counts from 1. PerPage of zero means 10.
	Page    int
	PerPage int
}

// Item is one package in a list.
type Item struct {
	meta.IndexEntry
	// Downloads counts the downloads within DownloadWindow.
	Downloads int64
}

// tagged returns the values of the item's tags of one kind.
func (i Item) tagged(kind string) []string {
	var out []string
	for _, t := range i.Tags {
		if v, ok := strings.CutPrefix(t, kind+":"); ok {
			out = append(out, v)
		}
	}
	return out
}

// SDKs, Platforms and Topics return the item's tags of those kinds.
func (i Item) SDKs() []string      { return i.tagged("sdk") }
func (i Item) Platforms() []string { return known(i.tagged("platform")) }
func (i Item) Topics() []string    { return i.tagged("topic") }

// Result is one page of a search.
type Result struct {
	Items []Item
	// Total is the number of packages that match and that the actor may see.
	Total int
	Page  int
	Pages int
}

// Search returns the packages that match q and that the actor may read.
func (c *Catalog) Search(ctx context.Context, a *access.Actor, q Query) (Result, error) {
	text, tags := ParseQuery(q.Q)
	// Who uploaded what is not for visitors without an account.
	if a == nil && slices.ContainsFunc(tags, func(tag string) bool { return strings.HasPrefix(tag, "uploader:") }) {
		return Result{Page: 1, Pages: 1}, nil
	}
	since := c.now().Add(-DownloadWindow)
	names, err := c.Meta.SearchIndex(ctx, meta.IndexQuery{Text: text, Tags: tags, Sort: q.Sort, DownloadsSince: since})
	if err != nil {
		return Result{}, err
	}
	readable, err := c.Access.Readable(ctx, a)
	if err != nil {
		return Result{}, err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return !readable(n) })

	per := q.PerPage
	if per <= 0 {
		per = 10
	}
	res := Result{Total: len(names), Pages: max(1, (len(names)+per-1)/per)}
	res.Page = min(max(q.Page, 1), res.Pages)
	names = names[min((res.Page-1)*per, len(names)):min(res.Page*per, len(names))]

	res.Items, err = c.Items(ctx, names)
	return res, err
}

// Items returns the list entries of the named packages, in the order given.
// A name without an index entry is left out. The caller has checked that
// the reader may see them.
func (c *Catalog) Items(ctx context.Context, names []string) ([]Item, error) {
	entries, err := c.Meta.GetIndex(ctx, names)
	if err != nil {
		return nil, err
	}
	downloads, err := c.Meta.DownloadTotals(ctx, names, c.now().Add(-DownloadWindow))
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(names))
	for _, n := range names {
		if e, ok := entries[n]; ok {
			items = append(items, Item{IndexEntry: e, Downloads: downloads[n]})
		}
	}
	return items, nil
}
