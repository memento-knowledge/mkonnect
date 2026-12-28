// internal/creds/form.go
package creds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AuthForm is the authentication mode of a sign-in-only tool. Such a tool holds the
// password of a web application's service account and a recipe for signing in with it.
// It never forwards http_request traffic and its password is never injected into any
// request header: it only answers web_sign_in and web_sign_out, which sign in with the
// recipe and return the resulting session (a few named cookies, or one token).
const AuthForm = "form"

// Session kinds of a sign-in recipe.
const (
	SessionKindCookie = "cookie"
	SessionKindToken  = "token"
)

// Login body formats of a sign-in recipe.
const (
	LoginFormatForm = "form"
	LoginFormatJSON = "json"
)

// Token storage areas a recipe may name. The value after the prefix is the storage key
// (local and session storage) or the cookie name the page reads the token from.
const (
	TokenStorageLocal   = "local"
	TokenStorageSession = "session"
	TokenStorageCookie  = "cookie"
)

// TokenPlaceholder is the only template variable of TokenStorageValue and TokenHeader.
const TokenPlaceholder = "${token}"

// Template variables of an extra stored value (StoredValue.Value), besides TokenPlaceholder:
// the sign-in time in Unix milliseconds, and how many whole seconds the token itself stays
// valid after the sign-in (from a JWT's exp).
const (
	SignedInAtMsPlaceholder = "${signed_in_at_ms}"
	ExpiresInPlaceholder    = "${expires_in}"
)

// Bounds of the extra stored values of a token session.
const (
	MaxStoredValues       = 8
	MaxStoredValueKey     = 128
	MaxStoredValueLength  = 1024
	maxCognitoPoolIDLen   = 55
	maxCognitoClientIDLen = 128
)

// Session lifetime bounds. The maxima are guardrails, not tuning knobs: a session held by
// a browser outside this connector must end soon, and a token the connector cannot revoke
// must not outlive a day (plus two minutes of clock skew, websignin.tokenLifeClockSkew).
// They are deliberately not configurable.
const (
	DefaultMaxSession = 60 * time.Minute
	MaxMaxSession     = 4 * time.Hour
	MaxMaxTokenLife   = 24 * time.Hour
)

// FormRecipe describes how to sign in to a web application with a username and password,
// and what to keep from the answer. Every field is operator configuration set with the
// CLI; none is ever taken from a gateway message. Paths are absolute from the origin root
// of the tool's base URL (or of LoginHost for the login and sign-out requests); the base
// URL's own path does not prefix them.
type FormRecipe struct {
	// LoginPagePath, when set, is fetched first so the hidden form fields named in
	// HiddenFields (for example an anti-forgery token) can be copied into the login.
	LoginPagePath string   `json:"login_page_path,omitempty"`
	HiddenFields  []string `json:"hidden_fields,omitempty"`
	// LoginPostPath receives the login as a POST in LoginFormat, with the username and
	// password under UsernameField and PasswordField.
	LoginPostPath string `json:"login_post_path,omitempty"`
	LoginFormat   string `json:"login_format,omitempty"`
	UsernameField string `json:"username_field,omitempty"`
	PasswordField string `json:"password_field,omitempty"`
	// Cognito, when set, replaces the login above: the connector signs in through Amazon
	// Cognito's API with SRP (the password is never sent) and keeps the access token. The
	// login fields, the token JSON field, the login host and the sign-out path must then be
	// empty, and the session kind must be token.
	Cognito *CognitoLogin `json:"cognito,omitempty"`
	// SessionKind selects what a sign-in returns: the cookies named in SessionCookies, or
	// the one JSON field TokenJSONField of the login answer.
	SessionKind    string   `json:"session_kind"`
	SessionCookies []string `json:"session_cookies,omitempty"`
	// TokenJSONField is a dotted path into the login answer's JSON body (e.g. data.token).
	TokenJSONField string `json:"token_json_field,omitempty"`
	// TokenStorage says where the application's pages keep the token: "local:<key>",
	// "session:<key>" or "cookie:<name>". TokenStorageValue is the stored value with
	// ${token} replaced (default: the bare token). TokenHeader ("Name: template") is how
	// the connector presents the token on SignedInCheckPath and SignOutPath.
	TokenStorage      string `json:"token_storage,omitempty"`
	TokenStorageValue string `json:"token_storage_value,omitempty"`
	TokenHeader       string `json:"token_header,omitempty"`
	// TokenStorageExtra are more values the application's pages keep next to the token (for
	// example a client id or the sign-in time), handed back with it. Token kind only.
	TokenStorageExtra []StoredValue `json:"token_storage_extra,omitempty"`
	// LoginHost is the host (optionally host:port) of the login and sign-out requests when
	// it is not the base URL's host. Requests go only to the base origin and this origin.
	LoginHost string `json:"login_host,omitempty"`
	// SignedInCheckPath is fetched with the new session; only a 2xx answer there, with no
	// redirect followed, means the sign-in worked. It may carry a query string.
	SignedInCheckPath string `json:"signed_in_check_path"`
	// SignOutPath ends a session (POST). Required for the cookie kind.
	SignOutPath string `json:"sign_out_path,omitempty"`
	// MaxSession bounds every session (default 60m, at most 4h). MaxTokenLife bounds how
	// long a token that cannot be signed out may stay valid (default MaxSession, at most
	// 24h). Both are Go duration strings, stored verbatim.
	MaxSession   string `json:"max_session,omitempty"`
	MaxTokenLife string `json:"max_token_life,omitempty"`
	// SingleSession, on by default, allows one live session per tool, for applications
	// that allow one session per user.
	SingleSession *bool `json:"single_session,omitempty"`
	// BrowserHosts opts the tool in to browser reach: the hosts (lower-case DNS names, no
	// port) that the platform's browser may open a stream to, on port 443, while the tool
	// has a live session. A tool without it is not stream-reachable at all, its base host
	// and login host included.
	BrowserHosts []string `json:"browser_hosts,omitempty"`
}

// MaxBrowserHosts bounds the browser hosts of one tool.
const MaxBrowserHosts = 32

// HasBrowserHost reports whether host is one of the tool's browser hosts. host must
// already be lower case, as a TLS server name is.
func (r FormRecipe) HasBrowserHost(host string) bool {
	for _, h := range r.BrowserHosts {
		if h == host {
			return true
		}
	}
	return false
}

// CognitoLogin names the Amazon Cognito user pool and public app client of an application
// whose login is Cognito. The client must allow USER_SRP_AUTH and have no client secret.
type CognitoLogin struct {
	UserPoolID string `json:"user_pool_id"`
	ClientID   string `json:"client_id"`
}

// Region returns the AWS region of the user pool (the part of its id before "_").
func (c CognitoLogin) Region() string {
	region, _, _ := strings.Cut(c.UserPoolID, "_")
	return region
}

// PoolName returns the part of the user pool id after "_", which SRP signs.
func (c CognitoLogin) PoolName() string {
	_, name, _ := strings.Cut(c.UserPoolID, "_")
	return name
}

// StoredValue is one more value the application's pages keep in local or session storage.
// Value is a template: TokenPlaceholder, SignedInAtMsPlaceholder and ExpiresInPlaceholder
// are replaced, everything else is literal.
type StoredValue struct {
	Storage string `json:"storage"`
	Key     string `json:"key"`
	Value   string `json:"value"`
}

// StoredValueVars are the values a StoredValue template is rendered with.
type StoredValueVars struct {
	Token      string
	SignedInAt time.Time
	ExpiresIn  time.Duration
}

// Render replaces the template variables in one pass, so text inside the token is never
// expanded again.
func (v StoredValue) Render(vars StoredValueVars) string {
	return strings.NewReplacer(
		TokenPlaceholder, vars.Token,
		SignedInAtMsPlaceholder, strconv.FormatInt(vars.SignedInAt.UnixMilli(), 10),
		ExpiresInPlaceholder, strconv.FormatInt(int64(vars.ExpiresIn/time.Second), 10),
	).Replace(v.Value)
}

// templateVariable matches a ${...} reference in a stored value template.
var templateVariable = regexp.MustCompile(`\$\{[^}]*\}`)

// cognitoPoolID is <region>_<id>. China regions use another endpoint suffix and are refused.
var cognitoPoolID = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+_[A-Za-z0-9]+$`)

// cognitoClientID is a Cognito app client id.
var cognitoClientID = regexp.MustCompile(`^[a-z0-9]+$`)

// CanSignOut reports whether a session can be ended by a call: the sign-out path, or
// Cognito's RevokeToken.
func (r FormRecipe) CanSignOut() bool {
	return r.SignOutPath != "" || r.Cognito != nil
}

// BoundsTokenLife reports whether the token itself must expire within max_token_life. It is
// so when nothing signs it out, and always for Cognito: revoking a Cognito token does not stop
// an application that checks the token's signature and expiry by itself.
func (r FormRecipe) BoundsTokenLife() bool {
	return r.SignOutPath == "" || r.Cognito != nil
}

// UsesExpiresIn reports whether an extra stored value needs the token's lifetime.
func (r FormRecipe) UsesExpiresIn() bool {
	for _, v := range r.TokenStorageExtra {
		if strings.Contains(v.Value, ExpiresInPlaceholder) {
			return true
		}
	}
	return false
}

// MaxSessionDuration returns the effective session bound.
func (r FormRecipe) MaxSessionDuration() time.Duration {
	if d, err := time.ParseDuration(r.MaxSession); err == nil && r.MaxSession != "" {
		return d
	}
	return DefaultMaxSession
}

// MaxTokenLifeDuration returns the effective token-life bound.
func (r FormRecipe) MaxTokenLifeDuration() time.Duration {
	if d, err := time.ParseDuration(r.MaxTokenLife); err == nil && r.MaxTokenLife != "" {
		return d
	}
	return r.MaxSessionDuration()
}

// IsSingleSession reports whether one live session per tool is enforced (the default).
func (r FormRecipe) IsSingleSession() bool {
	return r.SingleSession == nil || *r.SingleSession
}

// TokenStorageParts splits TokenStorage into its area and key.
func (r FormRecipe) TokenStorageParts() (area, key string) {
	area, key, _ = strings.Cut(r.TokenStorage, ":")
	return area, key
}

// TokenHeaderParts splits TokenHeader into its header name and value template.
func (r FormRecipe) TokenHeaderParts() (name, template string) {
	name, template, _ = strings.Cut(r.TokenHeader, ":")
	return strings.TrimSpace(name), strings.TrimSpace(template)
}

// Validate checks the recipe. Errors name the field and the rule, never a value.
// UnmarshalJSON decodes a recipe and refuses an unknown key. Recipes are often written by
// hand into a mounted file, and a misspelt optional key (a sign-out path, a lifetime)
// would otherwise be dropped silently and change how long sessions live.
func (r *FormRecipe) UnmarshalJSON(data []byte) error {
	type plain FormRecipe
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var out plain
	if err := dec.Decode(&out); err != nil {
		return errors.New("form recipe: " + strings.TrimPrefix(err.Error(), "json: "))
	}
	*r = FormRecipe(out)
	return nil
}

func (r FormRecipe) Validate() error {
	if r.Cognito != nil {
		if err := r.validateCognito(); err != nil {
			return err
		}
	} else if err := r.validateLogin(); err != nil {
		return err
	}
	if err := r.validateSession(); err != nil {
		return err
	}
	if err := validateRecipePath("signed_in_check_path", r.SignedInCheckPath, true, true); err != nil {
		return err
	}
	if err := validateRecipePath("sign_out_path", r.SignOutPath, false, false); err != nil {
		return err
	}
	if r.LoginHost != "" && !validLoginHost(r.LoginHost) {
		return errors.New("login_host must be a host name, optionally with :port, and no scheme, path or userinfo")
	}
	if err := validateBrowserHosts(r.BrowserHosts); err != nil {
		return err
	}
	return r.validateLifetimes()
}

func (r FormRecipe) validateLogin() error {
	if err := validateRecipePath("login_page_path", r.LoginPagePath, false, false); err != nil {
		return err
	}
	if len(r.HiddenFields) > 0 && r.LoginPagePath == "" {
		return errors.New("hidden_fields requires login_page_path")
	}
	seen := map[string]bool{}
	for _, f := range r.HiddenFields {
		if !validFieldName(f) {
			return errors.New("hidden_fields entries must be non-empty field names without spaces or control characters")
		}
		if seen[f] {
			return errors.New("hidden_fields must not list a field twice")
		}
		seen[f] = true
	}
	if err := validateRecipePath("login_post_path", r.LoginPostPath, true, false); err != nil {
		return err
	}
	switch r.LoginFormat {
	case LoginFormatForm, LoginFormatJSON:
	default:
		return errors.New("login_format must be form or json")
	}
	if !validFieldName(r.UsernameField) || !validFieldName(r.PasswordField) {
		return errors.New("username_field and password_field are required field names without spaces or control characters")
	}
	if r.UsernameField == r.PasswordField {
		return errors.New("username_field and password_field must differ")
	}
	if seen[r.UsernameField] || seen[r.PasswordField] {
		return errors.New("hidden_fields must not include username_field or password_field")
	}
	return nil
}

func (r FormRecipe) validateCognito() error {
	c := r.Cognito
	if len(c.UserPoolID) > maxCognitoPoolIDLen || !cognitoPoolID.MatchString(c.UserPoolID) || strings.HasPrefix(c.UserPoolID, "cn-") {
		return errors.New("cognito user_pool_id must be <region>_<id> (e.g. eu-west-1_AbCdEf123), outside the China regions")
	}
	if len(c.ClientID) > maxCognitoClientIDLen || !cognitoClientID.MatchString(c.ClientID) {
		return errors.New("cognito client_id must be lower-case letters and digits")
	}
	if r.LoginPagePath != "" || len(r.HiddenFields) > 0 || r.LoginPostPath != "" || r.LoginFormat != "" ||
		r.UsernameField != "" || r.PasswordField != "" || r.TokenJSONField != "" || r.LoginHost != "" {
		return errors.New("a cognito sign-in takes no login_*, hidden_fields, username_field, password_field, token_json_field or login_host")
	}
	if r.SignOutPath != "" {
		return errors.New("a cognito sign-in signs out with RevokeToken and takes no sign_out_path")
	}
	if r.SessionKind != SessionKindToken {
		return errors.New("a cognito sign-in requires the token session kind")
	}
	return nil
}

func (r FormRecipe) validateSession() error {
	switch r.SessionKind {
	case SessionKindCookie:
		return r.validateCookieSession()
	case SessionKindToken:
		return r.validateTokenSession()
	default:
		return errors.New("session_kind must be cookie or token")
	}
}

func (r FormRecipe) validateCookieSession() error {
	if len(r.SessionCookies) == 0 {
		return errors.New("the cookie session kind requires session_cookies")
	}
	seen := map[string]bool{}
	for _, c := range r.SessionCookies {
		if !validToken(c) {
			return errors.New("session_cookies entries must be valid cookie names")
		}
		if seen[c] {
			return errors.New("session_cookies must not list a cookie twice")
		}
		seen[c] = true
	}
	if r.SignOutPath == "" {
		return errors.New("the cookie session kind requires sign_out_path")
	}
	if r.TokenJSONField != "" || r.TokenStorage != "" || r.TokenStorageValue != "" || r.TokenHeader != "" || r.MaxTokenLife != "" || len(r.TokenStorageExtra) > 0 {
		return errors.New("token_* and max_token_life settings are only valid with the token session kind")
	}
	return nil
}

func (r FormRecipe) validateTokenSession() error {
	if len(r.SessionCookies) > 0 {
		return errors.New("session_cookies is only valid with the cookie session kind")
	}
	if r.Cognito == nil && !validJSONFieldPath(r.TokenJSONField) {
		return errors.New("the token session kind requires token_json_field, a dotted path of field names")
	}
	area, key := r.TokenStorageParts()
	switch area {
	case TokenStorageLocal, TokenStorageSession, TokenStorageCookie:
	default:
		return errors.New("token_storage must be local:<key>, session:<key> or cookie:<name>")
	}
	if key == "" || strings.ContainsFunc(key, isControlOrSpace) {
		return errors.New("token_storage needs a key without spaces or control characters")
	}
	if area == TokenStorageCookie && !validToken(key) {
		return errors.New("token_storage cookie:<name> needs a valid cookie name")
	}
	if r.TokenStorageValue != "" && strings.Count(r.TokenStorageValue, TokenPlaceholder) != 1 {
		return fmt.Errorf("token_storage_value must contain %s exactly once", TokenPlaceholder)
	}
	if strings.ContainsFunc(r.TokenStorageValue, isControl) {
		return errors.New("token_storage_value must not contain control characters")
	}
	name, template := r.TokenHeaderParts()
	if !validToken(name) || !strings.Contains(r.TokenHeader, ":") {
		return errors.New("the token session kind requires token_header as 'Name: template'")
	}
	if strings.Count(template, TokenPlaceholder) != 1 || strings.ContainsFunc(template, isControl) {
		return fmt.Errorf("token_header's template must contain %s exactly once and no control characters", TokenPlaceholder)
	}
	return r.validateStoredValues(area, key)
}

// validateStoredValues checks the extra stored values against each other and the primary
// token storage (primaryArea, primaryKey).
func (r FormRecipe) validateStoredValues(primaryArea, primaryKey string) error {
	if len(r.TokenStorageExtra) > MaxStoredValues {
		return fmt.Errorf("token_storage_extra takes at most %d values", MaxStoredValues)
	}
	seen := map[string]bool{primaryArea + ":" + primaryKey: true}
	for _, v := range r.TokenStorageExtra {
		if v.Storage != TokenStorageLocal && v.Storage != TokenStorageSession {
			return errors.New("token_storage_extra storage must be local or session")
		}
		if v.Key == "" || len(v.Key) > MaxStoredValueKey || strings.ContainsFunc(v.Key, isControlOrSpace) {
			return fmt.Errorf("token_storage_extra keys must be 1 to %d characters, without spaces or control characters", MaxStoredValueKey)
		}
		if seen[v.Storage+":"+v.Key] {
			return errors.New("token_storage_extra must not repeat a key, nor the token_storage key")
		}
		seen[v.Storage+":"+v.Key] = true
		if v.Value == "" || len(v.Value) > MaxStoredValueLength || strings.ContainsFunc(v.Value, isControl) {
			return fmt.Errorf("token_storage_extra values must be 1 to %d characters, without control characters", MaxStoredValueLength)
		}
		if strings.Count(v.Value, TokenPlaceholder) > 1 {
			return fmt.Errorf("token_storage_extra values may contain %s at most once", TokenPlaceholder)
		}
		for _, ref := range templateVariable.FindAllString(v.Value, -1) {
			if ref != TokenPlaceholder && ref != SignedInAtMsPlaceholder && ref != ExpiresInPlaceholder {
				return fmt.Errorf("token_storage_extra values may use only %s, %s and %s", TokenPlaceholder, SignedInAtMsPlaceholder, ExpiresInPlaceholder)
			}
		}
	}
	return nil
}

func (r FormRecipe) validateLifetimes() error {
	if r.MaxSession != "" {
		d, err := time.ParseDuration(r.MaxSession)
		if err != nil || d <= 0 || d > MaxMaxSession {
			return errors.New(`max_session must be a duration with a unit (e.g. "60m"), above 0 and at most 4h`)
		}
	}
	if r.MaxTokenLife != "" {
		d, err := time.ParseDuration(r.MaxTokenLife)
		if err != nil || d <= 0 || d > MaxMaxTokenLife {
			return errors.New(`max_token_life must be a duration with a unit (e.g. "8h"), above 0 and at most 24h`)
		}
	}
	return nil
}

// validateRecipePath checks a recipe path: one leading slash, no "//" prefix (which a URL
// parser reads as another host), no backslash, percent sign, control character or
// fragment, and a query only where allowQuery is set. Paths are taken literally, so a
// percent sign (an escape) is refused rather than given an ambiguous meaning.
func validateRecipePath(field, p string, required, allowQuery bool) error {
	if p == "" {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return fmt.Errorf("%s must begin with a single /", field)
	}
	if strings.ContainsAny(p, "\\#%") || strings.ContainsFunc(p, isControlOrSpace) {
		return fmt.Errorf("%s must not contain a backslash, #, %%, space or control character", field)
	}
	if strings.Contains(p, "?") && !allowQuery {
		return fmt.Errorf("%s must not contain a query string", field)
	}
	return nil
}

// validLoginHost accepts "host" or "host:port": a DNS name or IPv4 literal of letters,
// digits, dots and hyphens, or a bracketed IPv6 literal, and an optional port 1-65535.
func validLoginHost(h string) bool {
	host, port := h, ""
	if strings.HasPrefix(h, "[") {
		end := strings.Index(h, "]")
		if end < 0 {
			return false
		}
		host, port = h[1:end], strings.TrimPrefix(h[end+1:], ":")
		if h[end+1:] != "" && !strings.HasPrefix(h[end+1:], ":") {
			return false
		}
		if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
			return false
		}
	} else {
		if i := strings.LastIndex(h, ":"); i >= 0 {
			host, port = h[:i], h[i+1:]
		}
		if !validHostName(host) {
			return false
		}
	}
	if port == "" {
		return !strings.HasSuffix(h, ":")
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// validHostName accepts a non-empty name of ASCII letters, digits, dots and hyphens.
func validHostName(h string) bool {
	if h == "" {
		return false
	}
	for _, r := range h {
		if !(r == '.' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

// validateBrowserHosts checks the browser hosts: each a lower-case DNS name of at least two
// labels, no IP literal, port or wildcard, none listed twice, at most MaxBrowserHosts.
func validateBrowserHosts(hosts []string) error {
	if len(hosts) > MaxBrowserHosts {
		return fmt.Errorf("browser_hosts lists more than %d hosts", MaxBrowserHosts)
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		if !validBrowserHost(h) {
			return fmt.Errorf("browser_hosts: %q must be a lower-case DNS name with a dot, and no port, IP address or wildcard", h)
		}
		if seen[h] {
			return fmt.Errorf("browser_hosts lists %q twice", h)
		}
		seen[h] = true
	}
	return nil
}

// validBrowserHost accepts a lower-case DNS name of two or more labels, each 1-63
// letters, digits or inner hyphens, not all-numeric in the last label (so no IPv4
// literal), at most 253 characters.
func validBrowserHost(h string) bool {
	if len(h) > 253 || h != strings.ToLower(h) {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !validDNSLabel(l) {
			return false
		}
	}
	return strings.ContainsFunc(labels[len(labels)-1], func(r rune) bool { return r < '0' || r > '9' })
}

func validDNSLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, r := range l {
		if !(r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z')) {
			return false
		}
	}
	return true
}

// validFieldName accepts a form or JSON field name: non-empty, no spaces or control
// characters.
func validFieldName(f string) bool {
	return f != "" && !strings.ContainsFunc(f, isControlOrSpace)
}

// validJSONFieldPath accepts a dotted path of non-empty field names.
func validJSONFieldPath(p string) bool {
	if p == "" {
		return false
	}
	for _, part := range strings.Split(p, ".") {
		if !validFieldName(part) {
			return false
		}
	}
	return true
}

// validToken accepts an RFC 9110 token (header and cookie names).
func validToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r > 0x7e || r <= 0x20 || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r) {
			return false
		}
	}
	return true
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

func isControlOrSpace(r rune) bool { return isControl(r) || r == ' ' }
