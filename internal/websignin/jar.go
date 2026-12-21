package websignin

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// recordingJar is a cookie jar that also records every cookie it accepts with all its
// attributes. net/http/cookiejar returns only names and values, while a browser needs
// the domain, path, expiry and flags to use a cookie as the application set it.
type recordingJar struct {
	jar *cookiejar.Jar

	mu      sync.Mutex
	records map[cookieKey]*recordedCookie
	now     func() time.Time
}

type cookieKey struct{ name, domain, path string }

// recordedCookie is a cookie and whether it is host-only (set without a Domain
// attribute), which decides how a browser must load it.
type recordedCookie struct {
	cookie   http.Cookie
	hostOnly bool
}

func newRecordingJar(now func() time.Time) *recordingJar {
	// A nil PublicSuffixList lets the jar accept an over-broad Domain attribute; the
	// recorded cookies are filtered to the tool's own hosts in cookiesFor, so such a
	// cookie is never returned.
	jar, _ := cookiejar.New(nil)
	return &recordingJar{jar: jar, records: map[cookieKey]*recordedCookie{}, now: now}
}

func (j *recordingJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	j.jar.SetCookies(u, cookies)
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		rec := recordedCookie{cookie: *c, hostOnly: c.Domain == ""}
		if rec.hostOnly {
			rec.cookie.Domain = normalizeHost(u.Hostname())
		} else {
			rec.cookie.Domain = normalizeHost(strings.TrimPrefix(c.Domain, "."))
		}
		if rec.cookie.Path == "" || !strings.HasPrefix(rec.cookie.Path, "/") {
			rec.cookie.Path = defaultCookiePath(u.Path)
		}
		key := cookieKey{rec.cookie.Name, rec.cookie.Domain, rec.cookie.Path}
		if rec.cookie.MaxAge < 0 || (!rec.cookie.Expires.IsZero() && !rec.cookie.Expires.After(j.now())) {
			delete(j.records, key)
			continue
		}
		if !j.accepted(u, &rec) {
			// The inner jar refused it (for example a Domain that does not cover the host
			// that set it); a browser would refuse it too.
			continue
		}
		if rec.cookie.MaxAge > 0 {
			rec.cookie.Expires = j.now().Add(time.Duration(rec.cookie.MaxAge) * time.Second)
		}
		j.records[key] = &rec
	}
}

// accepted reports whether the inner jar now sends this cookie back to the host that set
// it, on the cookie's path, with the value just set.
func (j *recordingJar) accepted(u *url.URL, rec *recordedCookie) bool {
	probe := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: rec.cookie.Path}
	for _, c := range j.jar.Cookies(probe) {
		if c.Name == rec.cookie.Name && c.Value == rec.cookie.Value {
			return true
		}
	}
	return false
}

func (j *recordingJar) Cookies(u *url.URL) []*http.Cookie { return j.jar.Cookies(u) }

// defaultCookiePath is the path of a cookie set without a Path attribute (RFC 6265
// §5.1.4): the directory of the request path. The inner jar stores the cookie on it, and
// a browser must be given the same path.
func defaultCookiePath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' {
		return "/"
	}
	i := strings.LastIndex(requestPath, "/")
	if i == 0 {
		return "/"
	}
	return requestPath[:i]
}

// cookiesFor returns the recorded cookies whose name is in names and whose domain is one
// of hosts or, for a domain cookie, a parent domain of one of them. A domain cookie
// (one set with a Domain attribute) is returned with a leading dot, which is how a
// browser's storage state marks a cookie that also applies to subdomains; a host-only
// cookie has the bare host.
func (j *recordingJar) cookiesFor(names []string, hosts ...string) []http.Cookie {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []http.Cookie
	for key, rec := range j.records {
		if !want[key.name] || !domainMatchesAny(key.domain, rec.hostOnly, hosts) {
			continue
		}
		c := rec.cookie
		if !rec.hostOnly {
			c.Domain = "." + c.Domain
		}
		out = append(out, c)
	}
	return out
}

// domainMatchesAny reports whether a cookie domain is one of hosts or, for a domain
// cookie, a parent domain of one of them with at least two labels. Without a
// public-suffix list the jar accepts a Domain such as a bare top-level domain; refusing
// single-label parents keeps such a cookie from being handed to a browser that would
// send it to unrelated hosts.
func domainMatchesAny(domain string, hostOnly bool, hosts []string) bool {
	for _, h := range hosts {
		if h == domain {
			return true
		}
		if !hostOnly && strings.Contains(domain, ".") && strings.HasSuffix(h, "."+domain) {
			return true
		}
	}
	return false
}

// replayCookie returns the URL and cookie that put a returned cookie back into a jar as
// the application set it: a leading dot marks a domain cookie, a bare host a host-only one.
func replayCookie(scheme string, c http.Cookie) (*url.URL, *http.Cookie) {
	host, isDomain := strings.CutPrefix(c.Domain, ".")
	if isDomain {
		c.Domain = host
	} else {
		c.Domain = ""
	}
	return &url.URL{Scheme: scheme, Host: host, Path: "/"}, &c
}
