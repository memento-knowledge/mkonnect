package auth

// The candidate key: a key this connector made and has asked, or will ask, the gateway to accept.
// It lives beside the current key until the gateway confirms it.
//
// Two processes can share the key directory, for example during a rolling update. Every change to
// the key files is made under one lock, and after the state it relies on was read again under it.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/sys/unix"
)

const (
	candidateSuffix = ".next" // appended to the key path to name the candidate file
	lockSuffix      = ".lock" // appended to the key path to name the lock file
)

// lockTimeout bounds the wait for another process, which holds the lock for a few file operations.
const lockTimeout = 5 * time.Second

// ErrDamagedCandidate is returned (wrapped) by LoadCandidate for a candidate file that does not hold
// a working key. A candidate is published only once it is complete, so nothing usable is lost by
// replacing such a file.
var ErrDamagedCandidate = errors.New("candidate key file is damaged")

// ErrKeyChanged is returned by CreateCandidate when the current key file is not what the caller
// based its decision on: another process registered or replaced the key in the meantime.
var ErrKeyChanged = errors.New("the key file was changed by another process")

// CandidatePath returns the path of the candidate key file.
func (k *KeyStore) CandidatePath() string { return k.path + candidateSuffix }

// lock takes the lock that every change to the key files is made under. The lock file stays. A file
// system that cannot lock files is an error: without it, one process could destroy a key another one
// has just had accepted.
func (k *KeyStore) lock() (unlock func(), err error) {
	if err := k.makeDir(); err != nil {
		return nil, fmt.Errorf("create key dir: %w", err)
	}
	fd, err := unix.Open(k.path+lockSuffix, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open key lock file: %w", err)
	}
	for deadline := time.Now().Add(lockTimeout); ; time.Sleep(20 * time.Millisecond) {
		err := flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			k.sweepTemp()
			return func() { unix.Close(fd) }, nil //nolint:errcheck // closing releases the lock
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) || time.Now().After(deadline) {
			unix.Close(fd) //nolint:errcheck
			return nil, fmt.Errorf("lock the key files: %w", err)
		}
	}
}

// staleTemp is the age at which a temporary file can only be left over from a process that was killed.
const staleTemp = time.Hour

// sweepTemp removes old temporary files, which can hold a copy of a private key. Failing to is not an
// error.
func (k *KeyStore) sweepTemp() {
	dir := filepath.Dir(k.path)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < staleTemp {
			continue
		}
		key, _ := filepath.Match(".key-*.tmp", e.Name())
		probe, _ := filepath.Match(".keycheck-*.tmp", e.Name())
		if key || probe {
			os.Remove(filepath.Join(dir, e.Name())) //nolint:errcheck
		}
	}
}

// Holds reports whether one of the key files holds key. It needs no lock.
func (k *KeyStore) Holds(key *mldsa65.PrivateKey) bool {
	// The candidate first: it only ever moves from there to the key file.
	if candidate, found, err := k.LoadCandidate(); err == nil && found && SameKey(candidate, key) {
		return true
	}
	current, found, err := k.Load()
	return err == nil && found && SameKey(current, key)
}

// Keys is what the key files hold.
type Keys struct {
	Current   *mldsa65.PrivateKey // nil when there is no key file
	Candidate *mldsa65.PrivateKey // nil when there is none, or none that can be used
	// CandidateErr says why a candidate file cannot be used, as LoadCandidate does.
	CandidateErr error
}

// afterCurrentRead is called by LoadKeys between its reads, for tests.
var afterCurrentRead = func() {}

// LoadKeys reads both key files. It needs no lock, so it also works on a read-only volume: when
// another process changes the current key between the reads, both are read again.
func (k *KeyStore) LoadKeys() (Keys, error) {
	current, _, err := k.Load()
	for range 5 {
		if err != nil {
			return Keys{}, err
		}
		afterCurrentRead()
		candidate, _, candidateErr := k.LoadCandidate()
		var again *mldsa65.PrivateKey
		if again, _, err = k.Load(); err == nil && SameKey(current, again) {
			return Keys{Current: current, Candidate: candidate, CandidateErr: candidateErr}, nil
		}
		current = again
	}
	if err != nil {
		return Keys{}, err
	}
	return Keys{}, errors.New("the key files keep changing")
}

// LoadCandidate reads the candidate key. It reports (nil, false, nil) when there is none, an error
// wrapping ErrDamagedCandidate when the file holds no working key, and any other error for a file
// that could not be used but may still hold a good key. It never changes the file.
func (k *KeyStore) LoadCandidate() (*mldsa65.PrivateKey, bool, error) {
	priv, found, err := loadKeyFile(k.CandidatePath())
	if errors.Is(err, errBadKeyContent) {
		return nil, false, fmt.Errorf("%w: %w", ErrDamagedCandidate, err)
	}
	if err != nil {
		return nil, false, fmt.Errorf("candidate key: %w", err)
	}
	// Any bytes of the right length unpack, so only a signature that verifies shows a working key.
	if found && !signsForItself(priv) {
		return nil, false, fmt.Errorf("%w: its signature does not match its public key", ErrDamagedCandidate)
	}
	return priv, found, nil
}

func signsForItself(priv *mldsa65.PrivateKey) bool {
	// Decoded afresh, as the gateway does: the key that Public returns shares a hash with priv, so a
	// signature made with a damaged hash would still verify against it.
	var pub mldsa65.PublicKey
	if err := pub.UnmarshalBinary(PublicKey(priv)); err != nil {
		return false
	}
	msg, sig := []byte("self-check"), make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(priv, msg, nil, false, sig); err != nil {
		return false
	}
	return mldsa65.Verify(&pub, msg, nil, sig)
}

// ReadyToOffer must succeed before a candidate that LoadKeys returned is offered to the gateway, which
// may then accept no other key. It makes sure that the candidate survives a power loss: another process
// may have published the file and not flushed its directory yet, or failed to. (The file itself is
// flushed before it is published.) It also checks that the key could be installed as the current one,
// because an older version on the same volume reads only that.
func (k *KeyStore) ReadyToOffer() error {
	unlock, err := k.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := k.ProbeWritable(); err != nil {
		return err
	}
	return k.syncDirs()
}

// CreateCandidate returns the candidate that goes with current (nil for a connector that has yet to
// register), making one if there is none or a damaged one. It returns ErrKeyChanged when the key file
// does not hold current any more. The candidate it returns is saved durably.
func (k *KeyStore) CreateCandidate(current *mldsa65.PrivateKey) (*mldsa65.PrivateKey, error) {
	unlock, err := k.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	onDisk, _, err := k.Load()
	if err != nil {
		return nil, err
	}
	if !SameKey(onDisk, current) {
		return nil, ErrKeyChanged
	}
	_, found, err := k.LoadCandidate()
	if err != nil && !errors.Is(err, ErrDamagedCandidate) {
		return nil, err
	}
	if !found {
		if err := k.publishCandidate(err != nil); err != nil {
			return nil, err
		}
	}
	if err := k.syncDirs(); err != nil {
		return nil, err
	}
	// Only a key that can be read back may be offered.
	saved, found, err := k.LoadCandidate()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("the candidate key file disappeared")
	}
	return saved, nil
}

// link is a variable so that a test can stand in for a file system without hard links.
var link = os.Link

// publishCandidate makes a new key and gives its finished file the candidate's name. The caller holds
// the lock and has found no candidate, or one to replace.
func (k *KeyStore) publishCandidate(replace bool) error {
	priv, err := GenerateKey()
	if err != nil {
		return err
	}
	tmp, err := k.writeTemp(priv)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) //nolint:errcheck // gone already if it was renamed
	if !replace {
		// A link cannot replace an existing file, even if something changed it without the lock.
		switch err := link(tmp, k.CandidatePath()); {
		case err == nil, errors.Is(err, os.ErrExist):
			return nil
		case !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS):
			return fmt.Errorf("install candidate key file: %w", err)
		}
		// No hard links on this file system: the lock alone keeps others out.
	}
	if err := os.Rename(tmp, k.CandidatePath()); err != nil {
		return fmt.Errorf("install candidate key file: %w", err)
	}
	return nil
}

// InstallKey makes accepted, a key the gateway has confirmed or issued, the current key. previous is
// the current key that it replaces, nil at registration. If the key file holds a third key, another
// process has moved on to a later key, and that one is kept. An error means that accepted may not be
// saved durably: the caller must keep it and try again.
func (k *KeyStore) InstallKey(accepted, previous *mldsa65.PrivateKey) error {
	unlock, err := k.lock()
	if err != nil {
		return err
	}
	defer unlock()

	onDisk, _, err := k.Load()
	if err != nil {
		return err
	}
	candidate, _, candidateErr := k.LoadCandidate()
	isCandidate := candidateErr == nil && candidate != nil && SameKey(candidate, accepted)
	switch {
	case SameKey(onDisk, accepted):
		if isCandidate {
			// Flushed first, so that one of the two copies survives a power loss at any point.
			if err := k.syncDirs(); err != nil {
				return err
			}
			if err := os.Remove(k.CandidatePath()); err != nil {
				return fmt.Errorf("remove candidate key file: %w", err)
			}
		}
	case onDisk != nil && !SameKey(onDisk, previous):
		return nil
	case isCandidate:
		if err := os.Rename(k.CandidatePath(), k.path); err != nil {
			return fmt.Errorf("promote candidate key file: %w", err)
		}
	default:
		return k.Save(accepted)
	}
	return k.syncDirs()
}

// WhileUnregistered runs send while holding the lock, if there is no current key and one can be saved.
// It is for the HELLO that carries the registration token: no other process can install a key before the
// token is out, and the token is not spent on a key that there is no room for. It returns ErrKeyChanged,
// without running send, when there is a current key, and any other error when it cannot tell, or when a
// key could not be saved.
func (k *KeyStore) WhileUnregistered(send func()) error {
	unlock, err := k.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if _, found, err := k.Load(); err != nil {
		return err
	} else if found {
		return ErrKeyChanged
	}
	// Checked again here: the volume can have changed, or filled up, since the candidate was saved.
	if err := k.ProbeWritable(); err != nil {
		return err
	}
	send()
	return nil
}
