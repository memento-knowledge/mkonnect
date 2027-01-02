// Package proto defines the JSON message types for the mkonnect <-> Bridge Gateway WebSocket protocol.
package proto

import (
	"encoding/json"
	"fmt"
)

// TypedMessage is used to inspect the Type field before full unmarshalling.
type TypedMessage struct {
	Type string `json:"type"`
}

// HelloMsg is sent by the connector to the gateway to initiate a session.
// On first run, RegistrationToken is set and Signature is nil.
// On reconnect, Signature is set and RegistrationToken is empty.
//
// The last three fields offer the gateway a key this connector made. NewKeyProof is signed by that
// key and RotationSignature by the current one, both over challenge||connector_id||new_public_key;
// RotationSignature is absent at registration. An older gateway ignores all three.
type HelloMsg struct {
	Type              string `json:"type"`
	ConnectorID       string `json:"connector_id"`
	ProtocolVersion   string `json:"protocol_version"`
	ConnectorVersion  string `json:"connector_version"`
	RegistrationToken string `json:"registration_token,omitempty"`
	Signature         []byte `json:"signature,omitempty"`
	NewPublicKey      []byte `json:"new_public_key,omitempty"`
	NewKeyProof       []byte `json:"new_key_proof,omitempty"`
	RotationSignature []byte `json:"rotation_signature,omitempty"`
}

// HandshakeOkMsg is sent by the gateway after a successful handshake (registration or reconnect).
// PrivateKey is set only on first-run registration with an older gateway, which makes the key itself.
// KeyAccepted means the gateway now knows this connector by the HELLO's NewPublicKey; RotateKey asks
// a connector whose key the gateway made to replace it. DeprecationNotice and CriticalPatch implement
// the protocol_version compatibility window (ADR-063 §10) — a non-empty DeprecationNotice means
// the connector's protocol_version is still accepted but scheduled for removal; CriticalPatch
// means the gateway wants new tool dispatch suspended until the connector is updated.
type HandshakeOkMsg struct {
	Type              string `json:"type"`
	DeprecationNotice string `json:"deprecation_notice,omitempty"`
	CriticalPatch     bool   `json:"critical_patch_required,omitempty"`
	PrivateKey        []byte `json:"private_key,omitempty"`
	RotateKey         bool   `json:"rotate_key,omitempty"`
	KeyAccepted       bool   `json:"key_accepted,omitempty"`
}

// ChallengeMsg is sent by the gateway, unconditionally, as the first message on every
// connection attempt — both first-run registration (which ignores it) and reconnect
// (which signs it) receive it before sending HelloMsg.
type ChallengeMsg struct {
	Type      string `json:"type"`
	Challenge Nonce  `json:"challenge"`
}

// Nonce wraps a 32-byte array that serialises as base64 JSON.
type Nonce [32]byte

func (n Nonce) MarshalJSON() ([]byte, error) {
	return json.Marshal(n[:])
}

func (n *Nonce) UnmarshalJSON(data []byte) error {
	var b []byte
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	if len(b) != 32 {
		return fmt.Errorf("proto: nonce must be 32 bytes, got %d", len(b))
	}
	copy(n[:], b)
	return nil
}

// HandshakeErrorMsg is sent by the gateway to reject a handshake (registration or reconnect).
type HandshakeErrorMsg struct {
	Type   string `json:"type"` // "handshake_error"
	Code   int    `json:"code"`
	Reason string `json:"reason"`
}

// HealthMsg is an application-level heartbeat the connector sends every 30 seconds.
// The gateway's post-auth message loop only updates its liveness tracking from this
// message type — a transport-level WebSocket ping/pong frame is invisible to it.
type HealthMsg struct {
	Type string `json:"type"` // "health"
}

// HTTPRequestMsg is an inbound proxied HTTP request delivered by the gateway.
// ProviderKey identifies which plugin backend to forward to.
// ResponderID is the UUID of the platform worker replica that sent this request and must be
// echoed back verbatim in the matching HTTPResponseMsg — the bridge gateway uses it as the
// SQS MessageGroupId so the response routes to the correct replica. Omitting it causes the
// platform to silently drop the response and time out after 30 s.
// Body is plain UTF-8 text (or nil), NOT base64 — use *string, not []byte.
// ExpiresAt is an OPTIONAL caller-supplied deadline in RFC 3339 format with a UTC offset
// (e.g. "2026-10-20T12:00:00Z"; fractional seconds are allowed). When it is present and has
// already passed by the time the connector receives the request, the connector does not
// forward the request to the upstream and instead returns a synthesised response marked with
// the X-Mkonnect-Error "expired" code — a safe default against the outbound queue
// redelivering a request the caller has already abandoned. When the field is absent (older
// platform messages) or cannot be parsed, the request is handled exactly as before, so the
// field is backward-compatible and simply ignored by older connectors. The value MUST be a
// JSON string: a non-string value (e.g. a number) makes the whole frame unreadable and it is
// dropped. The deadline is compared against the connector host's clock, which should be
// NTP-synced for the check to be meaningful.
type HTTPRequestMsg struct {
	Type        string            `json:"type"`
	RequestID   string            `json:"request_id"`
	ResponderID string            `json:"responder_id"`
	ProviderKey string            `json:"provider_key"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        *string           `json:"body"`
	ExpiresAt   string            `json:"expires_at,omitempty"`
}

// HTTPResponseMsg is the outbound reply to an HTTPRequestMsg.
// ResponderID must be copied verbatim from the matching HTTPRequestMsg.
// Body is plain UTF-8 text (or nil), NOT base64.
type HTTPResponseMsg struct {
	Type        string            `json:"type"`
	RequestID   string            `json:"request_id"`
	ResponderID string            `json:"responder_id"`
	StatusCode  int               `json:"status_code"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        *string           `json:"body"`
}

// PluginStatus reports the connection state of one plugin as known to the connector.
type PluginStatus struct {
	ProviderKey  string `json:"provider_key"`
	Status       string `json:"status"` // "configured_connected" | "configured_error" | "not_configured"
	LastTestedAt string `json:"last_tested_at,omitempty"`
	ErrorDetail  string `json:"error_detail,omitempty"`
	// SignInRecipe is true for a sign-in-only tool (auth "form"): it holds a sign-in
	// recipe and answers web_sign_in / web_sign_out only. The recipe's values are never
	// reported.
	SignInRecipe bool `json:"sign_in_recipe,omitempty"`
}

// ConnectionStatusMsg is emitted by the connector on connect, config change, and heartbeat.
type ConnectionStatusMsg struct {
	Type    string         `json:"type"` // "connection_status"
	Plugins []PluginStatus `json:"plugins"`
}

// StatusRequestMsg is sent by the platform to request an immediate ConnectionStatusMsg push.
type StatusRequestMsg struct {
	Type string `json:"type"` // "status_request"
}

// TestConnectionMsg is sent by the platform to trigger a live connectivity test for one plugin.
type TestConnectionMsg struct {
	Type        string `json:"type"` // "test_connection"
	ProviderKey string `json:"provider_key"`
}

// TestResultMsg is the connector's reply after running a connectivity test.
type TestResultMsg struct {
	Type        string `json:"type"` // "test_result"
	ProviderKey string `json:"provider_key"`
	Status      string `json:"status"` // "connected" | "auth_failure" | "unreachable" | "timeout"
	Diagnostic  string `json:"diagnostic,omitempty"`
	// BrowserHosts reports, for a tool with browser hosts, whether this connector reaches
	// each of them on port 443.
	BrowserHosts []BrowserHostReach `json:"browser_hosts,omitempty"`
}

// BrowserHostReach is the result of dialing one browser host on port 443. Status is
// "reachable", "unreachable" or "timeout"; Diagnostic is an address-free error class.
type BrowserHostReach struct {
	Host       string `json:"host"`
	Status     string `json:"status"`
	Diagnostic string `json:"diagnostic,omitempty"`
}

// WebSignInMsg asks the connector to sign in to a sign-in-only tool and return the
// session (ADR-139 §3). ResponderID must be echoed on the result, as on http_request.
// ReplyBy (RFC 3339) is when the platform stops waiting; it is required.
type WebSignInMsg struct {
	Type        string `json:"type"` // "web_sign_in"
	RequestID   string `json:"request_id"`
	ResponderID string `json:"responder_id"`
	Tool        string `json:"tool"`
	Host        string `json:"host"`
	Owner       string `json:"owner"`
	MaxSeconds  int64  `json:"max_seconds"`
	ReplyBy     string `json:"reply_by"`
}

// WebSignInResultMsg answers a WebSignInMsg with a session or an error code. It is the
// one message that carries session values; it never carries the password.
type WebSignInResultMsg struct {
	Type        string      `json:"type"` // "web_sign_in_result"
	RequestID   string      `json:"request_id"`
	ResponderID string      `json:"responder_id"`
	SessionID   string      `json:"session_id,omitempty"`
	ExpiresAt   string      `json:"expires_at,omitempty"`
	Session     *WebSession `json:"session,omitempty"`
	Error       string      `json:"error,omitempty"`
}

// WebSession is a signed-in session in the shape a browser loads: the named cookies
// (Playwright storageState cookies) or one token and where the page keeps it. Stored are
// more values a token session's pages keep next to the token; a platform that does not
// know the field ignores it and still loads the token.
type WebSession struct {
	Kind    string           `json:"kind"` // "cookie" | "token"
	Cookies []WebCookie      `json:"cookies,omitempty"`
	Storage string           `json:"storage,omitempty"` // "local" | "session" | "cookie"
	Key     string           `json:"key,omitempty"`
	Value   string           `json:"value,omitempty"`
	Stored  []WebStoredValue `json:"stored,omitempty"`
}

// WebStoredValue is one more value of a token session, for local or session storage. A
// value may carry the token: treat it as a credential.
type WebStoredValue struct {
	Storage string `json:"storage"` // "local" | "session"
	Key     string `json:"key"`
	Value   string `json:"value"`
}

// WebCookie is one cookie in Playwright storageState form. Expires is Unix seconds, or
// -1 for a session cookie.
type WebCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	SameSite string  `json:"sameSite"` // "Strict" | "Lax" | "None"
}

// WebSignOutMsg ends a session by SessionID or, when that is empty, by Owner.
type WebSignOutMsg struct {
	Type        string `json:"type"` // "web_sign_out"
	RequestID   string `json:"request_id"`
	ResponderID string `json:"responder_id"`
	Tool        string `json:"tool"`
	SessionID   string `json:"session_id,omitempty"`
	Owner       string `json:"owner,omitempty"`
}

// WebSignOutResultMsg answers a WebSignOutMsg: OK, or an error code.
type WebSignOutResultMsg struct {
	Type        string `json:"type"` // "web_sign_out_result"
	RequestID   string `json:"request_id"`
	ResponderID string `json:"responder_id"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
}
