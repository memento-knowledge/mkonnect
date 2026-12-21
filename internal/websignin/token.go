package websignin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// maxJWTExpSeconds is the largest exp read as seconds. A larger value is almost certainly
// milliseconds (or garbage), and is treated as no expiry rather than as a far future.
const maxJWTExpSeconds = 1e11

// jwtExpiry returns the exp claim of a JWT. The signature is not verified: only the
// lifetime matters here, and the application that issued the token is what accepts it.
// ok is false when the value is not a JWT (three base64url segments with a JSON-object
// payload) or has no usable numeric exp.
func jwtExpiry(token string) (time.Time, bool) {
	payload, ok := jwtPayload(token)
	if !ok {
		return time.Time{}, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, false
	}
	exp, ok := claims["exp"].(float64)
	if !ok || math.IsNaN(exp) || math.IsInf(exp, 0) || exp <= 0 || exp > maxJWTExpSeconds {
		return time.Time{}, false
	}
	sec, frac := math.Modf(exp)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}

// jwtPayload returns the decoded payload segment of a three-segment token.
func jwtPayload(token string) ([]byte, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil || !bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		return nil, false
	}
	return payload, true
}

// tokenFromJSON reads the string at a dotted path of a JSON object.
func tokenFromJSON(body []byte, path string) (string, bool) {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return "", false
	}
	for _, part := range strings.Split(path, ".") {
		obj, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		v = obj[part]
	}
	s, ok := v.(string)
	return s, ok && s != ""
}

// containsSecret reports whether value carries the password: as is, in one of the
// encoded forms an upstream could reflect, or inside the percent-decoded, base64-decoded
// or JWT-decoded value. An encoded form of the password is not always a substring of
// the encoding of a larger value (base64 alignment), so decoding is checked too.
func containsSecret(value, password string) bool {
	if password == "" || value == "" {
		return false
	}
	candidates := append([]string{password}, creds.EncodedForms(password)...)
	for _, decoded := range decodedForms(value) {
		for _, c := range candidates {
			if strings.Contains(decoded, c) {
				return true
			}
		}
	}
	return false
}

// decodedForms returns value and every decoding of it that succeeds.
func decodedForms(value string) []string {
	out := []string{value}
	if u, err := url.QueryUnescape(value); err == nil && u != value {
		out = append(out, u)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(value); err == nil {
			out = append(out, string(b))
		}
	}
	for _, seg := range strings.Split(value, ".") {
		if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(seg, "=")); err == nil {
			out = append(out, string(b))
		}
	}
	return out
}
