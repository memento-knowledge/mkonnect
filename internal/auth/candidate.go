package auth

// The candidate key: a key this connector made and has asked, or will ask, the gateway to accept.
// It lives beside the current key until the gateway confirms it.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/sys/unix"
)

// candidateSuffix is appended to the key path to name the candidate file.
const candidateSuffix = ".next"

// ErrDamagedCandidate is returned (wrapped) by LoadCandidate for a candidate file that does not hold
// a working key. A candidate is published only once it is complete, so nothing usable is lost by
// replacing such a file.
var ErrDamagedCandidate = errors.New("candidate key file is damaged")

// CandidatePath returns the path of the candidate key file.
func (k *KeyStore) CandidatePath() string { return k.path + candidateSuffix }

// LoadCandidate reads the candidate key. It reports (nil, false, nil) when there is none, an error
// wrapping ErrDamagedCandidate when the file holds no working key, and any other error for a file
// that could not be used but may still hold a good key. It never changes the file.
func (k *KeyStore) LoadCandidate() (*mldsa65.PrivateKey, bool, error) {
	return loadCandidateFile(k.CandidatePath())
}

func loadCandidateFile(path string) (*mldsa65.PrivateKey, bool, error) {
	priv, found, err := loadKeyFile(path)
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

// CreateCandidate makes a new key, saves it as the candidate and returns it. When a candidate
// already exists, made by another process on the same volume, that one is returned instead, so that
// all of them offer the gateway the same key. The file appears complete or not at all.
func (k *KeyStore) CreateCandidate() (*mldsa65.PrivateKey, error) {
	if err := os.MkdirAll(filepath.Dir(k.path), 0700); err != nil {
		return nil, fmt.Errorf("create key dir: %w", err)
	}
	priv, err := GenerateKey()
	if err != nil {
		return nil, err
	}
	tmpName, err := k.writeTemp(priv)
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmpName) //nolint:errcheck // gone already if it was renamed
	if err := publishNew(tmpName, k.CandidatePath()); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("install candidate key file: %w", err)
		}
		existing, found, err := k.LoadCandidate()
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("candidate key file disappeared while it was being read")
		}
		return existing, nil
	}
	if err := k.syncDir(); err != nil {
		return nil, err
	}
	// Without hard links another process may have published its own key over this one. Use what the
	// file holds, so that the key offered to the gateway is one that is saved.
	if saved, found, err := k.LoadCandidate(); err == nil && found {
		return saved, nil
	}
	return priv, nil
}

// link is a variable so that a test can stand in for a file system without hard links.
var link = os.Link

// publishNew gives the finished file tmp the name path, failing with os.ErrExist if that is taken.
func publishNew(tmp, path string) error {
	err := link(tmp, path)
	if !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	// No hard links on this file system. A rename still never shows half a file, but it cannot fail
	// on an existing name, so two processes starting together may each publish one. CreateCandidate reads
	// the file back, and PromoteCandidate installs the key the gateway accepted, not whatever the file
	// holds.
	if _, err := os.Lstat(path); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(tmp, path)
}

// ReplaceDamagedCandidate replaces a candidate that LoadCandidate found damaged. The file is moved
// aside and judged again first, so that a good one that another process has just put in its place is
// kept.
func (k *KeyStore) ReplaceDamagedCandidate() (*mldsa65.PrivateKey, error) {
	aside, err := os.CreateTemp(filepath.Dir(k.path), ".key-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("replace candidate key file: %w", err)
	}
	aside.Close()                 //nolint:errcheck
	defer os.Remove(aside.Name()) //nolint:errcheck
	switch err := os.Rename(k.CandidatePath(), aside.Name()); {
	case err == nil:
		if _, _, err := loadCandidateFile(aside.Name()); !errors.Is(err, ErrDamagedCandidate) {
			if err := publishNew(aside.Name(), k.CandidatePath()); err != nil && !errors.Is(err, os.ErrExist) {
				return nil, fmt.Errorf("put back candidate key file: %w", err)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("replace candidate key file: %w", err)
	}
	return k.CreateCandidate()
}

// PromoteCandidate makes accepted, the candidate that the gateway confirmed, the current key. The
// candidate file is renamed if it holds that key. If it does not, another process may have promoted
// it already, which is fine when the current key file holds it; otherwise it is saved from memory,
// because the gateway accepts no other key now.
func (k *KeyStore) PromoteCandidate(accepted *mldsa65.PrivateKey) error {
	if cand, found, err := k.LoadCandidate(); err == nil && found && sameKey(cand, accepted) {
		err := os.Rename(k.CandidatePath(), k.path)
		if err == nil {
			return k.syncDir()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("promote candidate key file: %w", err)
		}
	}
	if current, found, err := k.Load(); err == nil && found && sameKey(current, accepted) {
		return nil
	}
	return k.Save(accepted)
}

// RemoveCandidate removes the candidate file if it still holds candidate.
func (k *KeyStore) RemoveCandidate(candidate *mldsa65.PrivateKey) error {
	cand, found, err := k.LoadCandidate()
	if err != nil || !found || !sameKey(cand, candidate) {
		return err
	}
	if err := os.Remove(k.CandidatePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove candidate key file: %w", err)
	}
	return k.syncDir()
}
