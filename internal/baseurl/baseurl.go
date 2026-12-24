// Package baseurl works out the URL clients use to reach the server, which
// every generated link (archive, upload, finalize) is built on.
//
// The URL is either fixed by configuration or derived from each request.
// Forwarding headers are honoured only when the request comes from a
// configured reverse proxy, since anyone can send them.
package baseurl

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// Resolver computes the base URL for a request.
type Resolver struct {
	fixed   string // without trailing slash; "" when derived
	prefix  string // path part of fixed; "" or "/x/y"
	trusted []netip.Prefix
}

// New returns a Resolver. publicURL may be empty; when set it must be a valid
// absolute URL (config validates and normalises it). trustedProxies holds IP
// addresses and CIDR ranges.
func New(publicURL string, trustedProxies []string) (*Resolver, error) {
	r := &Resolver{}
	if publicURL != "" {
		u, err := url.Parse(publicURL)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("baseurl: invalid public URL %q", publicURL)
		}
		r.fixed = strings.TrimRight(publicURL, "/")
		r.prefix = strings.TrimRight(u.EscapedPath(), "/")
	}
	for _, p := range trustedProxies {
		if addr, err := netip.ParseAddr(p); err == nil {
			r.trusted = append(r.trusted, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
			continue
		}
		prefix, err := netip.ParsePrefix(p)
		if err != nil {
			return nil, fmt.Errorf("baseurl: invalid trusted proxy %q", p)
		}
		r.trusted = append(r.trusted, prefix.Masked())
	}
	return r, nil
}

// Base returns the base URL for req, without a trailing slash.
func (r *Resolver) Base(req *http.Request) string {
	if r.fixed != "" {
		return r.fixed
	}

	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	host := req.Host
	prefix := ""

	if r.fromTrustedProxy(req) {
		f := forwarded(req.Header)
		if f.proto == "http" || f.proto == "https" {
			scheme = f.proto
		}
		if validHost(f.host) {
			host = f.host
			if f.port != "" && !hasPort(host) && !defaultPort(scheme, f.port) && validPort(f.port) {
				host = net.JoinHostPort(strings.Trim(host, "[]"), f.port)
			}
		}
		if p, ok := cleanPrefix(f.prefix); ok {
			prefix = p
		}
	}

	if !validHost(host) {
		host = "localhost"
	}
	return scheme + "://" + host + prefix
}

// StripPrefix returns a handler that removes the public URL's path prefix
// from request paths before calling next. Requests without the prefix pass
// through unchanged, so the server works both behind a proxy that strips the
// prefix and behind one that forwards the path as it is.
func (r *Resolver) StripPrefix(next http.Handler) http.Handler {
	if r.prefix == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		path := req.URL.EscapedPath()
		if path != r.prefix && !strings.HasPrefix(path, r.prefix+"/") {
			next.ServeHTTP(w, req)
			return
		}
		rest := strings.TrimPrefix(path, r.prefix)
		if rest == "" {
			rest = "/"
		}
		unescaped, err := url.PathUnescape(rest)
		if err != nil {
			next.ServeHTTP(w, req)
			return
		}
		r2 := new(http.Request)
		*r2 = *req
		r2.URL = new(url.URL)
		*r2.URL = *req.URL
		r2.URL.Path = unescaped
		r2.URL.RawPath = rest
		next.ServeHTTP(w, r2)
	})
}

func (r *Resolver) fromTrustedProxy(req *http.Request) bool {
	if len(r.trusted) == 0 {
		return false
	}
	ap, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil {
		return false
	}
	addr := ap.Addr().Unmap()
	for _, p := range r.trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

type forwardedInfo struct {
	proto, host, port, prefix string
}

// forwarded reads what the proxy said about the original request. The
// standard Forwarded header wins over the X-Forwarded-* family. Where a
// header lists several hops, the first is the one the client talked to.
func forwarded(h http.Header) forwardedInfo {
	info := forwardedInfo{
		proto:  strings.ToLower(first(h.Get("X-Forwarded-Proto"))),
		host:   first(h.Get("X-Forwarded-Host")),
		port:   first(h.Get("X-Forwarded-Port")),
		prefix: first(h.Get("X-Forwarded-Prefix")),
	}
	if fwd := first(h.Get("Forwarded")); fwd != "" {
		for _, pair := range strings.Split(fwd, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok {
				continue
			}
			v = strings.Trim(v, `"`)
			switch strings.ToLower(k) {
			case "proto":
				info.proto = strings.ToLower(v)
			case "host":
				info.host = v
			}
		}
	}
	return info
}

func first(list string) string {
	v, _, _ := strings.Cut(list, ",")
	return strings.TrimSpace(v)
}

var (
	hostRE   = regexp.MustCompile(`^([A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?$`)
	prefixRE = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)
)

func validHost(host string) bool {
	return host != "" && len(host) <= 255 && hostRE.MatchString(host)
}

func validPort(port string) bool {
	return regexp.MustCompile(`^[0-9]{1,5}$`).MatchString(port)
}

func hasPort(host string) bool {
	if strings.HasPrefix(host, "[") {
		return strings.Contains(host, "]:")
	}
	return strings.Contains(host, ":")
}

func defaultPort(scheme, port string) bool {
	return scheme == "http" && port == "80" || scheme == "https" && port == "443"
}

// cleanPrefix validates a forwarded path prefix and removes trailing slashes.
func cleanPrefix(p string) (string, bool) {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", true
	}
	if !prefixRE.MatchString(p) || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") ||
		strings.Contains(p, "/./") || strings.HasSuffix(p, "/.") {
		return "", false
	}
	return p, true
}

// ClientIP returns the address of the client that made the request. From a
// trusted proxy it is the last address in X-Forwarded-For that is not itself
// a trusted proxy: every proxy appends the address it received the request
// from, so that entry was written by a proxy we trust, while anything before
// it may have been sent by the client. Otherwise it is the address of the
// connection.
func (r *Resolver) ClientIP(req *http.Request) string {
	remote := req.RemoteAddr
	if ap, err := netip.ParseAddrPort(req.RemoteAddr); err == nil {
		remote = ap.Addr().Unmap().String()
	} else if host, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
		remote = host
	}
	if !r.fromTrustedProxy(req) {
		return remote
	}
	hops := strings.Split(strings.Join(req.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// Not an address: what follows it cannot be relied on either.
			break
		}
		addr = addr.Unmap()
		trusted := false
		for _, p := range r.trusted {
			if p.Contains(addr) {
				trusted = true
				break
			}
		}
		if !trusted {
			return addr.String()
		}
		remote = addr.String()
	}
	return remote
}
