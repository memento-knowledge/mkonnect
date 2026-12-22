package websignin

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"
)

// The known answer below was computed with an independent reference implementation of
// Cognito's SRP variant, from invented inputs and a simulated server.
const (
	katPoolName = "Example1"
	katUserID   = "3f0c1a52-1111-4222-8333-944455556666"
	katPassword = "correct horse battery"
	katSalt     = "7b2f9e0c4d1a"
	katA        = "23df1c17eaa36cfdbeff857cda3a87bae3cb8829311966fc96d94fcea29d537294644587a9697033562cd2ba65e32506167a05deedbdd2cc32b56c246448f92b18d745c00fbb1e1190304304711e9a19fbcc4ccd2f91d9114651e927d786d75dbf5c1861fda93fff7c3977be79da117d8ea206850416637cb20ea04b69ac6e02df2f538bdc1c74076193de4623d245b066f2ad4a12009774ee8aa8ebf0d6774e02ae300ce4eed203e9f66075758c43cea6fcb0f8cfbbd68cb114806e559f53ae264a9edeb2521f3c2018a4a593b37c68b75fbdf1f9c5fa2cc5a040f7b076c634e2b0fe5632ae1bc2e411c42324871cfbac2516c1dea6ecbc0b4c07b5c718a59e302e0b8710cc80ecb77a5d1ff5371104eb2e92df2cc1a9245abba1e8908da8ceb30471698baa53f9ed12a90439c12f5bdc61cdb6e8b08f06c110dcbc26e8bed8590caf27336d5b604a2b5008131509f55efafb23c5092deb54ca9eb12f3a1d13a6334cfee04f06820be7731aaa7a9855d1bf392d2f528ad2f3a30b8746233703"
	katB        = "682030532e617e159daa143b73205ed0103193d9f0d4d373ca9e967886a337b56315956c4ec5234bc2a59837533c46143e9fdd459f6664a892462f78eb961635e4821a9f61a02cbb66f97723b378e3daacd3eb5be56344d3a9dbae00664708e6e459e47d36e03022bc3e78e63422e2a2b9772fb4410c7ce4ac00060afba7a0953829bcd8486799680a650329b35df70a21907d8a2224c1a3bb65558b693277612186bb636048dc51c5d5f0ac3e6e714238265795ab604ea0bd1e15a8c4d5fc442ab3d7494504521df5162152b0314365603550cc9b91e1b242e57fd5de1e20332091adf1a20897f8450f65ddf943fa36e4fb8f03c8e8f95a7d2992c893aa1e42c09d84b1fa4755e3e709ba6f9916d0df973b3662276321c75666aa9b2c901ae4d13e977f74625584ab69a1d6c7ac150a462ecc6073f64ba0a56e35de37768ac2487960278048018f1d9c9e781f15932e985c764134cafdb3fcab914f4c853334d13c853b13b4625ce2431830711f1fa4586c35a20c026aa3c990af591b0368c2"
	katBlock    = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4v"
	katK        = "538282c4354742d7cbbde2359fcf67f9f5b3a6b08791e5011b43b8a5b66d9ee6"
	katSig      = "NzznZ2cmM9AA3UKsoqs/phc/HefcwHhU1GfGdA5IS+Q="
)

var katTime = time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)

func katClient(t *testing.T) *srpClient {
	t.Helper()
	a, _ := new(big.Int).SetString(strings.Repeat("a1", 64), 16)
	c, err := srpClientFrom(a)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSRPKnownAnswer(t *testing.T) {
	if got := srpK.Text(16); got != katK {
		t.Fatalf("k = %s, want %s", got, katK)
	}
	c := katClient(t)
	if c.srpAHex() != katA {
		t.Fatalf("A differs from the known answer")
	}
	claim, err := c.passwordClaim(srpChallenge{UserID: katUserID, SaltHex: katSalt, BHex: katB, SecretBlock: katBlock}, katPoolName, katPassword, katTime)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"TIMESTAMP":                   "Tue Jan 2 03:04:05 UTC 2024",
		"USERNAME":                    katUserID,
		"PASSWORD_CLAIM_SECRET_BLOCK": katBlock,
		"PASSWORD_CLAIM_SIGNATURE":    katSig,
	}
	for k, v := range want {
		if claim[k] != v {
			t.Fatalf("%s = %q, want %q", k, claim[k], v)
		}
	}
}

func TestSRPTimestampIsUTCWithUnpaddedDay(t *testing.T) {
	local := time.FixedZone("X", 5*3600)
	c := katClient(t)
	claim, err := c.passwordClaim(srpChallenge{UserID: katUserID, SaltHex: katSalt, BHex: katB, SecretBlock: katBlock},
		katPoolName, katPassword, time.Date(2024, time.March, 9, 1, 2, 3, 0, local))
	if err != nil {
		t.Fatal(err)
	}
	if got := claim["TIMESTAMP"]; got != "Fri Mar 8 20:02:03 UTC 2024" {
		t.Fatalf("timestamp %q", got)
	}
}

func TestSRPClientAgreesWithSimulatedServer(t *testing.T) {
	for i := 0; i < 5; i++ {
		srv := newSRPServer(t, "Pool"+string(rune('A'+i)), "user-"+string(rune('a'+i)), "pw-"+strings.Repeat("x", i+10))
		c, err := newSRPClient(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ch := srv.challenge(c.srpAHex())
		claim, err := c.passwordClaim(ch, srv.poolName, srv.password, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !srv.verify(claim) {
			t.Fatalf("round %d: the simulated server refused the claim", i)
		}
		wrong, _ := c.passwordClaim(ch, srv.poolName, srv.password+"!", time.Now())
		if srv.verify(wrong) {
			t.Fatal("a wrong password must not verify")
		}
	}
}

func TestSRPRefusesMalformedChallenges(t *testing.T) {
	c := katClient(t)
	good := srpChallenge{UserID: katUserID, SaltHex: katSalt, BHex: katB, SecretBlock: katBlock}
	tests := map[string]func(ch *srpChallenge){
		"no user id":        func(ch *srpChallenge) { ch.UserID = "" },
		"long user id":      func(ch *srpChallenge) { ch.UserID = strings.Repeat("u", maxSRPUserID+1) },
		"no salt":           func(ch *srpChallenge) { ch.SaltHex = "" },
		"salt not hex":      func(ch *srpChallenge) { ch.SaltHex = "zz" },
		"long salt":         func(ch *srpChallenge) { ch.SaltHex = strings.Repeat("a", maxSRPSaltHex+1) },
		"B not hex":         func(ch *srpChallenge) { ch.BHex = "xyz" },
		"B zero":            func(ch *srpChallenge) { ch.BHex = "0" },
		"B negative":        func(ch *srpChallenge) { ch.BHex = "-5" },
		"B with a sign":     func(ch *srpChallenge) { ch.BHex = "-" + katB },
		"B with plus":       func(ch *srpChallenge) { ch.BHex = "+" + katB },
		"salt negative":     func(ch *srpChallenge) { ch.SaltHex = "-7b" },
		"B equal to N":      func(ch *srpChallenge) { ch.BHex = srpNHex },
		"long B":            func(ch *srpChallenge) { ch.BHex = strings.Repeat("a", maxSRPBHex+1) },
		"block not base64":  func(ch *srpChallenge) { ch.SecretBlock = "***" },
		"no block":          func(ch *srpChallenge) { ch.SecretBlock = "" },
		"long secret block": func(ch *srpChallenge) { ch.SecretBlock = strings.Repeat("A", maxSRPSecretBlock+4) },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			ch := good
			mutate(&ch)
			if _, err := c.passwordClaim(ch, katPoolName, katPassword, katTime); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestPadHex(t *testing.T) {
	for in, want := range map[string]string{"1": "01", "7f": "7f", "80": "0080", "abc": "0abc", "F0": "00F0"} {
		if got := padHexString(in); got != want {
			t.Fatalf("padHexString(%q) = %q, want %q", in, got, want)
		}
	}
}

// srpServer is the server side of Cognito's SRP, for tests: it holds the verifier of one
// user and checks a PASSWORD_VERIFIER claim.
type srpServer struct {
	t        *testing.T
	poolName string
	userID   string
	password string
	salt     string
	block    []byte
	v, b, B  *big.Int
	A        *big.Int
}

func newSRPServer(t *testing.T, poolName, userID, password string) *srpServer {
	t.Helper()
	salt := make([]byte, 16)
	rand.Read(salt)
	block := make([]byte, 64)
	rand.Read(block)
	s := &srpServer{t: t, poolName: poolName, userID: userID, password: password, salt: hex.EncodeToString(salt), block: block}
	userHash := sha256.Sum256([]byte(poolName + userID + ":" + password))
	x := new(big.Int).SetBytes(hashHex(padHexString(s.salt) + hex.EncodeToString(userHash[:])))
	s.v = new(big.Int).Exp(srpG, x, srpN)
	return s
}

// challenge answers InitiateAuth for the client's A.
func (s *srpServer) challenge(aHex string) srpChallenge {
	s.A, _ = new(big.Int).SetString(aHex, 16)
	buf := make([]byte, 64)
	rand.Read(buf)
	s.b = new(big.Int).SetBytes(buf)
	s.B = new(big.Int).Add(new(big.Int).Mul(srpK, s.v), new(big.Int).Exp(srpG, s.b, srpN))
	s.B.Mod(s.B, srpN)
	return srpChallenge{UserID: s.userID, SaltHex: s.salt, BHex: s.B.Text(16), SecretBlock: base64.StdEncoding.EncodeToString(s.block)}
}

// verify checks a claim: S = (A·v^u)^b mod N must give the same signature.
func (s *srpServer) verify(claim map[string]string) bool {
	if claim == nil || claim["USERNAME"] != s.userID || claim["PASSWORD_CLAIM_SECRET_BLOCK"] != base64.StdEncoding.EncodeToString(s.block) {
		return false
	}
	u := new(big.Int).SetBytes(hashHex(padHex(s.A) + padHex(s.B)))
	S := new(big.Int).Exp(new(big.Int).Mul(s.A, new(big.Int).Exp(s.v, u, srpN)), s.b, srpN)
	key, err := hkdf.Key(sha256.New, hexBytes(padHex(S)), hexBytes(padHex(u)), srpInfo, srpKeyBytes)
	if err != nil {
		s.t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(s.poolName + s.userID))
	mac.Write(s.block)
	mac.Write([]byte(claim["TIMESTAMP"]))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(claim["PASSWORD_CLAIM_SIGNATURE"]))
}
