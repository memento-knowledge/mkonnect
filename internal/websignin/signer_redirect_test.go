package websignin

import (
	"net/http"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// A cookie without a Path attribute from a nested login path keeps its default path.
func TestPathlessCookieKeepsItsDefaultPath(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/auth/login": func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1"})
		},
		"/auth/account": func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie("sid"); err != nil || c.Value != "s-1" {
				w.WriteHeader(http.StatusUnauthorized)
			}
		},
	})})
	cred := cookieCred(func(r *creds.FormRecipe) {
		r.LoginPagePath, r.HiddenFields = "", nil
		r.LoginPostPath = "/auth/login"
		r.SignedInCheckPath = "/auth/account"
	})
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatalf("path-less cookie: got %v", err)
	}
	if len(sess.Cookies) != 1 || sess.Cookies[0].Path != "/auth" {
		t.Fatalf("want the cookie on its default path /auth, got %+v", sess.Cookies)
	}
}

// A 307/308 keeps the POST, so the next hop is the login's own answer.
func TestRefusalAfterA307Or308IsACredentialRejection(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
			"/login": func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/login/", code)
			},
			"/login/": func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
			"/account": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		})})
		cred := cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath, r.HiddenFields = "", nil })
		_, err := signIn(h, cred)
		if err == nil || err.Code != CodeCredentialRejected {
			t.Errorf("%d: got %v, want credential_rejected", code, err)
		}
	}
}

func TestTokenRefusalAfterA308IsACredentialRejection(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/login": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/api/v2/login", http.StatusPermanentRedirect)
		},
		"/api/v2/login": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
	})})
	_, err := signIn(h, tokenCred(nil))
	if err == nil || err.Code != CodeCredentialRejected {
		t.Errorf("got %v, want credential_rejected", err)
	}
}

// Two cookies of one name on different paths are both returned, each on its own path.
func TestSameNameCookiesOnTwoPathsAreBothReturned(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/login": func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1", Path: "/app"})
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-2", Path: "/"})
		},
		"/account": func(w http.ResponseWriter, r *http.Request) {},
	})})
	cred := cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath, r.HiddenFields = "", nil })
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatalf("got %v", err)
	}
	paths := map[string]string{}
	for _, c := range sess.Cookies {
		paths[c.Path] = c.Value
	}
	if len(paths) != 2 || paths["/app"] != "s-1" || paths["/"] != "s-2" {
		t.Fatalf("got %+v", sess.Cookies)
	}
}
