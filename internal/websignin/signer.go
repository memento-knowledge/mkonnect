package websignin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/httpclient"
	"github.com/memento-knowledge/mkonnect/internal/plugin"
)

// Sign-in limits. They are fixed guardrails, not tuning knobs.
const (
	// signInBudget bounds one whole sign-in (page, login, redirects and the check).
	signInBudget = 15 * time.Second
	// signOutBudget bounds one sign-out request.
	signOutBudget = 10 * time.Second
	// maxSignInBodyBytes caps every response body read during a sign-in.
	maxSignInBodyBytes = 1 << 20
	// maxSignInRedirects caps the redirects the login request follows.
	maxSignInRedirects = 5
	// tokenLifeClockSkew is how far a token's exp may exceed max_token_life, for a connector
	// clock slightly behind the issuer's.
	tokenLifeClockSkew = 2 * time.Minute
)

const userAgent = "mkonnect-web-sign-in"

// Session is the result of a sign-in: the named cookies, or one token, and when the
// session ends. It holds credential-equivalent values: never log or persist it.
type Session struct {
	Kind      string // creds.SessionKindCookie or creds.SessionKindToken
	Cookies   []http.Cookie
	Token     string
	ExpiresAt time.Time
	// TokenLifetime is how long the token itself stays valid when it is a JWT with exp
	// (zero otherwise). test_connection logs it so an operator sees how long a copied
	// token would remain usable.
	TokenLifetime time.Duration
	// SignedInAt is when the sign-in started, and TokenExpiry a JWT token's exp (zero
	// otherwise). Extra stored values are rendered from them.
	SignedInAt  time.Time
	TokenExpiry time.Time
	// refreshToken is a Cognito refresh token, kept only to sign out. It never leaves this
	// package.
	refreshToken string
}

// TokenExpiresIn is how long the token stays valid after the sign-in (zero when unknown).
func (s *Session) TokenExpiresIn() time.Duration {
	if s.TokenExpiry.IsZero() {
		return 0
	}
	return s.TokenExpiry.Sub(s.SignedInAt)
}

// Signer signs in and out with a sign-in-only tool's recipe.
type Signer struct {
	// DefaultCABundle is the global CA_BUNDLE, used when the tool has no ca_bundle.
	DefaultCABundle string

	now func() time.Time
	// dial and tlsConfig replace the transport's dialer and TLS settings in tests, so
	// several test servers can stand in for distinct host names.
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfig *tls.Config
}

// NewSigner returns a Signer that uses defaultCABundle for tools without their own.
func NewSigner(defaultCABundle string) *Signer {
	return &Signer{DefaultCABundle: defaultCABundle, now: time.Now}
}

// SignIn signs in as the tool's account. host is the page host the caller expects (it
// must be the base URL's host), maxSession bounds the session from the caller's side,
// and deadline is when the caller stops waiting. On any failure after the login
// succeeded, the new session is signed out before the error is returned.
func (s *Signer) SignIn(ctx context.Context, cred creds.Credential, host string, maxSession time.Duration, deadline time.Time) (*Session, *Error) {
	if cred.Form == nil || !cred.IsSignInOnly() {
		return nil, codeErr(CodeToolNotConfigured)
	}
	origins, err := originsFor(cred)
	if err != nil {
		return nil, codeErr(CodeToolNotConfigured)
	}
	if !origins.sameHostName(host) {
		return nil, codeErr(CodeHostMismatch)
	}
	if maxSession <= 0 {
		return nil, codeErr(CodeExpired)
	}
	ctx, cancel := s.boundedContext(ctx, deadline)
	defer cancel()

	run, cerr := s.newRun(cred, origins)
	if cerr != nil {
		return nil, cerr
	}
	defer run.close()

	sess, serr := run.signIn(ctx, maxSession)
	if serr != nil {
		return nil, s.timeoutAware(ctx, serr)
	}
	return sess, nil
}

// SignOut ends a session. Without a sign-out path or Cognito there is nothing to call.
func (s *Signer) SignOut(ctx context.Context, cred creds.Credential, sess *Session) *Error {
	if cred.Form == nil || !cred.Form.CanSignOut() || sess == nil {
		return nil
	}
	origins, err := originsFor(cred)
	if err != nil {
		return codeErr(CodeToolNotConfigured)
	}
	ctx, cancel := context.WithTimeout(ctx, signOutBudget)
	defer cancel()
	run, cerr := s.newRun(cred, origins)
	if cerr != nil {
		return cerr
	}
	defer run.close()
	return run.signOut(ctx, sess)
}

func (s *Signer) boundedContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	end := s.now().Add(signInBudget)
	if !deadline.IsZero() && deadline.Before(end) {
		end = deadline
	}
	return context.WithDeadline(ctx, end)
}

// timeoutAware reports a sign-in that ran out of time as sign_in_timeout, whatever error
// the cancelled request produced.
func (s *Signer) timeoutAware(ctx context.Context, e *Error) *Error {
	if ctx.Err() != nil && e.Code != CodeCredentialReflected {
		return codeErr(CodeSignInTimeout)
	}
	return e
}

// run is one sign-in or sign-out: a fresh cookie jar and a transport confined to the
// tool's two origins.
type run struct {
	cred      creds.Credential
	recipe    creds.FormRecipe
	origins   toolOrigins
	jar       *recordingJar
	transport *http.Transport
	follow    *http.Client // follows redirects within the two origins (the login)
	noFollow  *http.Client // never follows a redirect (the check, the sign-out)
	now       func() time.Time
	// loginStatus is the status of the login POST's own answer when it redirected (the
	// first hop), so a failing landing page is not read as a refused password.
	loginStatus int
}

func (s *Signer) newRun(cred creds.Credential, origins toolOrigins) (*run, *Error) {
	caBundle := s.DefaultCABundle
	if cred.CABundle != "" {
		caBundle = cred.CABundle
	}
	// Direct transport: the password and the session must never pass through an ambient
	// HTTP(S)_PROXY.
	transport, err := httpclient.NewTransport(true, caBundle)
	if err != nil {
		return nil, codeErr(CodeUpstreamError)
	}
	if s.dial != nil {
		transport.DialContext = s.dial
	}
	if s.tlsConfig != nil {
		transport.TLSClientConfig = s.tlsConfig.Clone()
	}
	guard := originGuard{next: transport, origins: origins}
	jar := newRecordingJar(s.now)
	r := &run{cred: cred, recipe: *cred.Form, origins: origins, jar: jar, transport: transport, now: s.now}
	r.follow = &http.Client{Transport: guard, Jar: jar, CheckRedirect: r.checkRedirect}
	r.noFollow = &http.Client{Transport: guard, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return r, nil
}

func (r *run) close() { r.transport.CloseIdleConnections() }

// checkRedirect follows a redirect only within the tool's two origins and only a few
// times. A redirect elsewhere (for example to a single-sign-on page) stops the chain and
// its 3xx answer is returned as is.
func (r *run) checkRedirect(req *http.Request, via []*http.Request) error {
	if !r.origins.allows(req.URL) {
		return http.ErrUseLastResponse
	}
	// While a 307 or 308 keeps the POST (with its body), the next answer is still the
	// login's own. The first hop that turns it into a GET marks the login's answer.
	if r.loginStatus == 0 && req.Response != nil && via[len(via)-1].Method == http.MethodPost && req.Method != http.MethodPost {
		r.loginStatus = req.Response.StatusCode
	}
	if len(via) >= maxSignInRedirects {
		return errors.New("web sign-in: too many redirects")
	}
	return nil
}

// signIn performs the recipe and returns the session.
func (r *run) signIn(ctx context.Context, maxSession time.Duration) (*Session, *Error) {
	if r.recipe.Cognito != nil {
		return r.cognitoSignIn(ctx, maxSession)
	}
	signedInAt := r.now()
	hidden, err := r.hiddenFields(ctx)
	if err != nil {
		return nil, err
	}
	login, err := r.postLogin(ctx, hidden)
	if err != nil {
		if err.Code != CodeCredentialRejected {
			// The application may have accepted the login before the failure (a stalled or
			// failing landing page, a timeout): end any session it set.
			r.signOutPartialCookieSession()
		}
		return nil, err
	}
	sess, err := r.extractSession(login)
	if err != nil {
		return nil, err
	}
	sess.SignedInAt = signedInAt
	// From here on the application holds a session: every failure signs it out.
	if err := r.validateSession(ctx, sess, login, maxSession); err != nil {
		r.signOutAfterFailure(sess)
		return nil, err
	}
	return sess, nil
}

// response is what is kept of an HTTP answer during a sign-in: the status, the final
// URL and the (capped) body. It never leaves this package.
type response struct {
	status   int
	finalURL *url.URL
	header   http.Header
	body     []byte
}

func (r *run) do(ctx context.Context, client *http.Client, req *http.Request) (*response, *Error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, classifyTransport(ctx, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSignInBodyBytes+1))
	if err != nil {
		return nil, classifyTransport(ctx, err)
	}
	if len(body) > maxSignInBodyBytes {
		return nil, codeErr(CodeUpstreamError)
	}
	return &response{status: resp.StatusCode, finalURL: resp.Request.URL, header: resp.Header, body: body}, nil
}

func classifyTransport(ctx context.Context, err error) *Error {
	if ctx.Err() != nil {
		return codeErr(CodeSignInTimeout)
	}
	switch plugin.TransportErrorCode(err) {
	case plugin.ErrCodeUpstreamUnreachable:
		return codeErr(CodeUpstreamUnreachable)
	case plugin.ErrCodeUpstreamTimeout:
		return codeErr(CodeSignInTimeout)
	default:
		return codeErr(CodeUpstreamError)
	}
}

// hiddenFields fetches the login page and copies the named hidden fields.
func (r *run) hiddenFields(ctx context.Context) (map[string]string, *Error) {
	if r.recipe.LoginPagePath == "" {
		return nil, nil
	}
	req, _ := http.NewRequest(http.MethodGet, r.origins.loginURL(r.recipe.LoginPagePath).String(), nil)
	resp, err := r.do(ctx, r.follow, req)
	if err != nil {
		return nil, err
	}
	if resp.status < 200 || resp.status > 299 {
		// No password was sent yet: a missing or blocked login page is a changed form or an
		// upstream failure, never a refused password.
		if isRetryableStatus(resp.status) {
			return nil, codeErr(CodeUpstreamError)
		}
		return nil, codeErr(CodeSignInFormChanged)
	}
	if len(r.recipe.HiddenFields) == 0 {
		return nil, nil
	}
	fields, ok := extractHiddenFields(string(resp.body), r.recipe.HiddenFields)
	if !ok {
		return nil, codeErr(CodeSignInFormChanged)
	}
	return fields, nil
}

// postLogin sends the login and maps a refusal to a code.
func (r *run) postLogin(ctx context.Context, hidden map[string]string) (*response, *Error) {
	body, contentType, err := r.loginBody(hidden)
	if err != nil {
		return nil, codeErr(CodeUpstreamError)
	}
	req, _ := http.NewRequest(http.MethodPost, r.origins.loginURL(r.recipe.LoginPostPath).String(), bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if r.recipe.LoginFormat == creds.LoginFormatJSON {
		req.Header.Set("Accept", "application/json")
	}
	r.loginStatus = 0
	resp, cerr := r.do(ctx, r.follow, req)
	if cerr != nil {
		return nil, cerr
	}
	// Judge the password by the login's own answer. When it redirected, a failing landing
	// page says nothing about the password; the signed-in check decides.
	status := resp.status
	if r.loginStatus != 0 {
		status = r.loginStatus
	}
	if status >= 400 {
		return nil, statusError(status)
	}
	return resp, nil
}

func (r *run) loginBody(hidden map[string]string) ([]byte, string, error) {
	if r.recipe.LoginFormat == creds.LoginFormatJSON {
		fields := map[string]string{}
		for k, v := range hidden {
			fields[k] = v
		}
		fields[r.recipe.UsernameField] = r.cred.Username
		fields[r.recipe.PasswordField] = r.cred.Token
		b, err := json.Marshal(fields)
		return b, "application/json", err
	}
	form := url.Values{}
	for k, v := range hidden {
		form.Set(k, v)
	}
	form.Set(r.recipe.UsernameField, r.cred.Username)
	form.Set(r.recipe.PasswordField, r.cred.Token)
	return []byte(form.Encode()), "application/x-www-form-urlencoded", nil
}

// statusError maps the status of the login POST's own answer to a code.
func statusError(status int) *Error {
	switch {
	case isRetryableStatus(status):
		return codeErr(CodeUpstreamError)
	case status >= 400:
		return codeErr(CodeCredentialRejected)
	default:
		return codeErr(CodeUpstreamError)
	}
}

// isRetryableStatus reports a status that says the application is unavailable, not that
// the request was wrong.
func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// extractSession keeps only what the recipe names from the login.
func (r *run) extractSession(login *response) (*Session, *Error) {
	if r.recipe.SessionKind == creds.SessionKindToken {
		token, ok := tokenFromJSON(login.body, r.recipe.TokenJSONField)
		if !ok {
			return nil, codeErr(CodeTokenNotFound)
		}
		return &Session{Kind: creds.SessionKindToken, Token: token}, nil
	}
	cookies := r.jar.cookiesFor(r.recipe.SessionCookies, r.origins.page.host, r.origins.login.host)
	present := map[string]bool{}
	for _, c := range cookies {
		present[c.Name] = true
	}
	sess := &Session{Kind: creds.SessionKindCookie, Cookies: cookies}
	for _, name := range r.recipe.SessionCookies {
		if !present[name] {
			// Whatever session the application did set is ended before answering.
			r.signOutAfterFailure(sess)
			return nil, codeErr(CodeNotSignedIn)
		}
	}
	return sess, nil
}

// validateSession applies the reflection, lifetime and signed-in rules, and sets the
// session's expiry.
func (r *run) validateSession(ctx context.Context, sess *Session, login *response, maxSession time.Duration) *Error {
	if r.reflectsPassword(sess) {
		return codeErr(CodeCredentialReflected)
	}
	if err := r.setExpiry(sess, maxSession); err != nil {
		return err
	}
	return r.checkSignedIn(ctx, sess, login)
}

func (r *run) reflectsPassword(sess *Session) bool {
	if containsSecret(sess.Token, r.cred.Token) {
		return true
	}
	for _, c := range sess.Cookies {
		if containsSecret(c.Value, r.cred.Token) {
			return true
		}
	}
	return false
}

// setExpiry sets ExpiresAt to the earliest of the caller's bound, the recipe's
// max_session and a JWT's exp. It refuses a token that could outlive max_token_life when
// the recipe bounds the token's life (no sign-out, or Cognito), and a token without exp
// when an extra stored value needs its lifetime.
func (r *run) setExpiry(sess *Session, maxSession time.Duration) *Error {
	now := r.now()
	limit := r.recipe.MaxSessionDuration()
	if maxSession < limit {
		limit = maxSession
	}
	sess.ExpiresAt = now.Add(limit)
	if sess.Kind != creds.SessionKindToken {
		return nil
	}
	exp, isJWT := jwtExpiry(sess.Token)
	if isJWT {
		if !exp.After(now) {
			return codeErr(CodeNotSignedIn)
		}
		sess.TokenLifetime = exp.Sub(now)
		sess.TokenExpiry = exp
		if exp.Before(sess.ExpiresAt) {
			sess.ExpiresAt = exp
		}
	}
	if !isJWT && r.recipe.UsesExpiresIn() {
		return codeErr(CodeTokenUnbounded)
	}
	if r.recipe.BoundsTokenLife() {
		if !isJWT || exp.Sub(now) > r.recipe.MaxTokenLifeDuration()+tokenLifeClockSkew {
			return codeErr(CodeTokenUnbounded)
		}
	}
	return nil
}

// checkSignedIn fetches the check path with the session, following no redirect: only a
// 2xx answer there means signed in. A redirect to the login page is the usual answer to
// an anonymous request and must not pass.
func (r *run) checkSignedIn(ctx context.Context, sess *Session, login *response) *Error {
	req, _ := http.NewRequest(http.MethodGet, r.origins.pageURL(r.recipe.SignedInCheckPath).String(), nil)
	r.presentToken(req, sess)
	resp, err := r.do(ctx, r.noFollow, req)
	if err != nil {
		return err
	}
	if resp.status >= 200 && resp.status <= 299 {
		return nil
	}
	if asksSecondFactor(login) {
		return codeErr(CodeSecondFactorRequired)
	}
	return codeErr(CodeNotSignedIn)
}

// presentToken adds the token header of a token session (the cookie jar carries a
// cookie session by itself).
func (r *run) presentToken(req *http.Request, sess *Session) {
	if sess.Kind != creds.SessionKindToken {
		return
	}
	name, template := r.recipe.TokenHeaderParts()
	req.Header.Set(name, strings.Replace(template, creds.TokenPlaceholder, sess.Token, 1))
}

// signOut ends sess. A cookie session is replayed into this run's jar first.
func (r *run) signOut(ctx context.Context, sess *Session) *Error {
	if r.recipe.Cognito != nil {
		return r.cognitoSignOut(ctx, sess)
	}
	if r.recipe.SignOutPath == "" {
		return nil
	}
	target := r.origins.loginURL(r.recipe.SignOutPath)
	for _, c := range sess.Cookies {
		u, ck := replayCookie(target.Scheme, c)
		r.jar.SetCookies(u, []*http.Cookie{ck})
	}
	req, _ := http.NewRequest(http.MethodPost, target.String(), nil)
	r.presentToken(req, sess)
	resp, err := r.do(ctx, r.noFollow, req)
	if err != nil {
		return err
	}
	if resp.status >= 400 {
		return codeErr(CodeUpstreamError)
	}
	return nil
}

// signOutPartialCookieSession ends a cookie session the application may have set before
// a failure, when the jar holds any of the named cookies. A token cannot be signed out
// without the token, which a failed login answer did not yield.
func (r *run) signOutPartialCookieSession() {
	if r.recipe.SessionKind != creds.SessionKindCookie || r.recipe.SignOutPath == "" {
		return
	}
	cookies := r.jar.cookiesFor(r.recipe.SessionCookies, r.origins.page.host, r.origins.login.host)
	if len(cookies) == 0 {
		return
	}
	r.signOutAfterFailure(&Session{Kind: creds.SessionKindCookie, Cookies: cookies})
}

// signOutAfterFailure ends a session a failed sign-in created, under a fresh bounded
// context: the sign-in's own context may already be done.
func (r *run) signOutAfterFailure(sess *Session) {
	ctx, cancel := context.WithTimeout(context.Background(), signOutBudget)
	defer cancel()
	_ = r.signOut(ctx, sess)
}

// secondFactorSegments are whole path segments that mark a second-factor page.
var secondFactorSegments = map[string]bool{"mfa": true, "2fa": true, "otp": true, "two-factor": true}

// secondFactorFields are JSON fields that, when true, mark a second-factor answer.
var secondFactorFields = []string{"mfa_required", "two_factor_required", "otp_required"}

// asksSecondFactor is a best-effort label for a failed sign-in: it is consulted only after
// the signed-in check failed, so it can never turn a working login into a failure.
func asksSecondFactor(login *response) bool {
	if login == nil {
		return false
	}
	if login.finalURL != nil {
		for _, seg := range strings.Split(strings.ToLower(login.finalURL.Path), "/") {
			if secondFactorSegments[seg] {
				return true
			}
		}
	}
	var fields map[string]any
	if json.Unmarshal(login.body, &fields) == nil {
		for _, f := range secondFactorFields {
			if v, ok := fields[f].(bool); ok && v {
				return true
			}
		}
	}
	return false
}
