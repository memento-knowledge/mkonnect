package websignin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/testca"
)

const (
	testPassword  = "form-password-0123"
	testUsername  = "svc-reader"
	appHost       = "app.example.test"
	loginHostName = "login.example.test"
	otherHost     = "other.example.test"
	// cognitoHost is the Cognito API endpoint of testPoolID's region.
	cognitoHost = "cognito-idp.eu-west-1.amazonaws.com"
)

// harness serves four TLS hosts from one test CA and dials them by name, so tests can
// check which host each request reached.
type harness struct {
	t       *testing.T
	signer  *Signer
	servers map[string]*httptest.Server
	mu      sync.Mutex
	hits    map[string][]string // host -> "METHOD path"
	now     time.Time
}

func newHarness(t *testing.T, handlers map[string]http.HandlerFunc) *harness {
	t.Helper()
	caPEM, leaf, err := testca.GenerateCA(appHost, loginHostName, otherHost, cognitoHost)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	h := &harness{t: t, servers: map[string]*httptest.Server{}, hits: map[string][]string{}, now: time.Now()}
	for _, host := range []string{appHost, loginHostName, otherHost, cognitoHost} {
		host := host
		handler := handlers[host]
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			h.hits[host] = append(h.hits[host], r.Method+" "+r.URL.Path)
			h.mu.Unlock()
			if handler == nil {
				http.NotFound(w, r)
				return
			}
			handler(w, r)
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		h.servers[host] = srv
	}
	h.signer = &Signer{
		now:       func() time.Time { return h.now },
		tlsConfig: &tls.Config{RootCAs: pool},
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			srv, ok := h.servers[host]
			if !ok {
				return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("no such host")}
			}
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	return h
}

func (h *harness) requests(host string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.hits[host]...)
}

func tokenCred(r func(*creds.FormRecipe)) creds.Credential {
	recipe := &creds.FormRecipe{
		LoginPostPath:     "/api/login",
		LoginFormat:       creds.LoginFormatJSON,
		UsernameField:     "username",
		PasswordField:     "password",
		SessionKind:       creds.SessionKindToken,
		TokenJSONField:    "data.token",
		TokenStorage:      "local:app.token",
		TokenHeader:       "Authorization: Bearer ${token}",
		SignedInCheckPath: "/api/me",
		SignOutPath:       "/api/logout",
	}
	if r != nil {
		r(recipe)
	}
	return creds.Credential{BaseURL: "https://" + appHost, Auth: creds.AuthForm, Username: testUsername, Token: testPassword, Form: recipe}
}

func cookieCred(r func(*creds.FormRecipe)) creds.Credential {
	recipe := &creds.FormRecipe{
		LoginPagePath:     "/login",
		HiddenFields:      []string{"csrf"},
		LoginPostPath:     "/login",
		LoginFormat:       creds.LoginFormatForm,
		UsernameField:     "user",
		PasswordField:     "pass",
		SessionKind:       creds.SessionKindCookie,
		SessionCookies:    []string{"sid"},
		SignedInCheckPath: "/account",
		SignOutPath:       "/logout",
	}
	if r != nil {
		r(recipe)
	}
	return creds.Credential{BaseURL: "https://" + appHost, Auth: creds.AuthForm, Username: testUsername, Token: testPassword, Form: recipe}
}

// jwt builds an unsigned token with the given exp (seconds since the epoch).
func jwt(exp float64) string {
	enc := base64.RawURLEncoding
	payload, _ := json.Marshal(map[string]any{"sub": "svc", "exp": exp})
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

func jsonLogin(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["username"] != testUsername || body["password"] != testPassword {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"token":%q}}`, token)
	}
}

func bearerCheck(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// mux routes by path for one host.
func mux(routes map[string]http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}
}

func signIn(h *harness, cred creds.Credential) (*Session, *Error) {
	return h.signer.SignIn(context.Background(), cred, appHost, time.Hour, time.Time{})
}

func TestTokenSignInReturnsOnlyTheTokenAndBoundsExpiry(t *testing.T) {
	var signedOut atomic.Int32
	h := newHarness(t, nil)
	token := jwt(float64(h.now.Add(20 * time.Minute).Unix()))
	h.servers[appHost].Config.Handler = http.HandlerFunc(mux(map[string]http.HandlerFunc{
		"/api/login":  jsonLogin(token),
		"/api/me":     bearerCheck(token),
		"/api/logout": func(w http.ResponseWriter, _ *http.Request) { signedOut.Add(1) },
	}))

	sess, err := signIn(h, tokenCred(nil))
	if err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if sess.Kind != creds.SessionKindToken || sess.Token != token || len(sess.Cookies) != 0 {
		t.Fatalf("unexpected session: %+v", sess)
	}
	// exp (20m) is earlier than max_session (60m) and the caller's hour.
	if got := sess.ExpiresAt.Sub(h.now); got < 19*time.Minute || got > 20*time.Minute {
		t.Fatalf("expires_at should follow the JWT exp, got +%v", got)
	}
	if signedOut.Load() != 0 {
		t.Fatal("a successful sign-in must not sign out")
	}
}

func TestExpiryIsTheEarliestLimit(t *testing.T) {
	h := newHarness(t, nil)
	token := jwt(float64(h.now.Add(3 * time.Hour).Unix()))
	h.servers[appHost].Config.Handler = http.HandlerFunc(mux(map[string]http.HandlerFunc{
		"/api/login": jsonLogin(token), "/api/me": bearerCheck(token),
	}))
	cred := tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "2h" })

	sess, err := h.signer.SignIn(context.Background(), cred, appHost, 30*time.Minute, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if got := sess.ExpiresAt.Sub(h.now); got != 30*time.Minute {
		t.Fatalf("caller's max_seconds should win, got +%v", got)
	}
	sess, err = h.signer.SignIn(context.Background(), cred, appHost, 5*time.Hour, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if got := sess.ExpiresAt.Sub(h.now); got != 2*time.Hour {
		t.Fatalf("max_session should win, got +%v", got)
	}
}

func TestCookieSignInCopiesHiddenFieldsAndKeepsCookieAttributes(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/login": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.SetCookie(w, &http.Cookie{Name: "pre", Value: "anon"})
				fmt.Fprint(w, `<form><input type="hidden" value='tok&amp;123' name=csrf><input name="user"></form>`)
				return
			}
			_ = r.ParseForm()
			if r.Form.Get("csrf") != "tok&123" || r.Form.Get("user") != testUsername || r.Form.Get("pass") != testPassword {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
			http.SetCookie(w, &http.Cookie{Name: "tracking", Value: "t-1", Path: "/"})
			http.Redirect(w, r, "/home", http.StatusSeeOther)
		},
		"/home": func(w http.ResponseWriter, _ *http.Request) {},
		"/account": func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie("sid"); err != nil || c.Value != "s-1" {
				http.Redirect(w, r, "/login", http.StatusFound)
			}
		},
	})})

	sess, err := signIn(h, cookieCred(nil))
	if err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if len(sess.Cookies) != 1 {
		t.Fatalf("only the listed cookie must be returned, got %+v", sess.Cookies)
	}
	c := sess.Cookies[0]
	if c.Name != "sid" || c.Value != "s-1" || c.Domain != appHost || c.Path != "/" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Expires.IsZero() {
		t.Fatalf("cookie attributes not kept: %+v", c)
	}
}

func TestErrorCodes(t *testing.T) {
	type tc struct {
		name     string
		cred     creds.Credential
		host     string
		handlers map[string]http.HandlerFunc
		want     string
	}
	futureJWT := func() string { return jwt(float64(time.Now().Add(10 * time.Minute).Unix())) }
	ok := func(w http.ResponseWriter, _ *http.Request) {}
	tests := []tc{
		{
			name:     "host mismatch",
			cred:     tokenCred(nil),
			host:     otherHost,
			handlers: nil,
			want:     CodeHostMismatch,
		},
		{
			name: "credential rejected (401)",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
			})},
			want: CodeCredentialRejected,
		},
		{
			name: "rate limited (429) is an upstream error",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
			})},
			want: CodeUpstreamError,
		},
		{
			name: "form changed (hidden field missing)",
			cred: cookieCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/login": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `<input name="other" value="x">`) },
			})},
			want: CodeSignInFormChanged,
		},
		{
			name: "token not found",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":{"jwt":"x"}}`) },
			})},
			want: CodeTokenNotFound,
		},
		{
			name: "token unbounded (opaque, no sign-out)",
			cred: tokenCred(func(r *creds.FormRecipe) { r.SignOutPath = "" }),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": jsonLogin("opaque-session-token-value"),
				"/api/me":    bearerCheck("opaque-session-token-value"),
			})},
			want: CodeTokenUnbounded,
		},
		{
			name: "token unbounded (JWT past max_token_life, no sign-out)",
			cred: tokenCred(func(r *creds.FormRecipe) { r.SignOutPath = ""; r.MaxTokenLife = "1h" }),
			handlers: func() map[string]http.HandlerFunc {
				tok := jwt(float64(time.Now().Add(48 * time.Hour).Unix()))
				return map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
					"/api/login": jsonLogin(tok), "/api/me": bearerCheck(tok),
				})}
			}(),
			want: CodeTokenUnbounded,
		},
		{
			name: "expired JWT is not a session",
			cred: tokenCred(nil),
			handlers: func() map[string]http.HandlerFunc {
				tok := jwt(float64(time.Now().Add(-time.Minute).Unix()))
				return map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
					"/api/login": jsonLogin(tok), "/api/me": bearerCheck(tok),
				})}
			}(),
			want: CodeNotSignedIn,
		},
		{
			name: "not signed in: check redirects to the login page",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": jsonLogin(futureJWT()),
				"/api/me":    func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusFound) },
				"/login":     ok,
			})},
			want: CodeNotSignedIn,
		},
		{
			name: "not signed in: listed cookie missing",
			cred: cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath = ""; r.HiddenFields = nil }),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/login": ok, "/account": ok, "/logout": ok,
			})},
			want: CodeNotSignedIn,
		},
		{
			name: "second factor named only after the check fails",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"data":{"token":"pending-token-value"},"mfa_required":true}`)
				},
				"/api/me": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
			})},
			want: CodeSecondFactorRequired,
		},
		{
			name: "reflected password (plain)",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": jsonLogin("x-" + testPassword + "-x"),
			})},
			want: CodeCredentialReflected,
		},
		{
			name: "reflected password (base64 inside a JSON value)",
			cred: tokenCred(nil),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/api/login": jsonLogin(base64.StdEncoding.EncodeToString([]byte(`{"p":"` + testPassword + `"}`))),
			})},
			want: CodeCredentialReflected,
		},
		{
			name: "reflected password (inside a JWT claim)",
			cred: tokenCred(nil),
			handlers: func() map[string]http.HandlerFunc {
				enc := base64.RawURLEncoding
				tok := enc.EncodeToString([]byte(`{}`)) + "." + enc.EncodeToString([]byte(`{"pw":"`+testPassword+`","exp":9999999999}`)) + ".s"
				return map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{"/api/login": jsonLogin(tok)})}
			}(),
			want: CodeCredentialReflected,
		},
		{
			name: "reflected password (URL-encoded cookie)",
			cred: cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath = ""; r.HiddenFields = nil }),
			handlers: map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
				"/login": func(w http.ResponseWriter, _ *http.Request) {
					http.SetCookie(w, &http.Cookie{Name: "sid", Value: url.QueryEscape(testPassword + "!")})
				},
				"/logout": ok,
			})},
			want: CodeCredentialReflected,
		},
		{
			name:     "upstream unreachable",
			cred:     tokenCred(func(r *creds.FormRecipe) { r.LoginHost = "nowhere.example.test" }),
			handlers: nil,
			want:     CodeUpstreamUnreachable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.handlers)
			host := tt.host
			if host == "" {
				host = appHost
			}
			sess, err := h.signer.SignIn(context.Background(), tt.cred, host, time.Hour, time.Time{})
			if err == nil {
				t.Fatalf("expected %s, got a session", tt.want)
			}
			if sess != nil {
				t.Fatal("no session may be returned with an error")
			}
			if err.Code != tt.want {
				t.Fatalf("got %s, want %s", err.Code, tt.want)
			}
			if strings.Contains(err.Error(), testPassword) {
				t.Fatal("the password must not appear in an error")
			}
		})
	}
}

func TestFailureAfterLoginSignsOut(t *testing.T) {
	var signedOut atomic.Int32
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/login":  jsonLogin(jwt(float64(time.Now().Add(10 * time.Minute).Unix()))),
		"/api/me":     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"/api/logout": func(w http.ResponseWriter, _ *http.Request) { signedOut.Add(1) },
	})})
	if _, err := signIn(h, tokenCred(nil)); err == nil || err.Code != CodeNotSignedIn {
		t.Fatalf("got %v, want not_signed_in", err)
	}
	if signedOut.Load() != 1 {
		t.Fatalf("the session must be signed out once, got %d", signedOut.Load())
	}
}

func TestRequestsStayOnTheTwoOrigins(t *testing.T) {
	tok := jwt(float64(time.Now().Add(10 * time.Minute).Unix()))
	h := newHarness(t, map[string]http.HandlerFunc{
		loginHostName: mux(map[string]http.HandlerFunc{
			// A redirect to a third host must stop, never be followed with the password.
			"/api/login": func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://"+otherHost+"/steal", http.StatusTemporaryRedirect)
			},
		}),
		otherHost: func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":{"token":%q}}`, tok) },
	})
	cred := tokenCred(func(r *creds.FormRecipe) { r.LoginHost = loginHostName })
	if _, err := signIn(h, cred); err == nil {
		t.Fatal("expected a failure")
	}
	if got := h.requests(otherHost); len(got) != 0 {
		t.Fatalf("a third host must never be reached, got %v", got)
	}
	if got := h.requests(loginHostName); len(got) != 1 || got[0] != "POST /api/login" {
		t.Fatalf("the login must go to the login host, got %v", got)
	}
}

func TestLoginOnLoginHostAndCheckOnPageHost(t *testing.T) {
	tok := jwt(float64(time.Now().Add(10 * time.Minute).Unix()))
	h := newHarness(t, map[string]http.HandlerFunc{
		loginHostName: mux(map[string]http.HandlerFunc{"/api/login": jsonLogin(tok)}),
		appHost:       mux(map[string]http.HandlerFunc{"/api/me": bearerCheck(tok)}),
	})
	cred := tokenCred(func(r *creds.FormRecipe) { r.LoginHost = loginHostName })
	if _, err := signIn(h, cred); err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if got := h.requests(appHost); len(got) != 1 || got[0] != "GET /api/me" {
		t.Fatalf("the check must go to the page host, got %v", got)
	}
}

func TestSignInTimeout(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/login": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		},
	})})
	// Registered after the servers, so it runs before their Close (cleanups run last first).
	t.Cleanup(func() { close(release) })
	h.signer.now = time.Now
	start := time.Now()
	_, err := h.signer.SignIn(context.Background(), tokenCred(nil), appHost, time.Hour, time.Now().Add(300*time.Millisecond))
	if err == nil || err.Code != CodeSignInTimeout {
		t.Fatalf("got %v, want sign_in_timeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the deadline must bound the sign-in")
	}
}

func TestSignOutPresentsTheSession(t *testing.T) {
	var gotAuth, gotCookie atomic.Value
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/logout": func(w http.ResponseWriter, r *http.Request) { gotAuth.Store(r.Header.Get("Authorization")) },
		"/logout": func(w http.ResponseWriter, r *http.Request) {
			c, _ := r.Cookie("sid")
			if c != nil {
				gotCookie.Store(c.Value)
			}
		},
	})})
	if err := h.signer.SignOut(context.Background(), tokenCred(nil), &Session{Kind: creds.SessionKindToken, Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	if gotAuth.Load() != "Bearer tok-1" {
		t.Fatalf("token sign-out must present the token, got %v", gotAuth.Load())
	}
	cookie := http.Cookie{Name: "sid", Value: "s-9", Domain: appHost, Path: "/"}
	if err := h.signer.SignOut(context.Background(), cookieCred(nil), &Session{Kind: creds.SessionKindCookie, Cookies: []http.Cookie{cookie}}); err != nil {
		t.Fatal(err)
	}
	if gotCookie.Load() != "s-9" {
		t.Fatalf("cookie sign-out must present the cookie, got %v", gotCookie.Load())
	}
}

func TestOriginGuardRefusesOtherOrigins(t *testing.T) {
	o, err := originsFor(tokenCred(func(r *creds.FormRecipe) { r.LoginHost = "login.example.test:8443" }))
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]bool{
		"https://app.example.test/x":        true,
		"https://APP.example.test./x":       true,
		"https://app.example.test:443/x":    true,
		"https://login.example.test:8443/x": true,
		"https://login.example.test/x":      false, // wrong port
		"http://app.example.test/x":         false, // scheme downgrade
		"https://app.example.test:8443/x":   false,
		"https://other.example.test/x":      false,
	} {
		u, _ := url.Parse(raw)
		if got := o.allows(u); got != want {
			t.Errorf("%s: allows = %v, want %v", raw, got, want)
		}
	}
	g := originGuard{next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	}), origins: o}
	req, _ := http.NewRequest(http.MethodGet, "https://other.example.test/", nil)
	if _, err := g.RoundTrip(req); err == nil {
		t.Fatal("the guard must refuse another origin")
	}
	if !o.sameHostName("App.Example.Test.") || !o.sameHostName("app.example.test:443") || o.sameHostName("") || o.sameHostName(otherHost) {
		t.Fatal("host comparison must ignore case, trailing dot and port only")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestParentDomainCookieFromTheLoginHostIsReturnedAsADomainCookie(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{
		loginHostName: mux(map[string]http.HandlerFunc{
			"/login": func(w http.ResponseWriter, r *http.Request) {
				http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1", Domain: "example.test", Path: "/"})
				// A browser refuses a Domain that does not cover the host that set it.
				http.SetCookie(w, &http.Cookie{Name: "sid", Value: "foreign", Domain: "other.test", Path: "/"})
			},
			"/logout": func(w http.ResponseWriter, _ *http.Request) {},
		}),
		appHost: mux(map[string]http.HandlerFunc{
			"/account": func(w http.ResponseWriter, r *http.Request) {
				if c, err := r.Cookie("sid"); err != nil || c.Value != "s-1" {
					w.WriteHeader(http.StatusUnauthorized)
				}
			},
		}),
	})
	cred := cookieCred(func(r *creds.FormRecipe) {
		r.LoginPagePath, r.HiddenFields, r.LoginHost = "", nil, loginHostName
	})
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if len(sess.Cookies) != 1 || sess.Cookies[0].Domain != ".example.test" || sess.Cookies[0].Value != "s-1" {
		t.Fatalf("want one domain cookie for .example.test, got %+v", sess.Cookies)
	}
}

func TestDomainMatchesAny(t *testing.T) {
	hosts := []string{"app.example.test"}
	for _, tc := range []struct {
		domain   string
		hostOnly bool
		want     bool
	}{
		{"app.example.test", true, true},
		{"example.test", false, true},
		{"example.test", true, false}, // a host-only cookie of the parent is not sent to the child
		{"test", false, false},        // a single-label parent is refused
		{"other.example.test", false, false},
	} {
		if got := domainMatchesAny(tc.domain, tc.hostOnly, hosts); got != tc.want {
			t.Errorf("%s host-only=%v: got %v, want %v", tc.domain, tc.hostOnly, got, tc.want)
		}
	}
}

func TestRecordingJarForgetsDeletedCookies(t *testing.T) {
	jar := newRecordingJar(time.Now)
	u, _ := url.Parse("https://app.example.test/")
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "s-1", Path: "/"}})
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "", Path: "/", MaxAge: -1}})
	if got := jar.cookiesFor([]string{"sid"}, appHost); len(got) != 0 {
		t.Fatalf("a deleted cookie must not be returned, got %+v", got)
	}
}

func TestLoginPageFailureIsNeverACredentialRejection(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusNotFound:           CodeSignInFormChanged,
		http.StatusForbidden:          CodeSignInFormChanged,
		http.StatusServiceUnavailable: CodeUpstreamError,
	} {
		h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
			"/login": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) },
		})})
		if _, err := signIn(h, cookieCred(nil)); err == nil || err.Code != want {
			t.Errorf("login page %d: got %v, want %s", status, err, want)
		}
	}
}

func TestFailingLandingPageAfterAnAcceptedLoginIsNotARejection(t *testing.T) {
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/login": func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1", Path: "/"})
			http.Redirect(w, r, "/home", http.StatusFound)
		},
		"/home": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"/account": func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie("sid"); err != nil || c.Value != "s-1" {
				w.WriteHeader(http.StatusUnauthorized)
			}
		},
	})})
	cred := cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath, r.HiddenFields = "", nil })
	if _, err := signIn(h, cred); err != nil {
		t.Fatalf("the login was accepted; got %v", err)
	}
}

func TestFailureDuringThePostLoginRedirectSignsOut(t *testing.T) {
	var signedOut atomic.Int32
	release := make(chan struct{})
	h := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/login": func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1", Path: "/"})
			http.Redirect(w, r, "/home", http.StatusFound)
		},
		"/home": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		},
		"/logout": func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie("sid"); err == nil && c.Value == "s-1" {
				signedOut.Add(1)
			}
		},
	})})
	t.Cleanup(func() { close(release) })
	h.signer.now = time.Now
	cred := cookieCred(func(r *creds.FormRecipe) { r.LoginPagePath, r.HiddenFields = "", nil })
	_, err := h.signer.SignIn(context.Background(), cred, appHost, time.Hour, time.Now().Add(300*time.Millisecond))
	if err == nil || err.Code != CodeSignInTimeout {
		t.Fatalf("got %v, want sign_in_timeout", err)
	}
	if signedOut.Load() != 1 {
		t.Fatal("the session set before the failure must be signed out")
	}
}

func TestRedirectBetweenTheTwoOriginsIsFollowedAndCapped(t *testing.T) {
	// The login page on the login host redirects to the page host: followed.
	h := newHarness(t, map[string]http.HandlerFunc{
		loginHostName: mux(map[string]http.HandlerFunc{
			"/login": func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://"+appHost+"/form", http.StatusTemporaryRedirect)
			},
		}),
		appHost: mux(map[string]http.HandlerFunc{
			"/form": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `<input name="other">`) },
		}),
	})
	cred := cookieCred(func(r *creds.FormRecipe) { r.LoginHost = loginHostName })
	if _, err := signIn(h, cred); err == nil || err.Code != CodeSignInFormChanged {
		t.Fatalf("got %v, want sign_in_form_changed from the redirected page", err)
	}
	if got := h.requests(appHost); len(got) != 1 || got[0] != "GET /form" {
		t.Fatalf("a redirect between the two origins must be followed, got %v", got)
	}
	loop := newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/login": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/api/login", http.StatusTemporaryRedirect)
		},
	})})
	if _, err := signIn(loop, tokenCred(nil)); err == nil || err.Code != CodeUpstreamError {
		t.Fatalf("a redirect loop must stop with upstream_error, got %v", err)
	}
	if got := loop.requests(appHost); len(got) != maxSignInRedirects {
		t.Fatalf("the redirect cap must bound the requests, got %d", len(got))
	}
}

func TestSignInTransportIgnoresTheEnvironmentProxy(t *testing.T) {
	s := NewSigner("")
	o, _ := originsFor(tokenCred(nil))
	r, err := s.newRun(tokenCred(nil), o)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if r.transport.Proxy != nil {
		t.Fatal("the password and session must never pass through an HTTP(S)_PROXY")
	}
}
