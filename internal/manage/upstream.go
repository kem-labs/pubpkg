package manage

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
)

// Upstream is the cache of the upstream repository. upstream.Proxy
// implements it.
type Upstream interface {
	List(ctx context.Context, text string, limit, offset int) ([]meta.UpstreamSummary, int, error)
	Totals(ctx context.Context) (meta.UpstreamTotals, error)
	Evict(ctx context.Context, name string) error
	Refresh(ctx context.Context, name string) (*upstream.Listing, error)
}

// UpstreamCache is a page of the packages cached from upstream.
type UpstreamCache struct {
	Packages []meta.UpstreamSummary
	// Total is how many packages match; Totals describes the whole cache.
	Total  int
	Totals meta.UpstreamTotals
}

var errNoUpstream = &Error{Status: http.StatusNotFound, Code: "not_found",
	Message: "This server does not serve packages from an upstream repository (upstream.mode is not proxy)."}

func (s *Service) upstream(by *access.Actor) (Upstream, error) {
	if !isAdmin(by) {
		return nil, ErrForbidden
	}
	if s.Upstream == nil {
		return nil, errNoUpstream
	}
	return s.Upstream, nil
}

// ListUpstream returns the packages cached from upstream whose name
// contains text. It needs an administrator.
func (s *Service) ListUpstream(ctx context.Context, by *access.Actor, text string, limit, offset int) (UpstreamCache, error) {
	up, err := s.upstream(by)
	if err != nil {
		return UpstreamCache{}, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var c UpstreamCache
	if c.Packages, c.Total, err = up.List(ctx, strings.TrimSpace(text), limit, max(offset, 0)); err != nil {
		return UpstreamCache{}, err
	}
	if c.Totals, err = up.Totals(ctx); err != nil {
		return UpstreamCache{}, err
	}
	return c, nil
}

// EvictUpstream removes a package from the upstream cache: its listing, its
// advisories and its archives. It is fetched again when next asked for,
// unless the server is offline. It needs an administrator.
func (s *Service) EvictUpstream(ctx context.Context, by *access.Actor, name string) error {
	up, err := s.upstream(by)
	if err != nil {
		return err
	}
	if !upstream.ValidName(name) {
		return notFound("%q is not cached from upstream.", name)
	}
	if list, _, err := up.List(ctx, name, 500, 0); err != nil {
		return err
	} else if !containsPackage(list, name) {
		return notFound("%q is not cached from upstream.", name)
	}
	if err := up.Evict(ctx, name); err != nil {
		return err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "upstream.evict", name, nil)
	return nil
}

func containsPackage(list []meta.UpstreamSummary, name string) bool {
	for _, u := range list {
		if u.Name == name {
			return true
		}
	}
	return false
}

// RefreshUpstream asks upstream for a package's list of versions now,
// without waiting for the cached one to age, and returns how many versions
// it has. It needs an administrator.
func (s *Service) RefreshUpstream(ctx context.Context, by *access.Actor, name string) (int, error) {
	up, err := s.upstream(by)
	if err != nil {
		return 0, err
	}
	listing, err := up.Refresh(ctx, name)
	switch {
	case errors.Is(err, upstream.ErrNotFound):
		return 0, notFound("The upstream repository has no package %q.", name)
	case errors.Is(err, upstream.ErrBlocked):
		return 0, invalid("The upstream.allow and upstream.deny settings do not let %q be fetched from upstream.", name)
	case errors.Is(err, upstream.ErrUnavailable):
		return 0, &Error{Status: http.StatusBadGateway, Code: "upstream_unavailable",
			Message: "The upstream repository could not be asked: " + strings.TrimPrefix(err.Error(), upstream.ErrUnavailable.Error()+": ")}
	case err != nil:
		return 0, err
	}
	s.Audit.Record(ctx, audit.ActorName(by), "upstream.refresh", name, map[string]any{"versions": len(listing.Versions)})
	return len(listing.Versions), nil
}
