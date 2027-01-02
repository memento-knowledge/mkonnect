package gateway

import (
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/version"
)

var updateVector = flag.Bool("update", false, "rewrite the HELLO test vector")

const vectorFile = "testdata/connector_key_hello.json"

// helloVector fixes the bytes of the key handshake, so that another implementation of the protocol
// can be checked against the same file. Byte strings are base64. Keys are derived from 32-byte
// ML-DSA-65 seeds and signing is deterministic, so every field is reproducible.
type helloVector struct {
	Comment           string          `json:"comment"`
	CurrentSeed       []byte          `json:"current_seed"`
	CandidateSeed     []byte          `json:"candidate_seed"`
	Challenge         proto.Nonce     `json:"challenge"`
	ConnectorID       string          `json:"connector_id"`
	RegistrationToken string          `json:"registration_token"`
	CurrentPublicKey  []byte          `json:"current_public_key"`
	RotationHello     json.RawMessage `json:"rotation_hello"`
	RegistrationHello json.RawMessage `json:"registration_hello"`
}

func seededKey(t *testing.T, seed []byte) *mldsa65.PrivateKey {
	t.Helper()
	if len(seed) != mldsa65.SeedSize {
		t.Fatalf("seed is %d bytes, want %d", len(seed), mldsa65.SeedSize)
	}
	_, priv := mldsa65.NewKeyFromSeed((*[mldsa65.SeedSize]byte)(seed))
	return priv
}

func TestHelloVector(t *testing.T) {
	old := version.Version
	version.Version = "test-vector"
	defer func() { version.Version = old }()

	var v helloVector
	if *updateVector {
		v = helloVector{
			Comment:           "Connector-made keys: the HELLO for fixed inputs. Keys are ML-DSA-65 from the seeds; signing is deterministic.",
			CurrentSeed:       make([]byte, mldsa65.SeedSize),
			CandidateSeed:     make([]byte, mldsa65.SeedSize),
			ConnectorID:       "00000000-0000-4000-8000-000000000001",
			RegistrationToken: "example-registration-token",
		}
		for i := range mldsa65.SeedSize {
			v.CurrentSeed[i], v.CandidateSeed[i], v.Challenge[i] = byte(i), byte(0x40+i), byte(0x80+i)
		}
	} else {
		data, err := os.ReadFile(vectorFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
	}

	current, candidate := seededKey(t, v.CurrentSeed), seededKey(t, v.CandidateSeed)
	c := &Client{cfg: Config{ConnectorID: v.ConnectorID, ProtocolVersion: "v1", RegistrationToken: v.RegistrationToken}}
	marshal := func(k keyPair) json.RawMessage {
		b, err := json.Marshal(c.buildHello(k, loginOffer, v.Challenge))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	rotation, registration := marshal(keyPair{current: current, candidate: candidate}), marshal(keyPair{candidate: candidate})

	if *updateVector {
		v.CurrentPublicKey, v.RotationHello, v.RegistrationHello = auth.PublicKey(current), rotation, registration
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorFile, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !reflect.DeepEqual(v.CurrentPublicKey, auth.PublicKey(current)) {
		t.Error("current_public_key differs")
	}
	for name, pair := range map[string][2]json.RawMessage{
		"rotation_hello": {rotation, v.RotationHello}, "registration_hello": {registration, v.RegistrationHello},
	} {
		var got, want map[string]any
		if json.Unmarshal(pair[0], &got) != nil || json.Unmarshal(pair[1], &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s differs from %s", name, vectorFile)
		}
	}
}
