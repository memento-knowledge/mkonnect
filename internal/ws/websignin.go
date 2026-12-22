package ws

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/gateway"
	"github.com/memento-knowledge/mkonnect/internal/plugin"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/websignin"
)

// webSignInSlots bounds concurrent sign-ins, apart from the http_request workers so a
// burst of sign-ins cannot starve forwarded requests (and the reverse).
const webSignInSlots = 2

// testSignInBudget bounds the sign-in and sign-out a test_connection makes.
const testSignInBudget = 15 * time.Second

// SetWebSignIn provides the process-scoped session table that serves web_sign_in and
// web_sign_out. Without it those messages are answered tool_not_configured.
func (c *Client) SetWebSignIn(t *websignin.Table) {
	c.webSignIn = t
}

// dispatchWebSignIn decodes and starts a web_sign_in.
func (c *Client) dispatchWebSignIn(ctx context.Context, s gateway.Sender, raw json.RawMessage) {
	var msg proto.WebSignInMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		slog.Warn("malformed web_sign_in message", "err", err)
		return
	}
	if !websignin.ValidID(msg.Tool) || !websignin.ValidID(msg.Owner) {
		slog.Warn("web_sign_in dropped: invalid tool or owner", "tool_len", len(msg.Tool), "owner_len", len(msg.Owner))
		return
	}
	reply := proto.WebSignInResultMsg{Type: "web_sign_in_result", RequestID: msg.RequestID, ResponderID: msg.ResponderID}
	if code := c.refuseWebSignIn(msg); code != "" {
		reply.Error = code
		c.sendWebReply(ctx, s, reply)
		return
	}
	select {
	case c.webSignInSem <- struct{}{}:
	default:
		reply.Error = websignin.CodeConnectorBusy
		c.sendWebReply(ctx, s, reply)
		return
	}
	c.inFlight.Add(1)
	go func() {
		defer c.inFlight.Done()
		defer func() { <-c.webSignInSem }()
		// A sign-in, once started, finishes (or signs out) even if the connection drops:
		// abandoning it mid-way could leave a session the table does not know.
		c.handleWebSignIn(context.WithoutCancel(ctx), s, msg, reply)
	}()
}

// refuseWebSignIn returns the code of a sign-in that must not start, or "".
func (c *Client) refuseWebSignIn(msg proto.WebSignInMsg) string {
	if c.criticalPatchRequired.Load() {
		return websignin.CodeCriticalPatchRequired
	}
	// Unlike http_request, a deadline is required: a sign-in nobody waits for would
	// hold the account for nothing.
	if expired, _, err := plugin.RequestExpired(msg.ReplyBy, time.Now()); msg.ReplyBy == "" || err != nil || expired {
		return websignin.CodeExpired
	}
	if msg.MaxSeconds <= 0 {
		return websignin.CodeExpired
	}
	if c.webSignIn == nil || !c.isSignInOnly(msg.Tool) {
		return websignin.CodeToolNotConfigured
	}
	return ""
}

func (c *Client) handleWebSignIn(ctx context.Context, s gateway.Sender, msg proto.WebSignInMsg, reply proto.WebSignInResultMsg) {
	_, deadline, _ := plugin.RequestExpired(msg.ReplyBy, time.Now())
	maxSession := time.Duration(msg.MaxSeconds) * time.Second
	res, err := c.webSignIn.SignIn(ctx, msg.Tool, msg.Host, msg.Owner, maxSession, deadline)
	if err != nil {
		reply.Error = err.Code
		if !err.ExpiresAt.IsZero() {
			reply.ExpiresAt = err.ExpiresAt.UTC().Format(time.RFC3339)
		}
		slog.Info("web_sign_in refused", "tool", msg.Tool, "owner", msg.Owner, "code", err.Code)
	} else {
		reply.SessionID = res.SessionID
		reply.ExpiresAt = res.ExpiresAt.UTC().Format(time.RFC3339)
		reply.Session = wireSession(res.Recipe, res.Session)
	}
	c.sendWebReply(ctx, s, reply)
}

// wireSession converts a session to the message shape a browser loads, using the recipe
// the session was made with.
func wireSession(recipe creds.FormRecipe, sess *websignin.Session) *proto.WebSession {
	if sess.Kind == creds.SessionKindCookie {
		out := &proto.WebSession{Kind: creds.SessionKindCookie, Cookies: []proto.WebCookie{}}
		for _, ck := range sess.Cookies {
			out.Cookies = append(out.Cookies, wireCookie(ck))
		}
		return out
	}
	area, key := recipe.TokenStorageParts()
	value := sess.Token
	if recipe.TokenStorageValue != "" {
		value = strings.Replace(recipe.TokenStorageValue, creds.TokenPlaceholder, sess.Token, 1)
	}
	out := &proto.WebSession{Kind: creds.SessionKindToken, Storage: area, Key: key, Value: value}
	vars := creds.StoredValueVars{Token: sess.Token, SignedInAt: sess.SignedInAt, ExpiresIn: sess.TokenExpiresIn()}
	for _, v := range recipe.TokenStorageExtra {
		out.Stored = append(out.Stored, proto.WebStoredValue{Storage: v.Storage, Key: v.Key, Value: v.Render(vars)})
	}
	return out
}

func wireCookie(ck http.Cookie) proto.WebCookie {
	expires := float64(-1)
	if !ck.Expires.IsZero() {
		expires = float64(ck.Expires.Unix())
	}
	sameSite := "Lax"
	switch ck.SameSite {
	case http.SameSiteStrictMode:
		sameSite = "Strict"
	case http.SameSiteNoneMode:
		sameSite = "None"
	}
	return proto.WebCookie{
		Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path, Expires: expires,
		HTTPOnly: ck.HttpOnly, Secure: ck.Secure, SameSite: sameSite,
	}
}

// dispatchWebSignOut decodes and runs a web_sign_out. It has no slot limit and no
// critical-patch gate: ending a session is always allowed.
func (c *Client) dispatchWebSignOut(ctx context.Context, s gateway.Sender, raw json.RawMessage) {
	var msg proto.WebSignOutMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		slog.Warn("malformed web_sign_out message", "err", err)
		return
	}
	if !websignin.ValidID(msg.Tool) || (msg.SessionID == "" && !websignin.ValidID(msg.Owner)) {
		slog.Warn("web_sign_out dropped: invalid tool, session or owner", "tool_len", len(msg.Tool), "owner_len", len(msg.Owner))
		return
	}
	c.inFlight.Add(1)
	go func() {
		defer c.inFlight.Done()
		reply := proto.WebSignOutResultMsg{Type: "web_sign_out_result", RequestID: msg.RequestID, ResponderID: msg.ResponderID, OK: true}
		if c.webSignIn != nil {
			if err := c.webSignIn.SignOut(msg.Tool, msg.SessionID, msg.Owner); err != nil {
				reply.OK = false
				reply.Error = err.Code
			}
		}
		c.sendWebReply(context.WithoutCancel(ctx), s, reply)
	}()
}

func (c *Client) sendWebReply(ctx context.Context, s gateway.Sender, reply any) {
	sctx, cancel := context.WithTimeout(ctx, connectionStatusTimeout)
	defer cancel()
	if err := s.Send(sctx, reply); err != nil {
		slog.Warn("failed to send web sign-in reply", "err", err)
	}
}

// probeSignInTool tests a sign-in-only tool by signing in and out. It reports only a
// status and an error code; the token's lifetime is logged, never sent.
func (c *Client) probeSignInTool(ctx context.Context, key string) proto.TestResultMsg {
	result := proto.TestResultMsg{Type: "test_result", ProviderKey: key}
	if c.webSignIn == nil {
		result.Status = "unreachable"
		result.Diagnostic = signInNotSupportedDiagnostic
		return result
	}
	if c.criticalPatchRequired.Load() {
		// Signing in posts the password: suspended like web_sign_in.
		result.Status = "unreachable"
		result.Diagnostic = websignin.CodeCriticalPatchRequired
		return result
	}
	if c.webSignIn.IsBusy(key) {
		// Signing in now could end a live session of a single-session account.
		result.Status = "connected"
		result.Diagnostic = websignin.CodeAccountBusy
		return result
	}
	lifetime, err := c.webSignIn.Test(ctx, key, time.Now().Add(testSignInBudget))
	if err == nil {
		result.Status = "connected"
		if lifetime > 0 {
			slog.Info("test_connection: signed in", "tool", key, "token_valid_for", lifetime.Round(time.Second).String())
		}
		return result
	}
	result.Status = testStatusFor(err.Code)
	result.Diagnostic = err.Code
	return result
}

// testStatusFor maps a sign-in error code to a test_result status.
func testStatusFor(code string) string {
	switch code {
	case websignin.CodeCredentialRejected, websignin.CodeSecondFactorRequired:
		return "auth_failure"
	case websignin.CodeSignInTimeout:
		return "timeout"
	case websignin.CodeAccountBusy:
		return "connected"
	default:
		return "unreachable"
	}
}

// keepsStatusCache reports a test result that says nothing new about the tool, so the
// cached status is left as it was.
func keepsStatusCache(result proto.TestResultMsg) bool {
	return result.Status == "connected" && result.Diagnostic == websignin.CodeAccountBusy
}
