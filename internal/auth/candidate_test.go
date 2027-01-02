package auth

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
	for _, e := range entries {
		if e.Name() != filepath.Base(ks.path)+".lock" {
			count--
		}
	}
	if count != 0 {
		t.Errorf("unexpected files in the key directory: %v", entries)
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
	cand, err := ks.CreateCandidate(current)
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
		wg.Go(func() { keys[i], errs[i] = ks.CreateCandidate(nil) })
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || !SameKey(keys[i], keys[0]) {
			t.Fatalf("creator %d got another key or an error: %v", i, errs[i])
		}
	}
	wantFiles(t, ks, nil, keys[0])
}

func TestCreateCandidateWithoutHardLinks(t *testing.T) {
	noLinks(t)
	ks := testStore(t)
	first, err := ks.CreateCandidate(nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ks.CreateCandidate(nil)
	if err != nil || !SameKey(first, second) {
		t.Fatalf("the second creator did not get the first one's key: %v", err)
	}
	wantFiles(t, ks, nil, first)
}

// noLinks stands in for a file system without hard links.
func noLinks(t *testing.T) {
	old := link
	t.Cleanup(func() { link = old })
	link = func(from, to string) error {
		return &os.LinkError{Op: "link", Old: from, New: to, Err: syscall.EPERM}
	}
}

// Without hard links, too, every creator must get the one key that is on disk.
func TestCreateCandidateConcurrentlyWithoutHardLinks(t *testing.T) {
	noLinks(t)
	for range 20 {
		ks := testStore(t)
		keys, errs := make([]*mldsa65.PrivateKey, 4), make([]error, 4)
		var wg sync.WaitGroup
		for i := range keys {
			wg.Go(func() { keys[i], errs[i] = ks.CreateCandidate(nil) })
		}
		wg.Wait()
		for i := range keys {
			if errs[i] != nil || !SameKey(keys[i], keys[0]) {
				t.Fatalf("creator %d got another key or an error: %v", i, errs[i])
			}
		}
		wantFiles(t, ks, nil, keys[0])
	}
}

// whileLocked starts op while another process holds the lock, lets that process change the files, and
// returns op's result. op must act on the files as they are after the change.
func whileLocked(t *testing.T, ks *KeyStore, op func() error, change func()) error {
	t.Helper()
	unlock, err := ks.lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		t.Fatalf("the operation did not wait for the lock (%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	change()
	unlock()
	return <-done
}

// put writes key to path, or removes the file for nil, as another process holding the lock would.
func put(t *testing.T, path string, key *mldsa65.PrivateKey) {
	t.Helper()
	if key == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, packPrivateKey(key), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOperationsUseTheStateAfterTheyGetTheLock(t *testing.T) {
	old, accepted, later := testKey(t), testKey(t), testKey(t)
	t.Run("a candidate consumed and followed by another is not promoted", func(t *testing.T) {
		ks := testStore(t)
		put(t, ks.path, old)
		put(t, ks.CandidatePath(), accepted)
		err := whileLocked(t, ks, func() error { return ks.InstallKey(accepted, old) }, func() {
			put(t, ks.path, accepted)
			put(t, ks.CandidatePath(), later)
		})
		if err != nil {
			t.Fatal(err)
		}
		wantFiles(t, ks, accepted, later)
	})
	t.Run("a later current key is not replaced by an earlier one", func(t *testing.T) {
		ks := testStore(t)
		put(t, ks.path, old)
		put(t, ks.CandidatePath(), accepted)
		err := whileLocked(t, ks, func() error { return ks.InstallKey(accepted, old) }, func() {
			put(t, ks.path, later)
			put(t, ks.CandidatePath(), nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		wantFiles(t, ks, later, nil)
	})
	t.Run("a damaged candidate that was repaired is kept", func(t *testing.T) {
		ks := testStore(t)
		put(t, ks.path, old)
		if err := os.WriteFile(ks.CandidatePath(), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		var got *mldsa65.PrivateKey
		err := whileLocked(t, ks, func() (err error) { got, err = ks.CreateCandidate(old); return err }, func() { put(t, ks.CandidatePath(), later) })
		if err != nil || !SameKey(got, later) {
			t.Fatalf("got another key or an error: %v", err)
		}
		wantFiles(t, ks, old, later)
	})
	t.Run("no candidate is made for a registration that another process finished", func(t *testing.T) {
		ks := testStore(t)
		err := whileLocked(t, ks, func() error { _, err := ks.CreateCandidate(nil); return err }, func() { put(t, ks.path, accepted) })
		if !errors.Is(err, ErrKeyChanged) {
			t.Errorf("err = %v, want ErrKeyChanged", err)
		}
		wantFiles(t, ks, accepted, nil)
	})
}

// Another process finishes its registration between the two reads: seeing neither key would send the
// connector back to registering.
func TestLoadKeysSeesAKeyPromotedBetweenItsReads(t *testing.T) {
	ks := testStore(t)
	key, err := ks.CreateCandidate(nil)
	if err != nil {
		t.Fatal(err)
	}
	old := afterCurrentRead
	defer func() { afterCurrentRead = old }()
	afterCurrentRead = func() {
		afterCurrentRead = func() {}
		if err := ks.InstallKey(key, nil); err != nil {
			t.Error(err)
		}
	}
	keys, err := ks.LoadKeys()
	if err != nil || !SameKey(keys.Current, key) || keys.Candidate != nil {
		t.Errorf("LoadKeys missed the promoted key: %v", err)
	}
}

// failSync makes flushing dir fail until the returned function is called.
func failSync(t *testing.T, dir string) (restore func()) {
	old := fsyncDir
	restore = func() { fsyncDir = old }
	t.Cleanup(restore)
	fsyncDir = func(d string) error {
		if d == dir {
			return syscall.EIO
		}
		return old(d)
	}
	return restore
}

func TestCandidateIsReturnedOnlyOnceDurable(t *testing.T) {
	for name, up := range map[string]int{"the key directory": 0, "its parent": 1} {
		t.Run(name, func(t *testing.T) {
			ks := testStore(t)
			dir := filepath.Dir(ks.path)
			if up == 1 {
				dir = filepath.Dir(dir)
			}
			restore := failSync(t, dir)
			for range 2 { // the second call finds the file that the first one could not flush
				if _, err := ks.CreateCandidate(nil); !errors.Is(err, syscall.EIO) {
					t.Fatalf("err = %v, want EIO", err)
				}
			}
			if err := ks.ReadyToOffer(); !errors.Is(err, syscall.EIO) {
				t.Errorf("ReadyToOffer = %v, want EIO", err)
			}
			restore()
			if err := ks.ReadyToOffer(); err != nil {
				t.Error(err)
			}
			if _, err := ks.CreateCandidate(nil); err != nil {
				t.Error(err)
			}
		})
	}
}

// A parent that this user may write but not open cannot be flushed. Nothing may be created in it, and a
// directory that is there already may be one that an interrupted process did not flush, so no key in it
// may be offered either.
func TestParentThatCannotBeOpenedIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	lockParent := func(mode os.FileMode) {
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { lockParent(0o700) })
	ks := NewKeyStore(filepath.Join(parent, "keys", "key"))

	lockParent(0o300)
	if _, err := ks.CreateCandidate(nil); !errors.Is(err, ErrNotDurable) {
		t.Fatalf("CreateCandidate = %v, want ErrNotDurable", err)
	}
	if _, err := os.Stat(filepath.Dir(ks.path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory was created: %v", err)
	}

	// An earlier process made the directory and was stopped before it flushed the parent.
	if err := os.Mkdir(filepath.Dir(ks.path), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, ks.CandidatePath(), testKey(t))
	_, createErr := ks.CreateCandidate(nil)
	for name, err := range map[string]error{"CreateCandidate": createErr, "ReadyToOffer": ks.ReadyToOffer(), "EnsureWritable": ks.EnsureWritable()} {
		if !errors.Is(err, ErrNotDurable) || !strings.Contains(err.Error(), "must be able to read") {
			t.Errorf("%s = %v, want ErrNotDurable with the remedy", name, err)
		}
	}
	lockParent(0o700)
	if err := ks.ReadyToOffer(); err != nil {
		t.Errorf("after the parent can be read: %v", err)
	}
}

// One process made dir/a and was stopped before it flushed dir. Another reaches a through a symbolic
// link, whose own parents are not the ones that hold the key.
func TestSyncFollowsTheRealDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, links := filepath.Join(root, "real"), filepath.Join(root, "links")
	if err := errors.Join(os.MkdirAll(filepath.Join(real, "a"), 0o700), os.Mkdir(links, 0o700),
		os.Symlink(filepath.Join(real, "a"), filepath.Join(links, "keys"))); err != nil {
		t.Fatal(err)
	}
	t.Chdir(links)
	for _, path := range []string{filepath.Join(links, "keys", "b", "key"), filepath.Join("keys", "b", "key"), filepath.Join(links, "keys", "key")} {
		ks := NewKeyStore(path)
		flushed := map[string]bool{}
		old := fsyncDir
		fsyncDir = func(d string) error { flushed[d] = true; return old(d) }
		_, createErr := ks.CreateCandidate(nil)
		clear(flushed)
		readyErr := ks.ReadyToOffer()
		fsyncDir = old
		if err := errors.Join(createErr, readyErr); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{filepath.Join(real, "a"), real, root} {
			if !flushed[d] {
				t.Errorf("KEY_FILE=%s: %s was not flushed", path, d)
			}
		}
		failSync(t, real)
		if err := ks.ReadyToOffer(); !errors.Is(err, syscall.EIO) {
			t.Errorf("KEY_FILE=%s: ReadyToOffer = %v although the real parent cannot be flushed", path, err)
		}
		fsyncDir = old
	}
}

// The shell's $PWD is a link, KEY_FILE starts with "..", and the directory that treating both as text
// would give exists too: the key and every flush must go to the directory the system means.
func TestRelativePathBelowALinkedWorkingDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, links := filepath.Join(root, "data"), filepath.Join(root, "links")
	if err := errors.Join(os.MkdirAll(filepath.Join(data, "a"), 0o700), os.Mkdir(filepath.Join(data, "b"), 0o700),
		os.MkdirAll(filepath.Join(links, "b"), 0o700), os.Symlink(filepath.Join(data, "a"), filepath.Join(links, "keys"))); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(links, "keys"))
	t.Setenv("PWD", filepath.Join(links, "keys"))
	if wd, _ := os.Getwd(); wd != filepath.Join(links, "keys") {
		t.Fatalf("the test does not have a linked working directory: %s", wd)
	}
	for _, path := range []string{filepath.Join("..", "b", "key"), filepath.Join("..", "b") + "/new/key", links + "/keys/../b/key"} {
		ks := NewKeyStore(path)
		if _, err := ks.CreateCandidate(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path + ".next"); err != nil { // as the system resolves the configured path
			t.Errorf("KEY_FILE=%s: the candidate is elsewhere: %v", path, err)
		}
		if entries, _ := os.ReadDir(filepath.Join(links, "b")); len(entries) != 0 {
			t.Errorf("KEY_FILE=%s: files in the wrong directory: %v", path, entries)
		}
		for _, d := range []string{filepath.Join(data, "b"), data} {
			restore := failSync(t, d)
			if err := ks.ReadyToOffer(); !errors.Is(err, syscall.EIO) {
				t.Errorf("KEY_FILE=%s: ReadyToOffer = %v although %s cannot be flushed", path, err, d)
			}
			restore()
		}
	}
}

// The walk ends at a mount, also one from the same file system, because what is above it does not hold
// the key.
func TestSyncStopsAtTheMount(t *testing.T) {
	ks := testStore(t)
	dir := filepath.Dir(ks.path)
	old := mountID
	defer func() { mountID = old }()
	mountID = func(d string) (uint64, error) {
		if d == dir {
			return 2, nil
		}
		return 1, nil
	}
	if _, err := ks.CreateCandidate(nil); err != nil {
		t.Fatal(err)
	}
	failSync(t, filepath.Dir(dir))
	if err := ks.ReadyToOffer(); err != nil {
		t.Errorf("a directory above the mount was flushed: %v", err)
	}
}

func TestDirectoryThatCannotBeFlushedIsRefused(t *testing.T) {
	for _, errno := range []error{syscall.EINVAL, syscall.ENOTSUP} {
		ks := testStore(t)
		if err := os.MkdirAll(filepath.Dir(ks.path), 0o700); err != nil {
			t.Fatal(err)
		}
		old := fsyncDir
		fsyncDir = func(string) error { return errno }
		_, createErr := ks.CreateCandidate(nil)
		for name, err := range map[string]error{"CreateCandidate": createErr, "ReadyToOffer": ks.ReadyToOffer(), "EnsureWritable": ks.EnsureWritable()} {
			if !errors.Is(err, ErrNotDurable) {
				t.Errorf("%s with %v = %v, want ErrNotDurable", name, errno, err)
			}
		}
		fsyncDir = old
	}
}

func TestStaleTemporaryFilesAreRemoved(t *testing.T) {
	ks := testStore(t)
	if _, err := ks.CreateCandidate(nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(ks.path)
	old := time.Now().Add(-2 * time.Hour)
	for name, want := range map[string]bool{".key-1.tmp": false, ".keycheck-1.tmp": false, "other.tmp": true, ".key-new.tmp": true} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if name != ".key-new.tmp" { // a file another process may still be writing
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := ks.CreateCandidate(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", name, err == nil, want)
		}
	}
}

func TestHolds(t *testing.T) {
	ks, current, candidate := testStore(t), testKey(t), testKey(t)
	put(t, ks.path, current)
	put(t, ks.CandidatePath(), candidate)
	if !ks.Holds(current) || !ks.Holds(candidate) || ks.Holds(testKey(t)) {
		t.Error("Holds does not match the key files")
	}
}

func TestWhileUnregistered(t *testing.T) {
	sent := 0
	send := func() { sent++ }
	ks := testStore(t)
	err := whileLocked(t, ks, func() error { return ks.WhileUnregistered(send) }, func() { put(t, ks.path, testKey(t)) })
	if !errors.Is(err, ErrKeyChanged) || sent != 0 {
		t.Errorf("a key installed just before: err %v, sent %d", err, sent)
	}
	if err := os.Chmod(ks.path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ks.WhileUnregistered(send); err == nil || errors.Is(err, ErrKeyChanged) || sent != 0 {
		t.Errorf("a key that cannot be read: err %v, sent %d", err, sent)
	}
	put(t, ks.path, nil)
	locked := func() {
		sent++
		fd, err := syscall.Open(ks.path+".lock", syscall.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer syscall.Close(fd) //nolint:errcheck
		if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			t.Error("the lock was not held while sending")
		}
	}
	restore := failSync(t, filepath.Dir(ks.path))
	if err := ks.WhileUnregistered(send); !errors.Is(err, syscall.EIO) || sent != 0 {
		t.Errorf("a key could not be saved: err %v, sent %d", err, sent)
	}
	restore()
	if err := ks.WhileUnregistered(locked); err != nil || sent != 1 {
		t.Errorf("no key: err %v, sent %d", err, sent)
	}
}

func TestFileSystemWithoutLocksIsReportedBeforeAnythingIsWritten(t *testing.T) {
	old := flock
	defer func() { flock = old }()
	flock = func(int, int) error { return syscall.ENOTSUP }
	ks := testStore(t)
	if err := ks.EnsureWritable(); !errors.Is(err, ErrNoFileLocks) {
		t.Errorf("EnsureWritable = %v, want ErrNoFileLocks", err)
	}
	if _, err := ks.CreateCandidate(nil); err == nil {
		t.Error("a candidate was made without a lock")
	}
	wantFiles(t, ks, nil, nil)
}

func TestInstallKeyReportsAnUnflushedKey(t *testing.T) {
	ks := testStore(t)
	key, err := ks.CreateCandidate(nil)
	if err != nil {
		t.Fatal(err)
	}
	restore := failSync(t, filepath.Dir(ks.path))
	for range 2 {
		if err := ks.InstallKey(key, nil); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want EIO", err)
		}
	}
	restore()
	if err := ks.InstallKey(key, nil); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, ks, key, nil)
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
			cand, err := ks.CreateCandidate(current)
			if err != nil {
				t.Fatal(err)
			}
			wantFiles(t, ks, current, cand)
		})
	}
}

// A candidate other users can read may be one the gateway already accepted, so it is refused but not
// reported as damaged, which would have it replaced.
func TestUnsafeCandidateIsNotDamaged(t *testing.T) {
	ks := testStore(t)
	if _, err := ks.CreateCandidate(nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ks.CandidatePath(), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ks.LoadCandidate(); !errors.Is(err, ErrUnsafeKeyPermissions) || errors.Is(err, ErrDamagedCandidate) {
		t.Errorf("err = %v, want ErrUnsafeKeyPermissions only", err)
	}
}

func TestInstallKey(t *testing.T) {
	accepted, old, other := testKey(t), testKey(t), testKey(t)
	for _, tt := range []struct {
		name                         string
		previous, current, candidate *mldsa65.PrivateKey // previous is what the caller logged in with
		wantCurrent, wantCandidate   *mldsa65.PrivateKey
	}{
		{"rotation", old, old, accepted, accepted, nil},
		{"registration", nil, nil, accepted, accepted, nil},
		{"installed already", old, accepted, nil, accepted, nil},
		{"installed already, and a later candidate exists", old, accepted, other, accepted, other},
		{"installed already, and the candidate is left", old, accepted, accepted, accepted, nil},
		{"the candidate file is gone", old, old, nil, accepted, nil},
		{"the candidate file holds another key", nil, nil, other, accepted, other},
		{"the key file is gone", old, nil, nil, accepted, nil},
		{"another process has a later key", old, other, nil, other, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ks := testStore(t)
			put(t, ks.path, tt.current)
			put(t, ks.CandidatePath(), tt.candidate)
			if err := ks.InstallKey(accepted, tt.previous); err != nil {
				t.Fatal(err)
			}
			wantFiles(t, ks, tt.wantCurrent, tt.wantCandidate)
		})
	}
}
