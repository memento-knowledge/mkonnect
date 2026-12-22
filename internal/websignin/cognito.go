package websignin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// Amazon Cognito's JSON API, as the connector uses it.
const (
	cognitoContentType  = "application/x-amz-json-1.1"
	cognitoTargetPrefix = "AWSCognitoIdentityProviderService."
	cognitoErrorHeader  = "X-Amzn-Errortype"
	cognitoHostPattern  = "cognito-idp.%s.amazonaws.com"
	cognitoAuthFlowSRP  = "USER_SRP_AUTH"
	challengePassword   = "PASSWORD_VERIFIER"
)

// Cognito exception types the sign-in tells apart. Any other is an upstream error.
const (
	excNotAuthorized       = "NotAuthorizedException"
	excUserNotFound        = "UserNotFoundException"
	excPasswordReset       = "PasswordResetRequiredException"
	excUserNotConfirmed    = "UserNotConfirmedException"
	excInvalidParameter    = "InvalidParameterException"
	excResourceNotFound    = "ResourceNotFoundException"
	excInvalidPoolConfig   = "InvalidUserPoolConfigurationException"
	excUnsupportedOp       = "UnsupportedOperationException"
	excUnsupportedTokenTyp = "UnsupportedTokenTypeException"
)

// Challenges that ask for a second factor; any other challenge but the password verifier
// means the account cannot be signed in to as it is.
var secondFactorChallenges = map[string]bool{
	"SMS_MFA": true, "SOFTWARE_TOKEN_MFA": true, "EMAIL_OTP": true, "SELECT_MFA_TYPE": true, "MFA_SETUP": true,
}

// cognitoFault is a Cognito error answer. Its message is read only to tell a client secret
// apart; it is never logged or returned.
type cognitoFault struct {
	kind    string
	message string
}

type cognitoAuthResult struct {
	AccessToken  string `json:"AccessToken"`
	RefreshToken string `json:"RefreshToken"`
}

type cognitoAuthAnswer struct {
	ChallengeName        string             `json:"ChallengeName"`
	ChallengeParameters  map[string]string  `json:"ChallengeParameters"`
	AuthenticationResult *cognitoAuthResult `json:"AuthenticationResult"`
}

// cognitoSignIn signs in with SRP and returns the access token as a token session. The
// refresh token stays in the session, only to sign out.
func (r *run) cognitoSignIn(ctx context.Context, maxSession time.Duration) (*Session, *Error) {
	signedInAt := r.now()
	result, err := r.cognitoAuthenticate(ctx)
	if err != nil {
		return nil, err
	}
	sess := &Session{Kind: creds.SessionKindToken, Token: result.AccessToken, SignedInAt: signedInAt, refreshToken: result.RefreshToken}
	if err := r.validateSession(ctx, sess, nil, maxSession); err != nil {
		r.signOutAfterFailure(sess)
		return nil, err
	}
	return sess, nil
}

// cognitoAuthenticate runs InitiateAuth (USER_SRP_AUTH) and answers the password verifier.
func (r *run) cognitoAuthenticate(ctx context.Context) (*cognitoAuthResult, *Error) {
	login := r.recipe.Cognito
	client, err := newSRPClientRandom()
	if err != nil {
		return nil, codeErr(CodeUpstreamError)
	}
	var start cognitoAuthAnswer
	if cerr := r.cognitoCall(ctx, "InitiateAuth", map[string]any{
		"AuthFlow":       cognitoAuthFlowSRP,
		"ClientId":       login.ClientID,
		"AuthParameters": map[string]string{"USERNAME": r.cred.Username, "SRP_A": client.srpAHex()},
	}, &start); cerr != nil {
		return nil, cerr
	}
	if start.ChallengeName != challengePassword {
		return nil, challengeError(start.ChallengeName)
	}
	p := start.ChallengeParameters
	claim, perr := client.passwordClaim(srpChallenge{UserID: p["USER_ID_FOR_SRP"], SaltHex: p["SALT"], BHex: p["SRP_B"], SecretBlock: p["SECRET_BLOCK"]},
		login.PoolName(), r.cred.Token, r.now())
	if perr != nil {
		return nil, codeErr(CodeUpstreamError)
	}
	var answer cognitoAuthAnswer
	if cerr := r.cognitoCall(ctx, "RespondToAuthChallenge", map[string]any{
		"ChallengeName":      challengePassword,
		"ClientId":           login.ClientID,
		"ChallengeResponses": claim,
	}, &answer); cerr != nil {
		return nil, cerr
	}
	if answer.AuthenticationResult == nil {
		return nil, challengeError(answer.ChallengeName)
	}
	if answer.AuthenticationResult.AccessToken == "" {
		return nil, codeErr(CodeTokenNotFound)
	}
	return answer.AuthenticationResult, nil
}

// cognitoSignOut revokes the refresh token, and with it the access tokens issued with it.
// Without a refresh token there is nothing to revoke: the token stays valid until its exp,
// which max_token_life bounds.
func (r *run) cognitoSignOut(ctx context.Context, sess *Session) *Error {
	if sess.refreshToken == "" {
		slog.Warn("web sign-in: no refresh token to revoke; the token stays valid until its expiry")
		return nil
	}
	return r.cognitoCall(ctx, "RevokeToken", map[string]any{"Token": sess.refreshToken, "ClientId": r.recipe.Cognito.ClientID}, nil)
}

// cognitoCall posts one Cognito API call and decodes a 200 answer into out. An error answer
// is mapped to a code by the operation.
func (r *run) cognitoCall(ctx context.Context, op string, in, out any) *Error {
	body, err := json.Marshal(in)
	if err != nil {
		return codeErr(CodeUpstreamError)
	}
	req, _ := http.NewRequest(http.MethodPost, r.origins.loginURL("/").String(), bytes.NewReader(body))
	req.Header.Set("Content-Type", cognitoContentType)
	req.Header.Set("X-Amz-Target", cognitoTargetPrefix+op)
	resp, cerr := r.do(ctx, r.noFollow, req)
	if cerr != nil {
		return cerr
	}
	if resp.status == http.StatusOK {
		if out != nil && json.Unmarshal(resp.body, out) != nil {
			return codeErr(CodeUpstreamError)
		}
		return nil
	}
	if isRetryableStatus(resp.status) || resp.status < 400 {
		return codeErr(CodeUpstreamError)
	}
	fault := parseCognitoFault(resp)
	if op == "RevokeToken" {
		return revokeError(fault)
	}
	return signInFaultError(fault)
}

// parseCognitoFault reads the exception type from __type (after any "prefix#"), or from the
// error-type header.
func parseCognitoFault(resp *response) cognitoFault {
	var answer struct {
		Type     string `json:"__type"`
		Message  string `json:"message"`
		Message2 string `json:"Message"`
	}
	_ = json.Unmarshal(resp.body, &answer)
	kind := answer.Type
	if kind == "" && resp.header != nil {
		kind, _, _ = strings.Cut(resp.header.Get(cognitoErrorHeader), ":")
	}
	if i := strings.LastIndex(kind, "#"); i >= 0 {
		kind = kind[i+1:]
	}
	message := answer.Message
	if message == "" {
		message = answer.Message2
	}
	return cognitoFault{kind: strings.TrimSpace(kind), message: message}
}

// signInFaultError maps an InitiateAuth or RespondToAuthChallenge error to a code.
func signInFaultError(f cognitoFault) *Error {
	switch f.kind {
	case excNotAuthorized:
		if strings.Contains(strings.ToLower(f.message), "secret") {
			// The app client has a client secret, which this sign-in does not support.
			return codeErr(CodeToolNotConfigured)
		}
		return codeErr(CodeCredentialRejected)
	case excUserNotFound, excPasswordReset, excUserNotConfirmed:
		return codeErr(CodeCredentialRejected)
	case excInvalidParameter, excResourceNotFound, excInvalidPoolConfig:
		return codeErr(CodeToolNotConfigured)
	default:
		return codeErr(CodeUpstreamError)
	}
}

// revokeError maps a RevokeToken error to a code.
func revokeError(f cognitoFault) *Error {
	switch f.kind {
	case excUnsupportedOp, excUnsupportedTokenTyp:
		// Token revocation is turned off for the app client.
		return codeErr(CodeToolNotConfigured)
	default:
		// Anything else, NotAuthorizedException included (RevokeToken does not document
		// it), fails closed: the session is kept as not signed out.
		return codeErr(CodeUpstreamError)
	}
}

// challengeError maps a challenge the sign-in cannot answer to a code.
func challengeError(name string) *Error {
	switch {
	case secondFactorChallenges[name]:
		return codeErr(CodeSecondFactorRequired)
	case name == "NEW_PASSWORD_REQUIRED":
		return codeErr(CodeCredentialRejected)
	default:
		return codeErr(CodeNotSignedIn)
	}
}
