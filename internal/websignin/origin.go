package websignin

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// errOriginRefused is returned by originGuard for a request to any origin other than the
// tool's two. It never names the refused origin.
var errOriginRefused = errors.New("web sign-in: request to an origin outside the tool refused")

// origin is a scheme, host and explicit port. Two URLs are the same origin only when all
// three are equal, so a cookie- or password-carrying request cannot move to another
// port or downgrade to http.
type origin struct {
	scheme string
	host   string // lower-case host name, no trailing dot
	port   string
}

func (o origin) String() string { return o.scheme + "://" + net.JoinHostPort(o.host, o.port) }

// originOf returns the origin of u, with the scheme's default port made explicit.
func originOf(u *url.URL) origin {
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return origin{scheme: strings.ToLower(u.Scheme), host: normalizeHost(u.Hostname()), port: port}
}

// normalizeHost lower-cases a host name and removes a trailing dot.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// toolOrigins are the only two origins a sign-in may reach: the base URL's (the page
// host) and the login host's, which is the base origin when no login host is set.
type toolOrigins struct {
	page  origin
	login origin
}

// originsFor derives the tool's origins. The login host shares the base URL's scheme.
func originsFor(cred creds.Credential) (toolOrigins, error) {
	base, err := url.Parse(cred.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return toolOrigins{}, errors.New("web sign-in: invalid base URL")
	}
	o := toolOrigins{page: originOf(base)}
	o.login = o.page
	if cred.Form != nil && cred.Form.LoginHost != "" {
		o.login = originOf(&url.URL{Scheme: base.Scheme, Host: cred.Form.LoginHost})
	}
	if cred.Form != nil && cred.Form.Cognito != nil {
		// The login origin is the user pool's regional Cognito API endpoint.
		o.login = originOf(&url.URL{Scheme: "https", Host: fmt.Sprintf(cognitoHostPattern, cred.Form.Cognito.Region())})
	}
	return o, nil
}

func (o toolOrigins) allows(u *url.URL) bool {
	got := originOf(u)
	return got == o.page || got == o.login
}

// pageURL and loginURL build a request URL from a recipe path without resolving a
// reference, so a path can never name another host.
func (o toolOrigins) pageURL(path string) *url.URL  { return buildURL(o.page, path) }
func (o toolOrigins) loginURL(path string) *url.URL { return buildURL(o.login, path) }

func buildURL(o origin, pathAndQuery string) *url.URL {
	p, q, _ := strings.Cut(pathAndQuery, "?")
	return &url.URL{Scheme: o.scheme, Host: net.JoinHostPort(o.host, o.port), Path: p, RawQuery: q}
}

// originGuard is a RoundTripper that refuses every request outside the tool's two
// origins, including each redirect hop, before anything is sent.
type originGuard struct {
	next    http.RoundTripper
	origins toolOrigins
}

func (g originGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if !g.origins.allows(req.URL) {
		return nil, errOriginRefused
	}
	return g.next.RoundTrip(req)
}

// sameHostName reports whether the platform's host names the tool's page host. The
// comparison ignores case, a trailing dot and any port.
func (o toolOrigins) sameHostName(platformHost string) bool {
	h := platformHost
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	return normalizeHost(h) == o.page.host && h != ""
}
