// Package auth handles ML-DSA-65 key storage and challenge signing for mkonnect.
package auth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/sys/unix"
)

// ErrUnsafeKeyPermissions is returned (wrapped) by Load when the key file is accessible by anyone but
// its owner. The daemon refuses such a file rather than tightening it, so the operator preflight
// can tell the case apart without matching message text.
var ErrUnsafeKeyPermissions = errors.New("key file has unsafe permissions")

// ErrNoFileLocks is returned (wrapped) by EnsureWritable and ProbeWritable when the file system of the
// key directory cannot lock files, which every change to the key files needs.
var ErrNoFileLocks = errors.New("the file system does not support file locks (flock)")

// ErrNotDurable is returned (wrapped) when a directory cannot be flushed to disk, so a key file in it
// might not survive a power loss.
var ErrNotDurable = errors.New("cannot flush directory to disk")

// errBadKeyContent marks a key file that was read but does not hold a key.
var errBadKeyContent = errors.New("not an ML-DSA-65 private key")

// KeyStore manages the on-disk ML-DSA-65 private key.
type KeyStore struct {
	path string
}

// NewKeyStore creates a KeyStore backed by the given file path.
func NewKeyStore(path string) *KeyStore {
	return &KeyStore{path: path}
}

// Load reads the private key from disk.
// Returns (privKey, true, nil) if the file exists and is valid.
// Returns (nil, false, nil) if the file does not exist.
// Returns (nil, false, err) on read or parse errors.
func (ks *KeyStore) Load() (*mldsa65.PrivateKey, bool, error) {
	return loadKeyFile(ks.path)
}

// loadKeyFile reads a private key file, refusing anything but an owner-only regular file.
func loadKeyFile(path string) (*mldsa65.PrivateKey, bool, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading key file: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close() //nolint:errcheck

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat key file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("key file must be a regular file")
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, false, fmt.Errorf("%w %04o; require owner-only access", ErrUnsafeKeyPermissions, perm)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false, fmt.Errorf("reading key file: %w", err)
	}
	priv, err := UnmarshalPrivateKey(data)
	if err != nil {
		return nil, false, fmt.Errorf("parsing key file: %w: %w", errBadKeyContent, err)
	}
	return priv, true, nil
}

// EnsureWritable verifies the connector can create the key file in its directory,
// creating the directory if needed. It is used as a pre-flight check before first-run
// registration: an older gateway consumes the one-time registration token and issues the
// private key as soon as the connector registers, so if the key cannot be persisted the
// token would be burned for nothing. It writes and removes a temporary probe file,
// mirroring what Save does, so a success here predicts that Save will succeed.
func (k *KeyStore) EnsureWritable() error {
	dir := filepath.Dir(k.path)
	if err := k.makeDir(); err != nil {
		return fmt.Errorf("create key dir %s: %w", dir, err)
	}
	return k.ProbeWritable()
}

// ProbeWritable is EnsureWritable without creating the key directory, which must already exist:
// it writes and removes the same key-sized temporary file, so it also detects a device with no
// room for the key, tries a lock on it and flushes the directories. It leaves no lock file behind, which could belong to the
// wrong user. The operator preflight uses it, because that command may run as another user
// than the connector and must not leave a directory the connector cannot use.
func (k *KeyStore) ProbeWritable() error {
	dir := filepath.Dir(k.path)
	f, err := os.CreateTemp(dir, ".keycheck-*.tmp")
	if err != nil {
		return fmt.Errorf("key directory %s is not writable (fix the volume/mount permissions): %w", dir, err)
	}
	name := f.Name()
	// Write a full key-sized payload, not just create the file: inode creation can
	// succeed on a device that is out of space where the subsequent write fails, and
	// Save writes the whole key — so the probe should too.
	_, writeErr := f.Write(make([]byte, mldsa65.PrivateKeySize))
	lockErr := flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	closeErr := f.Close()
	_ = os.Remove(name) // best-effort cleanup of the probe file
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("key directory %s is not writable (fix the volume/mount permissions): %w", dir, err)
	}
	if lockErr != nil {
		return fmt.Errorf("key directory %s: %w: %w", dir, ErrNoFileLocks, lockErr)
	}
	return k.syncDirs()
}

// flock is a variable so that a test can stand in for a file system without file locks.
var flock = unix.Flock

// Save writes the private key to disk with 0600 permissions, replacing any key there.
// It creates parent directories as needed.
func (k *KeyStore) Save(priv *mldsa65.PrivateKey) error {
	if err := k.makeDir(); err != nil {
		return fmt.Errorf("create key dir: %w", err)
	}
	// Write to temp file then rename for atomicity
	tmpName, err := k.writeTemp(priv)
	if err != nil {
		return err
	}
	defer os.Remove(tmpName) //nolint:errcheck // no-op if rename succeeded
	if err := os.Rename(tmpName, k.path); err != nil {
		return fmt.Errorf("install key file: %w", err)
	}
	return k.syncDirs()
}

// writeTemp writes priv to a new owner-only file in the key directory, flushed to the device, and
// returns its name. The caller moves it into place and removes what is left.
func (k *KeyStore) writeTemp(priv *mldsa65.PrivateKey) (name string, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(k.path), ".key-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp key file: %w", err)
	}
	defer func() {
		tmp.Close() //nolint:errcheck
		if err != nil {
			os.Remove(tmp.Name()) //nolint:errcheck
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return "", fmt.Errorf("set key file permissions: %w", err)
	}
	if _, err := tmp.Write(packPrivateKey(priv)); err != nil {
		return "", fmt.Errorf("write key data: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("flush key data: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp key file: %w", err)
	}
	return tmp.Name(), nil
}

// fsyncDir flushes one directory; a variable so that a test can make it fail.
var fsyncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck
	return d.Sync()
}

// makeDir creates the key directory and any missing directory above it, each one flushed into its
// parent. A parent that cannot be flushed is an error and gets no new entry, so a directory below a
// parent that this process cannot open was always made by someone else.
func (k *KeyStore) makeDir() error {
	dir, err := filepath.Abs(filepath.Dir(k.path))
	if err != nil {
		return err
	}
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		_, err := os.Stat(d)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
	}
	for _, d := range slices.Backward(missing) {
		parent := filepath.Dir(d)
		if err := fsyncDir(parent); err != nil {
			return fmt.Errorf("%w: %s (create %s in advance): %w", ErrNotDurable, parent, d, err)
		}
		if err := os.Mkdir(d, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := fsyncDir(parent); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrNotDurable, parent, err)
		}
	}
	return nil
}

// syncDirs flushes the key directory, so that a file moved into place survives a power loss, and the
// directories above it up to the mount point, in case a process was stopped between creating one and
// flushing it. A parent that this process may not open is left out: see makeDir.
func (k *KeyStore) syncDirs() error {
	dir, err := filepath.Abs(filepath.Dir(k.path))
	if err != nil {
		return fmt.Errorf("flush key dir: %w", err)
	}
	for d := dir; ; d = filepath.Dir(d) {
		if err := fsyncDir(d); err != nil && (d == dir || !errors.Is(err, os.ErrPermission)) {
			return fmt.Errorf("%w: %s: %w", ErrNotDurable, d, err)
		}
		if isMountPoint(d) {
			return nil
		}
	}
}

// isMountPoint reports whether dir is the root directory or on another device than its parent.
func isMountPoint(dir string) bool {
	parent := filepath.Dir(dir)
	var a, b unix.Stat_t
	return parent == dir || unix.Stat(dir, &a) == nil && unix.Stat(parent, &b) == nil && a.Dev != b.Dev
}
