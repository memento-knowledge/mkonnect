package websignin

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"strings"
	"time"
)

// Amazon Cognito's SRP-6a parameters: the 3072-bit group of RFC 3526 and g = 2. Cognito
// hashes the hexadecimal forms below, so they are kept as strings.
const (
	srpNHex = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B139B22514A08798E3404DD" +
		"EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3DC2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F" +
		"83655D23DCA3AD961C62F356208552BB9ED529077096966D670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B" +
		"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF6955817183995497CEA956AE515D2261898FA0510" +
		"15728E5A8AAAC42DAD33170D04507A33A85521ABDF1CBA64ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7" +
		"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6BF12FFA06D98A0864D87602733EC86A64521F2B18177B200C" +
		"BBE117577A615D6C770988C0BAD946E208E24FA074E5AB3143DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"
	srpGHex = "2"
	// srpInfo is the HKDF info string Cognito uses for the password key.
	srpInfo = "Caldera Derived Key"
	// srpKeyBytes is the length of the derived password key.
	srpKeyBytes = 16
	// srpSecretBytes is the length of the client's random secret a.
	srpSecretBytes = 128
	// srpTimestampLayout is Cognito's timestamp: English names, day of month not padded.
	srpTimestampLayout = "Mon Jan 2 15:04:05 UTC 2006"
)

// Upper bounds of the challenge values Cognito returns, so a hostile or broken answer cannot
// make the connector do unbounded work.
const (
	maxSRPSaltHex     = 1024
	maxSRPBHex        = 2048
	maxSRPSecretBlock = 8192
	maxSRPUserID      = 256
)

var (
	srpN = mustHexInt(srpNHex)
	srpG = mustHexInt(srpGHex)
	// srpK is k = H(00 ‖ N ‖ 0 ‖ g), hashed over the decoded bytes of the hex strings.
	srpK = new(big.Int).SetBytes(hashHex("00" + srpNHex + "0" + srpGHex))
)

var errSRPChallenge = errors.New("web sign-in: malformed SRP challenge")

// srpChallenge is what Cognito's PASSWORD_VERIFIER challenge carries.
type srpChallenge struct {
	UserID      string // USER_ID_FOR_SRP
	SaltHex     string // SALT
	BHex        string // SRP_B
	SecretBlock string // SECRET_BLOCK, base64
}

// srpClient is one SRP exchange: the random secret a and A = g^a mod N.
type srpClient struct {
	a *big.Int
	A *big.Int
}

// newSRPClient draws a fresh secret from random.
func newSRPClient(random io.Reader) (*srpClient, error) {
	buf := make([]byte, srpSecretBytes)
	if _, err := io.ReadFull(random, buf); err != nil {
		return nil, err
	}
	a := new(big.Int).Mod(new(big.Int).SetBytes(buf), srpN)
	return srpClientFrom(a)
}

// srpClientFrom builds the exchange from a given secret (tests use a fixed one).
func srpClientFrom(a *big.Int) (*srpClient, error) {
	return &srpClient{a: a, A: new(big.Int).Exp(srpG, a, srpN)}, nil
}

// srpAHex is SRP_A as Cognito expects it: lower-case hexadecimal, no padding.
func (c *srpClient) srpAHex() string { return c.A.Text(16) }

// passwordClaim answers the PASSWORD_VERIFIER challenge for poolName (the part of the pool
// id after "_") at time now. The password itself is never sent: only an HMAC keyed by a
// value derived from it.
func (c *srpClient) passwordClaim(ch srpChallenge, poolName, password string, now time.Time) (map[string]string, error) {
	B, block, err := ch.parse()
	if err != nil {
		return nil, err
	}
	u := new(big.Int).SetBytes(hashHex(padHex(c.A) + padHex(B)))
	if u.Sign() == 0 {
		return nil, errSRPChallenge
	}
	userHash := sha256.Sum256([]byte(poolName + ch.UserID + ":" + password))
	x := new(big.Int).SetBytes(hashHex(padHexString(ch.SaltHex) + hex.EncodeToString(userHash[:])))
	S := c.sharedSecret(B, u, x)
	key, err := hkdf.Key(sha256.New, hexBytes(padHex(S)), hexBytes(padHex(u)), srpInfo, srpKeyBytes)
	if err != nil {
		return nil, err
	}
	timestamp := now.UTC().Format(srpTimestampLayout)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(poolName))
	mac.Write([]byte(ch.UserID))
	mac.Write(block)
	mac.Write([]byte(timestamp))
	return map[string]string{
		"TIMESTAMP":                   timestamp,
		"USERNAME":                    ch.UserID,
		"PASSWORD_CLAIM_SECRET_BLOCK": ch.SecretBlock,
		"PASSWORD_CLAIM_SIGNATURE":    base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	}, nil
}

// sharedSecret is S = (B − k·g^x)^(a + u·x) mod N, with the base reduced mod N first.
func (c *srpClient) sharedSecret(B, u, x *big.Int) *big.Int {
	gx := new(big.Int).Exp(srpG, x, srpN)
	base := new(big.Int).Sub(B, new(big.Int).Mul(srpK, gx))
	base.Mod(base, srpN)
	exp := new(big.Int).Add(c.a, new(big.Int).Mul(u, x))
	return new(big.Int).Exp(base, exp, srpN)
}

// parse checks the challenge's values and decodes B and the secret block.
func (ch srpChallenge) parse() (*big.Int, []byte, error) {
	if ch.UserID == "" || len(ch.UserID) > maxSRPUserID ||
		len(ch.SaltHex) == 0 || len(ch.SaltHex) > maxSRPSaltHex ||
		len(ch.BHex) == 0 || len(ch.BHex) > maxSRPBHex ||
		len(ch.SecretBlock) == 0 || len(ch.SecretBlock) > maxSRPSecretBlock {
		return nil, nil, errSRPChallenge
	}
	if !isHexDigits(ch.SaltHex) {
		return nil, nil, errSRPChallenge
	}
	// Hex digits only: SetString would also take a sign, and a negative B has no padded
	// hexadecimal form.
	if !isHexDigits(ch.BHex) {
		return nil, nil, errSRPChallenge
	}
	B, ok := new(big.Int).SetString(ch.BHex, 16)
	if !ok {
		return nil, nil, errSRPChallenge
	}
	if new(big.Int).Mod(B, srpN).Sign() == 0 {
		return nil, nil, errSRPChallenge
	}
	block, err := base64.StdEncoding.DecodeString(ch.SecretBlock)
	if err != nil {
		return nil, nil, errSRPChallenge
	}
	return B, block, nil
}

// padHex is Cognito's padding of a number's hexadecimal form.
func padHex(v *big.Int) string { return padHexString(v.Text(16)) }

// padHexString makes a hex string an even number of digits and, when its first digit has
// the high bit set, prepends "00" so it reads as a positive number.
func padHexString(h string) string {
	if len(h)%2 == 1 {
		return "0" + h
	}
	if h != "" && strings.ContainsRune("89abcdefABCDEF", rune(h[0])) {
		return "00" + h
	}
	return h
}

// hashHex is SHA-256 over the bytes a hex string encodes.
func hashHex(h string) []byte {
	sum := sha256.Sum256(hexBytes(h))
	return sum[:]
}

func hexBytes(h string) []byte {
	b, err := hex.DecodeString(h)
	if err != nil {
		panic("web sign-in: invalid hex in SRP: " + err.Error())
	}
	return b
}

// isHexDigits reports whether h is non-empty and only hexadecimal digits.
func isHexDigits(h string) bool {
	return h != "" && !strings.ContainsFunc(h, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdefABCDEF", r)
	})
}

func mustHexInt(h string) *big.Int {
	v, ok := new(big.Int).SetString(h, 16)
	if !ok {
		panic("web sign-in: invalid SRP constant")
	}
	return v
}

// newSRPClientRandom draws from crypto/rand.
func newSRPClientRandom() (*srpClient, error) { return newSRPClient(rand.Reader) }
