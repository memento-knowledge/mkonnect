package websignin

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// recordingJar is a cookie jar that also records every cookie it is given with all its
// attributes. net/http/cookiejar returns only names and values, while a browser needs
// the domain, path, expiry and flags to use a cookie as the application set it.
type recordingJar struct {
	jar *cookiejar.Jar

	mu      sync.Mutex
	records map[cookieKey]*http.Cookie
	now     func() time.Time
}

type cookieKey struct{ name, domain, path string }

func newRecordingJar(now func() time.Time) *recordingJar {
	// A nil PublicSuffixList lets the jar accept an over-broad Domain attribute; the
	// recorded cookies are filtered to the tool's own hosts in cookiesFor, so such a
	// cookie is never returned.
	jar, _ := cookiejar.New(nil)
	return &recordingJar{jar: jar, records: map[cookieKey]*http.Cookie{}, now: now}
}

func (j *recordingJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	j.jar.SetCookies(u, cookies)
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		rec := *c
		if rec.Domain == "" {
			rec.Domain = normalizeHost(u.Hostname())
		} else {
			rec.Domain = normalizeHost(strings.TrimPrefix(rec.Domain, "."))
		}
		if rec.Path == "" || !strings.HasPrefix(rec.Path, "/") {
			rec.Path = "/"
		}
		key := cookieKey{rec.Name, rec.Domain, rec.Path}
		if rec.MaxAge < 0 || (!rec.Expires.IsZero() && !rec.Expires.After(j.now())) {
			delete(j.records, key)
			continue
		}
		if rec.MaxAge > 0 {
			rec.Expires = j.now().Add(time.Duration(rec.MaxAge) * time.Second)
		}
		j.records[key] = &rec
	}
}

func (j *recordingJar) Cookies(u *url.URL) []*http.Cookie { return j.jar.Cookies(u) }

// cookiesFor returns the recorded cookies whose name is in names and whose domain is
// one of hosts or a parent domain of one of them (domain-match, RFC 6265 §5.1.3).
func (j *recordingJar) cookiesFor(names []string, hosts ...string) []http.Cookie {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []http.Cookie
	for key, c := range j.records {
		if want[key.name] && domainMatchesAny(key.domain, hosts) {
			out = append(out, *c)
		}
	}
	return out
}

// domainMatchesAny reports whether a cookie domain is one of hosts, or a parent domain of
// one of them with at least two labels. Without a public-suffix list the jar accepts a
// Domain such as a bare top-level domain; refusing single-label parents keeps such a
// cookie from being handed to a browser that would send it to unrelated hosts.
func domainMatchesAny(domain string, hosts []string) bool {
	for _, h := range hosts {
		if h == domain {
			return true
		}
		if strings.Contains(domain, ".") && strings.HasSuffix(h, "."+domain) {
			return true
		}
	}
	return false
}
