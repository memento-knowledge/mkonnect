package websignin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

const (
	testPoolID       = "eu-west-1_Example1"
	testClientID     = "0a1b2c3d4e5f6g7h8i9j"
	testSRPUserID    = "5d2b8f0e-0000-4000-8000-00000000c0de"
	testRefreshToken = "refresh-token-value-0123456789"
)

// cognitoStub is Cognito's side of an SRP sign-in for tests. Each field changes one answer.
type cognitoStub struct {
	t   *testing.T
	srp *srpServer

	accessToken     string
	initiateFault   string // exception type answered to InitiateAuth
	initiateMessage string
	initiateStatus  int
	firstChallenge  string // answered instead of PASSWORD_VERIFIER
	afterChallenge  string // answered to RespondToAuthChallenge instead of tokens
	noAccessToken   bool
	noRefreshToken  bool
	faultByHeader   bool // the exception type only in the error-type header
	revokeFault     string
	revokeStatus    int
	appRefuses      bool // the application's signed-in check answers 404

	mu      sync.Mutex
	calls   []string
	revoked []string
}

func newCognitoStub(t *testing.T, accessToken string) *cognitoStub {
	return &cognitoStub{t: t, srp: newSRPServer(t, "Example1", testSRPUserID, testPassword), accessToken: accessToken}
}

func (s *cognitoStub) handler(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), cognitoTargetPrefix)
	s.mu.Lock()
	s.calls = append(s.calls, op)
	s.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/" || r.Header.Get("Content-Type") != cognitoContentType {
		s.t.Errorf("unexpected Cognito request: %s %s %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
	}
	var body map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch op {
	case "InitiateAuth":
		s.initiate(w, body)
	case "RespondToAuthChallenge":
		s.respond(w, body)
	case "RevokeToken":
		s.revoke(w, body)
	default:
		s.fault(w, http.StatusBadRequest, "UnknownOperationException", "")
	}
}

func (s *cognitoStub) initiate(w http.ResponseWriter, body map[string]json.RawMessage) {
	var flow, client string
	var params map[string]string
	_ = json.Unmarshal(body["AuthFlow"], &flow)
	_ = json.Unmarshal(body["ClientId"], &client)
	_ = json.Unmarshal(body["AuthParameters"], &params)
	if flow != cognitoAuthFlowSRP || client != testClientID || params["USERNAME"] != testUsername || params["SRP_A"] == "" {
		s.t.Errorf("unexpected InitiateAuth: flow %q client %q", flow, client)
	}
	if _, sent := params["PASSWORD"]; sent {
		s.t.Error("the password must never be sent")
	}
	if s.initiateStatus != 0 {
		s.fault(w, s.initiateStatus, s.initiateFault, s.initiateMessage)
		return
	}
	if s.initiateFault != "" {
		s.fault(w, http.StatusBadRequest, s.initiateFault, s.initiateMessage)
		return
	}
	if s.firstChallenge != "" {
		writeJSON(w, map[string]any{"ChallengeName": s.firstChallenge, "ChallengeParameters": map[string]string{}})
		return
	}
	ch := s.srp.challenge(params["SRP_A"])
	writeJSON(w, map[string]any{"ChallengeName": challengePassword, "ChallengeParameters": map[string]string{
		"USER_ID_FOR_SRP": ch.UserID, "SALT": ch.SaltHex, "SRP_B": ch.BHex, "SECRET_BLOCK": ch.SecretBlock,
	}})
}

func (s *cognitoStub) respond(w http.ResponseWriter, body map[string]json.RawMessage) {
	var claim map[string]string
	_ = json.Unmarshal(body["ChallengeResponses"], &claim)
	if !s.srp.verify(claim) {
		s.fault(w, http.StatusBadRequest, excNotAuthorized, "Incorrect username or password.")
		return
	}
	if s.afterChallenge != "" {
		writeJSON(w, map[string]any{"ChallengeName": s.afterChallenge, "ChallengeParameters": map[string]string{}})
		return
	}
	result := map[string]any{"ExpiresIn": 86400, "TokenType": "Bearer"}
	if !s.noAccessToken {
		result["AccessToken"] = s.accessToken
	}
	if !s.noRefreshToken {
		result["RefreshToken"] = testRefreshToken
	}
	writeJSON(w, map[string]any{"AuthenticationResult": result})
}

func (s *cognitoStub) revoke(w http.ResponseWriter, body map[string]json.RawMessage) {
	var token, client string
	_ = json.Unmarshal(body["Token"], &token)
	_ = json.Unmarshal(body["ClientId"], &client)
	s.mu.Lock()
	s.revoked = append(s.revoked, token)
	s.mu.Unlock()
	if client != testClientID {
		s.t.Errorf("RevokeToken with client %q", client)
	}
	if s.revokeStatus != 0 {
		s.fault(w, s.revokeStatus, s.revokeFault, "")
		return
	}
	if s.revokeFault != "" {
		s.fault(w, http.StatusBadRequest, s.revokeFault, "")
		return
	}
	writeJSON(w, map[string]any{})
}

func (s *cognitoStub) fault(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", cognitoContentType)
	if s.faultByHeader {
		w.Header().Set("X-Amzn-ErrorType", kind+":http://internal.example.test/")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
		return
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": kind, "message": message})
}

func (s *cognitoStub) revokedTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", cognitoContentType)
	_ = json.NewEncoder(w).Encode(v)
}

func cognitoCred(mutate func(*creds.FormRecipe)) creds.Credential {
	recipe := &creds.FormRecipe{
		Cognito:           &creds.CognitoLogin{UserPoolID: testPoolID, ClientID: testClientID},
		SessionKind:       creds.SessionKindToken,
		TokenStorage:      "local:app.access",
		TokenHeader:       "Authorization: Bearer ${token}",
		SignedInCheckPath: "/api/me",
		MaxTokenLife:      "24h",
	}
	if mutate != nil {
		mutate(recipe)
	}
	return creds.Credential{BaseURL: "https://" + appHost, Auth: creds.AuthForm, Username: testUsername, Token: testPassword, Form: recipe}
}

// cognitoHarness serves the application (a bearer check of the stub's access token) and
// the Cognito stub.
func cognitoHarness(t *testing.T, tokenLife time.Duration) (*harness, *cognitoStub) {
	t.Helper()
	stub := newCognitoStub(t, jwt(float64(time.Now().Add(tokenLife).Unix())))
	h := newHarness(t, map[string]http.HandlerFunc{
		appHost: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/me" || stub.appRefuses {
				http.NotFound(w, r)
				return
			}
			bearerCheck(stub.accessToken)(w, r)
		},
		cognitoHost: stub.handler,
	})
	return h, stub
}

func TestCognitoSignInHandsBackTheAccessTokenAndRevokesAtSignOut(t *testing.T) {
	h, stub := cognitoHarness(t, 24*time.Hour)
	cred := cognitoCred(nil)

	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if sess.Kind != creds.SessionKindToken || sess.Token != stub.accessToken {
		t.Fatalf("unexpected session kind or token")
	}
	if got := sess.ExpiresAt.Sub(h.now); got != creds.DefaultMaxSession {
		t.Fatalf("max_session should bound the session, got +%v", got)
	}
	if got := sess.TokenExpiresIn(); got < 24*time.Hour-time.Second || got > 24*time.Hour {
		t.Fatalf("token lifetime %v", got)
	}
	if got := h.requests(cognitoHost); len(got) != 2 {
		t.Fatalf("expected InitiateAuth and RespondToAuthChallenge, got %v", got)
	}
	if got := h.requests(appHost); len(got) != 1 || got[0] != "GET /api/me" {
		t.Fatalf("expected one signed-in check, got %v", got)
	}
	if len(h.requests(otherHost)) != 0 || len(h.requests(loginHostName)) != 0 {
		t.Fatal("no other host may be reached")
	}
	if len(stub.revokedTokens()) != 0 {
		t.Fatal("a successful sign-in must not revoke")
	}

	if err := h.signer.SignOut(context.Background(), cred, sess); err != nil {
		t.Fatalf("sign-out failed: %v", err)
	}
	if got := stub.revokedTokens(); len(got) != 1 || got[0] != testRefreshToken {
		t.Fatalf("sign-out must revoke the refresh token once, got %d calls", len(got))
	}
}

func TestCognitoSignInErrors(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(s *cognitoStub, c *creds.Credential)
		want   string
		revoke bool
	}{
		{"wrong password", func(_ *cognitoStub, c *creds.Credential) { c.Token = "another-password-0123" }, CodeCredentialRejected, false},
		{"user not found", func(s *cognitoStub, _ *creds.Credential) { s.initiateFault = excUserNotFound }, CodeCredentialRejected, false},
		{"password reset required", func(s *cognitoStub, _ *creds.Credential) { s.initiateFault = excPasswordReset }, CodeCredentialRejected, false},
		{"SRP not enabled", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateMessage = excInvalidParameter, "USER_SRP_AUTH is not enabled for the client."
		}, CodeToolNotConfigured, false},
		{"unknown client", func(s *cognitoStub, _ *creds.Credential) { s.initiateFault = excResourceNotFound }, CodeToolNotConfigured, false},
		{"client secret, first wording", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateMessage = excNotAuthorized, "Client is configured with secret but SECRET_HASH was not received"
		}, CodeToolNotConfigured, false},
		{"client secret, second wording", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateMessage = excNotAuthorized, "Unable to verify secret hash for client"
		}, CodeToolNotConfigured, false},
		{"fault type only in the header", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.faultByHeader = excUserNotFound, true
		}, CodeCredentialRejected, false},
		{"prefixed fault type", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault = "com.amazonaws.cognito#" + excUserNotFound
		}, CodeCredentialRejected, false},
		{"unknown exception", func(s *cognitoStub, _ *creds.Credential) { s.initiateFault = "UserLambdaValidationException" }, CodeUpstreamError, false},
		{"throttled", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateStatus = "TooManyRequestsException", http.StatusTooManyRequests
		}, CodeUpstreamError, false},
		{"server error", func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateStatus = "InternalErrorException", http.StatusInternalServerError
		}, CodeUpstreamError, false},
		{"unexpected first challenge", func(s *cognitoStub, _ *creds.Credential) { s.firstChallenge = "CUSTOM_CHALLENGE" }, CodeNotSignedIn, false},
		{"second factor", func(s *cognitoStub, _ *creds.Credential) { s.afterChallenge = "SOFTWARE_TOKEN_MFA" }, CodeSecondFactorRequired, false},
		{"new password required", func(s *cognitoStub, _ *creds.Credential) { s.afterChallenge = "NEW_PASSWORD_REQUIRED" }, CodeCredentialRejected, false},
		{"device challenge", func(s *cognitoStub, _ *creds.Credential) { s.afterChallenge = "DEVICE_SRP_AUTH" }, CodeNotSignedIn, false},
		{"no access token", func(s *cognitoStub, _ *creds.Credential) { s.noAccessToken = true }, CodeTokenNotFound, false},
		{"token outlives max_token_life", func(_ *cognitoStub, c *creds.Credential) { c.Form.MaxTokenLife = "" }, CodeTokenUnbounded, true},
		{"signed-in check fails", func(s *cognitoStub, _ *creds.Credential) { s.appRefuses = true }, CodeNotSignedIn, true},
		{"token reflects the password", func(s *cognitoStub, _ *creds.Credential) {
			s.accessToken = "a.b." + testPassword
		}, CodeCredentialReflected, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, stub := cognitoHarness(t, 24*time.Hour)
			cred := cognitoCred(nil)
			tt.setup(stub, &cred)
			sess, err := signIn(h, cred)
			if err == nil || sess != nil {
				t.Fatal("expected the sign-in to fail")
			}
			if err.Code != tt.want {
				t.Fatalf("code %s, want %s", err.Code, tt.want)
			}
			if leaks(err.Error(), cred.Token, stub.accessToken, testRefreshToken) {
				t.Fatal("an error must carry no secret")
			}
			if got := len(stub.revokedTokens()) > 0; got != tt.revoke {
				t.Fatalf("revoked = %v, want %v", got, tt.revoke)
			}
		})
	}
}

func TestCognitoSignOutErrors(t *testing.T) {
	tests := []struct {
		name   string
		fault  string
		status int
		want   string
	}{
		{"revocation turned off", excUnsupportedOp, 0, CodeToolNotConfigured},
		{"unsupported token type", excUnsupportedTokenTyp, 0, CodeToolNotConfigured},
		{"not authorized fails closed", excNotAuthorized, 0, CodeUpstreamError},
		{"server error", "InternalErrorException", http.StatusInternalServerError, CodeUpstreamError},
		{"unknown exception", "SomethingElseException", 0, CodeUpstreamError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, stub := cognitoHarness(t, 24*time.Hour)
			cred := cognitoCred(nil)
			sess, err := signIn(h, cred)
			if err != nil {
				t.Fatal(err)
			}
			stub.revokeFault, stub.revokeStatus = tt.fault, tt.status
			got := h.signer.SignOut(context.Background(), cred, sess)
			if tt.want == "" {
				if got != nil {
					t.Fatalf("unexpected error %v", got)
				}
				return
			}
			if got == nil || got.Code != tt.want {
				t.Fatalf("got %v, want %s", got, tt.want)
			}
		})
	}
}

func TestCognitoWithoutRefreshTokenSignsOutWithNothingToRevoke(t *testing.T) {
	h, stub := cognitoHarness(t, 24*time.Hour)
	stub.noRefreshToken = true
	cred := cognitoCred(nil)
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.signer.SignOut(context.Background(), cred, sess); err != nil {
		t.Fatal(err)
	}
	if len(stub.revokedTokens()) != 0 {
		t.Fatal("there is no refresh token to revoke")
	}
}

func TestCognitoTokenWithinClockSkewOfMaxTokenLifeIsAccepted(t *testing.T) {
	h, _ := cognitoHarness(t, 24*time.Hour+time.Minute)
	if _, err := signIn(h, cognitoCred(nil)); err != nil {
		t.Fatalf("a token a minute past max_token_life is clock skew, got %v", err)
	}
	h, _ = cognitoHarness(t, 24*time.Hour+10*time.Minute)
	if _, err := signIn(h, cognitoCred(nil)); err == nil || err.Code != CodeTokenUnbounded {
		t.Fatalf("a token ten minutes past max_token_life must be refused, got %v", err)
	}
}

func TestCognitoSignInLogsNoSecret(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h, stub := cognitoHarness(t, 24*time.Hour)
	cred := cognitoCred(nil)
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.signer.SignOut(context.Background(), cred, sess); err != nil {
		t.Fatal(err)
	}
	if leaks(buf.String(), cred.Token, stub.accessToken, testRefreshToken, stub.srp.B.Text(16)) {
		t.Fatal("a log line carries a secret")
	}
}

func TestCognitoFailedSignInsLogNoSecret(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, setup := range []func(*cognitoStub, *creds.Credential){
		func(_ *cognitoStub, c *creds.Credential) { c.Token = "another-password-0123" },
		func(s *cognitoStub, _ *creds.Credential) {
			s.initiateFault, s.initiateMessage = excNotAuthorized, "Unable to verify secret hash"
		},
		func(s *cognitoStub, _ *creds.Credential) { s.appRefuses = true },
		func(_ *cognitoStub, c *creds.Credential) { c.Form.MaxTokenLife = "" },
	} {
		h, stub := cognitoHarness(t, 24*time.Hour)
		cred := cognitoCred(nil)
		setup(stub, &cred)
		if _, err := signIn(h, cred); err == nil {
			t.Fatal("expected the sign-in to fail")
		}
		if leaks(buf.String(), testPassword, "another-password-0123", stub.accessToken, testRefreshToken) {
			t.Fatal("a log line carries a secret")
		}
	}
}

func TestExpiresInNeedsAJWT(t *testing.T) {
	h := newHarness(t, nil)
	const opaque = "opaque-session-token-0123456789"
	h.servers[appHost].Config.Handler = mux(map[string]http.HandlerFunc{
		"/api/login": jsonLogin(opaque), "/api/me": bearerCheck(opaque), "/api/logout": func(http.ResponseWriter, *http.Request) {},
	})
	cred := tokenCred(func(r *creds.FormRecipe) {
		r.TokenStorageExtra = []creds.StoredValue{{Storage: "local", Key: "app.ttl", Value: "${expires_in}"}}
	})
	if _, err := signIn(h, cred); err == nil || err.Code != CodeTokenUnbounded {
		t.Fatalf("expires_in without a JWT must be refused, got %v", err)
	}
	cred.Form.TokenStorageExtra[0].Value = "${signed_in_at_ms}"
	sess, err := signIn(h, cred)
	if err != nil {
		t.Fatalf("signed_in_at_ms needs no JWT: %v", err)
	}
	if !sess.SignedInAt.Equal(h.now) || sess.TokenExpiresIn() != 0 {
		t.Fatalf("signed in at %v, expires in %v", sess.SignedInAt, sess.TokenExpiresIn())
	}
}

func leaks(text string, secrets ...string) bool {
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// test_connection signs in through Cognito and revokes; a sign-out the client cannot do is
// reported, with its cause in the log only.
func TestCognitoTestConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  string
		wantOK bool
	}{{"revoked", "", true}, {"revocation turned off", excUnsupportedOp, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h, stub := cognitoHarness(t, 24*time.Hour)
			stub.revokeFault = tc.fault
			h.signer.now = time.Now
			table, err := NewTable(h.signer, &fakeSource{m: map[string]creds.Credential{"webapp": cognitoCred(nil)}}, filepath.Join(t.TempDir(), "web-sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { table.Shutdown(5 * time.Second) })
			_, terr := table.Test(context.Background(), "webapp", time.Now().Add(10*time.Second))
			if tc.wantOK != (terr == nil) {
				t.Fatalf("got %v", terr)
			}
			if !tc.wantOK && terr.Code != CodeUpstreamError {
				t.Fatalf("a failed sign-out is upstream_error at the table, got %s", terr.Code)
			}
			if got := stub.revokedTokens(); len(got) != 1 {
				t.Fatalf("expected one revocation, got %d", len(got))
			}
		})
	}
}
