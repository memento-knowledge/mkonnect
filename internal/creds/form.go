// internal/creds/form.go
package creds

import (
	"errors"
	"fmt"
	"net"
	"net/url"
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

// Session lifetime bounds. The maxima are guardrails, not tuning knobs: a session held by
// a browser outside this connector must end soon, and a token the connector cannot revoke
// must not outlive a day. They are deliberately not configurable.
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
	LoginPostPath string `json:"login_post_path"`
	LoginFormat   string `json:"login_format"`
	UsernameField string `json:"username_field"`
	PasswordField string `json:"password_field"`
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
func (r FormRecipe) Validate() error {
	if err := r.validateLogin(); err != nil {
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
	return r.validateLifetimes()
}

func (r FormRecipe) validateLogin() error {
	if err := validateRecipePath("login_page_path", r.LoginPagePath, false, false); err != nil {
		return err
	}
	if len(r.HiddenFields) > 0 && r.LoginPagePath == "" {
		return errors.New("hidden_fields requires login_page_path")
	}
	for _, f := range r.HiddenFields {
		if !validFieldName(f) {
			return errors.New("hidden_fields entries must be non-empty field names without spaces or control characters")
		}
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
	for _, c := range r.SessionCookies {
		if !validToken(c) {
			return errors.New("session_cookies entries must be valid cookie names")
		}
	}
	if r.SignOutPath == "" {
		return errors.New("the cookie session kind requires sign_out_path")
	}
	if r.TokenJSONField != "" || r.TokenStorage != "" || r.TokenStorageValue != "" || r.TokenHeader != "" {
		return errors.New("token_* settings are only valid with the token session kind")
	}
	return nil
}

func (r FormRecipe) validateTokenSession() error {
	if len(r.SessionCookies) > 0 {
		return errors.New("session_cookies is only valid with the cookie session kind")
	}
	if !validJSONFieldPath(r.TokenJSONField) {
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
	return nil
}

func (r FormRecipe) validateLifetimes() error {
	maxSession := DefaultMaxSession
	if r.MaxSession != "" {
		d, err := time.ParseDuration(r.MaxSession)
		if err != nil || d <= 0 || d > MaxMaxSession {
			return errors.New(`max_session must be a duration with a unit (e.g. "60m"), above 0 and at most 4h`)
		}
		maxSession = d
	}
	if r.MaxTokenLife != "" {
		d, err := time.ParseDuration(r.MaxTokenLife)
		if err != nil || d <= 0 || d > MaxMaxTokenLife {
			return errors.New(`max_token_life must be a duration with a unit (e.g. "8h"), above 0 and at most 24h`)
		}
		if d < maxSession {
			return errors.New("max_token_life must not be shorter than max_session")
		}
	}
	return nil
}

// validateRecipePath checks a recipe path: one leading slash, no "//" prefix (which a URL
// parser reads as another host), no backslash, control character or fragment, and a query
// only where allowQuery is set.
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
	if strings.ContainsAny(p, "\\#") || strings.ContainsFunc(p, isControlOrSpace) {
		return fmt.Errorf("%s must not contain a backslash, #, space or control character", field)
	}
	if strings.Contains(p, "?") && !allowQuery {
		return fmt.Errorf("%s must not contain a query string", field)
	}
	return nil
}

// validLoginHost accepts "host" or "host:port" with nothing else around it.
func validLoginHost(h string) bool {
	if strings.ContainsAny(h, "/\\@?#") || strings.ContainsFunc(h, isControlOrSpace) {
		return false
	}
	u, err := url.Parse("https://" + h)
	if err != nil || u.Host != h || u.Hostname() == "" {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := net.LookupPort("tcp", port); err != nil {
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
