package upstream

import (
	"context"
	"errors"
	"fmt"
)

// Want names what to copy from upstream for one package.
type Want struct {
	Name string
	// Versions are the versions to copy. If there are none, the latest
	// stable version is copied, or every version if All is set.
	Versions []string
	All      bool
	// SHA256 is, for a single version, the checksum the archive must have:
	// the one a pubspec.lock recorded.
	SHA256 string
}

// Copied reports one archive that Mirror dealt with.
type Copied struct {
	Name    string
	Version string
	Size    int64
	// Err is why the archive could not be copied; nil if it is cached now.
	Err error
}

// Mirror fetches a package's listing, its advisories and the archives
// wanted into the cache, so that they can be served without upstream. It
// reports each archive to the callback, and returns an error if the package
// itself could not be had; failures of single archives are in the reports.
func (p *Proxy) Mirror(ctx context.Context, want Want, report func(Copied)) error {
	listing, err := p.Refresh(ctx, want.Name)
	if err != nil {
		return err
	}
	if listing.AdvisoriesUpdated != "" {
		if _, err := p.Advisories(ctx, want.Name); err != nil {
			p.Logger.WarnContext(ctx, "could not copy advisories", "package", want.Name, "error", err)
		}
	}
	versions := want.Versions
	switch {
	case len(versions) > 0:
	case want.All:
		for _, v := range listing.Versions {
			versions = append(versions, v.Version)
		}
	default:
		versions = []string{listing.Latest.Version}
	}
	for _, version := range versions {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := Copied{Name: want.Name, Version: version}
		rc, a, err := p.OpenArchive(ctx, want.Name, version)
		switch {
		case errors.Is(err, ErrNotFound):
			c.Err = errors.New("upstream has no such version")
		case err != nil:
			c.Err = err
		default:
			rc.Close()
			c.Version, c.Size = a.Version, a.Size
			if want.SHA256 != "" && len(want.Versions) == 1 && a.SHA256 != want.SHA256 {
				c.Err = fmt.Errorf("the archive's SHA-256 is %s, and %s was expected", a.SHA256, want.SHA256)
			}
		}
		report(c)
	}
	return nil
}
