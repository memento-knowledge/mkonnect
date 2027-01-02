package auth

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

func testKey(t *testing.T) *mldsa65.PrivateKey {
	t.Helper()
	priv, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func testStore(t *testing.T) *KeyStore {
	t.Helper()
	return NewKeyStore(filepath.Join(t.TempDir(), "keys", "key"))
}

// wantFiles checks which keys the two files hold (nil: no file), and that nothing else, such as a
// temporary file with key material, is left in the directory.
func wantFiles(t *testing.T, ks *KeyStore, current, candidate *mldsa65.PrivateKey) {
	t.Helper()
	count := 0
	for _, f := range []struct {
		path string
		want *mldsa65.PrivateKey
	}{{ks.path, current}, {ks.CandidatePath(), candidate}} {
		got, err := os.ReadFile(f.path)
		if f.want == nil {
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s exists (err %v), want none", f.path, err)
			}
			continue
		}
		count++
		if err != nil || !bytes.Equal(got, packPrivateKey(f.want)) {
			t.Errorf("%s does not hold the expected key (err %v)", f.path, err)
			continue
		}
		if info, _ := os.Stat(f.path); info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %04o, want 0600", f.path, info.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(ks.path))
	if len(entries) != count {
		t.Errorf("the key directory holds %d files, want %d: %v", len(entries), count, entries)
	}
}

func TestNewKeySignaturesAreBoundToTheirPurpose(t *testing.T) {
	current, candidate := testKey(t), testKey(t)
	challenge, id := randomChallenge(), "connector-1"
	msg := append(append(challenge[:len(challenge):len(challenge)], id...), PublicKey(candidate)...)
	proof := SignNewKeyProof(candidate, challenge, id)
	rotation := SignRotation(current, candidate, challenge, id)
	pub := func(k *mldsa65.PrivateKey) *mldsa65.PublicKey { return k.Public().(*mldsa65.PublicKey) }

	if len(PublicKey(candidate)) != 1952 {
		t.Errorf("public key is %d bytes, want 1952", len(PublicKey(candidate)))
	}
	for _, tt := range []struct {
		name string
		key  *mldsa65.PrivateKey
		ctx  string
		sig  []byte
		want bool
	}{
		{"proof by the candidate", candidate, "memento-bridge-new-key-proof-v1", proof, true},
		{"rotation by the current key", current, "memento-bridge-rotation-v1", rotation, true},
		{"proof as rotation", candidate, "memento-bridge-rotation-v1", proof, false},
		{"proof as login", candidate, "", proof, false},
		{"rotation as proof", current, "memento-bridge-new-key-proof-v1", rotation, false},
		{"rotation as login", current, "", rotation, false},
	} {
		if got := mldsa65.Verify(pub(tt.key), msg, []byte(tt.ctx), tt.sig); got != tt.want {
			t.Errorf("%s: verified = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCreateCandidateLeavesTheCurrentKeyAlone(t *testing.T) {
	ks, current := testStore(t), testKey(t)
	if _, found, err := ks.LoadCandidate(); found || err != nil {
		t.Fatalf("LoadCandidate without a file = %v, %v", found, err)
	}
	if err := ks.Save(current); err != nil {
		t.Fatal(err)
	}
	cand, err := ks.CreateCandidate()
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, ks, current, cand)
}

func TestCreateCandidateConcurrentlyYieldsOneKey(t *testing.T) {
	ks := testStore(t)
	const n = 8
	keys, errs := make([]*mldsa65.PrivateKey, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { keys[i], errs[i] = ks.CreateCandidate() })
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || !sameKey(keys[i], keys[0]) {
			t.Fatalf("creator %d got another key or an error: %v", i, errs[i])
		}
	}
	wantFiles(t, ks, nil, keys[0])
}

func TestCreateCandidateWithoutHardLinks(t *testing.T) {
	old := link
	defer func() { link = old }()
	link = func(from, to string) error {
		return &os.LinkError{Op: "link", Old: from, New: to, Err: syscall.EPERM}
	}
	ks := testStore(t)
	first, err := ks.CreateCandidate()
	if err != nil {
		t.Fatal(err)
	}
	second, err := ks.CreateCandidate()
	if err != nil || !sameKey(first, second) {
		t.Fatalf("the second creator did not get the first one's key: %v", err)
	}
	wantFiles(t, ks, nil, first)
}

// Two processes can both publish when there are no hard links. Whichever key the gateway accepts must
// still become the current key.
func TestCreateCandidateConcurrentlyWithoutHardLinks(t *testing.T) {
	old := link
	defer func() { link = old }()
	link = func(from, to string) error {
		return &os.LinkError{Op: "link", Old: from, New: to, Err: syscall.EPERM}
	}
	for range 20 {
		ks := testStore(t)
		keys, errs := make([]*mldsa65.PrivateKey, 4), make([]error, 4)
		var wg sync.WaitGroup
		for i := range keys {
			wg.Go(func() { keys[i], errs[i] = ks.CreateCandidate() })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if err := ks.PromoteCandidate(keys[0]); err != nil {
			t.Fatal(err)
		}
		if got, found, err := ks.Load(); err != nil || !found || !sameKey(got, keys[0]) {
			t.Fatalf("the accepted key is not the current key: %v", err)
		}
	}
}

func TestDamagedCandidateIsReplaced(t *testing.T) {
	corrupt := packPrivateKey(testKey(t))
	corrupt[70] ^= 0xff // in the hash of the public key
	for name, content := range map[string][]byte{
		"empty": {}, "half a key": corrupt[:1000], "zeros": make([]byte, mldsa65.PrivateKeySize), "a flipped byte": corrupt,
	} {
		t.Run(name, func(t *testing.T) {
			ks, current := testStore(t), testKey(t)
			if err := ks.Save(current); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ks.CandidatePath(), content, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, found, err := ks.LoadCandidate(); found || !errors.Is(err, ErrDamagedCandidate) {
				t.Fatalf("LoadCandidate = %v, %v; want ErrDamagedCandidate", found, err)
			}
			cand, err := ks.ReplaceDamagedCandidate()
			if err != nil {
				t.Fatal(err)
			}
			wantFiles(t, ks, current, cand)
		})
	}
}

// Another process may have replaced the damaged file already; its key must survive.
func TestReplaceDamagedCandidateKeepsAGoodOne(t *testing.T) {
	ks := testStore(t)
	good, err := ks.CreateCandidate()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ks.ReplaceDamagedCandidate()
	if err != nil || !sameKey(got, good) {
		t.Fatalf("a good candidate was replaced: %v", err)
	}
	wantFiles(t, ks, nil, good)
}

// A candidate other users can read may be one the gateway already accepted, so it is refused but not
// reported as damaged, which would have it replaced.
func TestUnsafeCandidateIsNotDamaged(t *testing.T) {
	ks := testStore(t)
	if _, err := ks.CreateCandidate(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ks.CandidatePath(), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ks.LoadCandidate(); !errors.Is(err, ErrUnsafeKeyPermissions) || errors.Is(err, ErrDamagedCandidate) {
		t.Errorf("err = %v, want ErrUnsafeKeyPermissions only", err)
	}
}

func TestPromoteCandidate(t *testing.T) {
	accepted, other := testKey(t), testKey(t)
	for _, tt := range []struct {
		name               string
		current, candidate *mldsa65.PrivateKey
		wantCandidate      *mldsa65.PrivateKey
	}{
		{"rotation", other, accepted, nil},
		{"registration", nil, accepted, nil},
		{"already promoted by another process", accepted, nil, nil},
		{"already promoted, and a later candidate exists", accepted, other, other},
		{"the candidate file is gone", other, nil, nil},
		{"the candidate file was replaced", nil, other, other},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ks := testStore(t)
			if tt.candidate != nil { // Save creates the directory; use it for both files.
				if err := NewKeyStore(ks.CandidatePath()).Save(tt.candidate); err != nil {
					t.Fatal(err)
				}
			}
			if tt.current != nil {
				if err := ks.Save(tt.current); err != nil {
					t.Fatal(err)
				}
			}
			if err := ks.PromoteCandidate(accepted); err != nil {
				t.Fatal(err)
			}
			wantFiles(t, ks, accepted, tt.wantCandidate)
		})
	}
}

func TestRemoveCandidateOnlyRemovesTheGivenKey(t *testing.T) {
	ks := testStore(t)
	cand, err := ks.CreateCandidate()
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.RemoveCandidate(testKey(t)); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, ks, nil, cand)
	for range 2 { // the second call finds nothing, which is fine
		if err := ks.RemoveCandidate(cand); err != nil {
			t.Fatal(err)
		}
	}
	wantFiles(t, ks, nil, nil)
}
