// internal/creds/encoding.go
package creds

import (
	"encoding/base64"
	"net/url"
)

// EncodedForms returns the URL-encoded and base64-encoded forms of a secret that an
// upstream could reflect, excluding forms equal to the secret itself. Callers that look
// for a reflected secret check the secret and each of these forms.
func EncodedForms(secret string) []string {
	var out []string
	for _, encoded := range []string{
		url.QueryEscape(secret),
		url.PathEscape(secret),
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.RawStdEncoding.EncodeToString([]byte(secret)),
		base64.URLEncoding.EncodeToString([]byte(secret)),
		base64.RawURLEncoding.EncodeToString([]byte(secret)),
	} {
		if encoded != secret {
			out = append(out, encoded)
		}
	}
	return out
}
