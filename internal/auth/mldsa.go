package auth

// Key generation, signing and key (de)serialization helpers for ML-DSA-65.

import (
	"bytes"
	"crypto/rand"
	"fmt"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// Sign signs challenge||connectorID using the ML-DSA-65 private key.
// The message is challenge (32 bytes) concatenated with the connectorID string.
// It returns the signature bytes.
func Sign(priv *mldsa65.PrivateKey, challenge [32]byte, connectorID string) []byte {
	if priv == nil {
		panic("auth.Sign: nil private key")
	}
	msg := make([]byte, 32+len(connectorID))
	copy(msg[:32], challenge[:])
	copy(msg[32:], connectorID)

	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(priv, msg, nil, false, sig); err != nil {
		// SignTo only fails if sig buffer is wrong size; panic is appropriate here.
		panic(fmt.Sprintf("auth.Sign: unexpected SignTo error: %v", err))
	}
	return sig
}

// The context strings keep the two signatures of a key change apart from each other and from the
// login signature, which uses an empty context: none can be presented as another.
const (
	newKeyProofContext = "memento-bridge-new-key-proof-v1"
	rotationContext    = "memento-bridge-rotation-v1"
)

// GenerateKey makes a new private key.
func GenerateKey() (*mldsa65.PrivateKey, error) {
	_, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	return priv, nil
}

// PublicKey returns the packed public key that belongs to priv.
func PublicKey(priv *mldsa65.PrivateKey) []byte {
	return priv.Public().(*mldsa65.PublicKey).Bytes()
}

// SignNewKeyProof signs challenge||connectorID||(public key of candidate) with the candidate key
// itself, which proves to the gateway that the connector holds the new private key.
func SignNewKeyProof(candidate *mldsa65.PrivateKey, challenge [32]byte, connectorID string) []byte {
	return signNewKey(candidate, newKeyProofContext, challenge, connectorID, PublicKey(candidate))
}

// SignRotation signs the same bytes with the current key, which authorizes the change to the
// candidate: without it, whoever can alter the HELLO could name a key of their own.
func SignRotation(current, candidate *mldsa65.PrivateKey, challenge [32]byte, connectorID string) []byte {
	return signNewKey(current, rotationContext, challenge, connectorID, PublicKey(candidate))
}

func signNewKey(signer *mldsa65.PrivateKey, context string, challenge [32]byte, connectorID string, newPublicKey []byte) []byte {
	msg := bytes.Join([][]byte{challenge[:], []byte(connectorID), newPublicKey}, nil)
	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(signer, msg, []byte(context), false, sig); err != nil {
		// SignTo only fails on a wrong buffer size or an over-long context, both fixed here.
		panic(fmt.Sprintf("auth.signNewKey: unexpected SignTo error: %v", err))
	}
	return sig
}

// packPrivateKey serializes a private key.
func packPrivateKey(priv *mldsa65.PrivateKey) []byte {
	var buf [mldsa65.PrivateKeySize]byte
	priv.Pack(&buf)
	return buf[:]
}

// sameKey reports whether two private keys are the same, or both absent.
func sameKey(a, b *mldsa65.PrivateKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bytes.Equal(packPrivateKey(a), packPrivateKey(b))
}

// UnmarshalPrivateKey deserializes a packed ML-DSA-65 private key from bytes.
func UnmarshalPrivateKey(data []byte) (*mldsa65.PrivateKey, error) {
	if len(data) != mldsa65.PrivateKeySize {
		return nil, fmt.Errorf("invalid private key size: got %d, want %d", len(data), mldsa65.PrivateKeySize)
	}
	var buf [mldsa65.PrivateKeySize]byte
	copy(buf[:], data)
	var priv mldsa65.PrivateKey
	priv.Unpack(&buf)
	return &priv, nil
}
