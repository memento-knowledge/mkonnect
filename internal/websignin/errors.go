// Package websignin signs in to a web application with a sign-in-only tool's recipe
// (creds.FormRecipe) and keeps the resulting sessions. It returns only the session values
// the recipe names (a few cookies, or one token); the password never leaves this
// connector, and no other part of a response is kept.
package websignin

import "time"

// Error codes of web_sign_in_result and web_sign_out_result. They are a published
// contract with the platform (ADR-139 §3); a change here must be coordinated.
const (
	CodeCredentialRejected    = "credential_rejected"
	CodeSignInFormChanged     = "sign_in_form_changed"
	CodeSecondFactorRequired  = "second_factor_required"
	CodeNotSignedIn           = "not_signed_in"
	CodeHostMismatch          = "host_mismatch"
	CodeCredentialReflected   = "credential_reflected"
	CodeTokenNotFound         = "token_not_found"
	CodeTokenUnbounded        = "token_unbounded"
	CodeAccountBusy           = "account_busy"
	CodeSignInTimeout         = "sign_in_timeout"
	CodeExpired               = "expired"
	CodeUpstreamUnreachable   = "upstream_unreachable"
	CodeUpstreamError         = "upstream_error"
	CodeToolNotConfigured     = "tool_not_configured"
	CodeSessionLost           = "session_lost"
	CodeConnectorBusy         = "connector_busy"
	CodeCriticalPatchRequired = "critical_patch_required"
)

// Error is a coded sign-in or sign-out failure. Its message is the code alone: it never
// carries a host, a path, a response body or a credential. ExpiresAt is set for
// account_busy when a live session's expiry is known.
type Error struct {
	Code      string
	ExpiresAt time.Time
}

func (e *Error) Error() string { return "web sign-in: " + e.Code }

func codeErr(code string) *Error { return &Error{Code: code} }
