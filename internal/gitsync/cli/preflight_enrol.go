package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/config"
	"github.com/memento-knowledge/mkonnect/internal/gitsync"
)

// The checks in this file cover what the connector needs to register with the gateway: its
// connector ID, the signing key it makes and keeps, and the one-time registration token it
// presents before then. Nothing here contacts the platform. A registration token is never read for
// its value: its presence, readability and file mode are all that is judged, and no detail or remedy
// carries the token, the path it came from, or any raw error.

// checkConnectorID reports whether CONNECTOR_ID is set. The daemon refuses to start without it, and
// it has no default: the API connector's ID must not be reused. The value is not shown.
func checkConnectorID() checkResult {
	r := checkResult{ID: "connector-id"}
	if os.Getenv("CONNECTOR_ID") == "" {
		r.Status = statusFail
		r.Detail = "CONNECTOR_ID is not set: the connector would not start"
		r.Remedy = "set CONNECTOR_ID to the connector ID issued for the git-sync connector (not the API connector's), copied exactly from your installation instructions"
		return r
	}
	r.Status = statusPass
	r.Detail = "CONNECTOR_ID is set (its value is not checked here: the gateway judges it at registration)"
	return r
}

// enrolment is what the key file says about whether the connector has registered.
type enrolment int

const (
	notEnrolled      enrolment = iota // no key file: the connector will register
	unconfirmed                       // only a candidate key: it registered, or tried to, without an answer
	enrolled                          // a key file exists
	enrolmentUnknown                  // the key file could not be judged, so neither is known
)

// checkKeyFile judges the signing key's place, with the daemon's own path rule and key store. It also
// reports whether the connector is already enrolled, which is when a key file exists: the registration
// token is needed only before that. A candidate key alone means that a registration was started and
// not confirmed. A key that cannot be read or parsed leaves enrolment unknown.
//
// With a key present, the daemon's loader gives the verdict: it refuses a key accessible by anyone but
// its owner, so this fails closed on a loose mode rather than tightening it (it may be running as
// another user than the connector). Without one, the connector must be able to write the key where it
// will be saved, so the daemon's own probe (a file of the key's size, created and removed) is run; the
// key directory is not created here, for the same reason the temporary directory check does not
// create its directory.
func checkKeyFile() (res checkResult, state enrolment) {
	r := checkResult{ID: "key-file"}
	path, err := gitsync.KeyFilePath()
	if err != nil {
		r.Status = statusFail
		r.Detail = gitsync.KeyFileEnv + " is not set and there is no home directory to default it from: the connector would not start"
		r.Remedy = "set " + gitsync.KeyFileEnv + " to the absolute path of the signing key on a persistent writable volume (the git-sync image uses /data/gitsync-key)"
		return r, enrolmentUnknown
	}
	ks := auth.NewKeyStore(path)
	_, found, err := ks.Load()
	switch {
	case err == nil && found:
		r.Status = statusPass
		r.Detail = fmt.Sprintf("%s holds the signing key, and only its owner can access it: this connector is already enrolled", path)
		if !filepath.IsAbs(path) {
			r.Status = statusWarn
			r.Detail += fmt.Sprintf("; %s is a relative path, resolved against the working directory of whatever runs this check, which may not be the connector's", gitsync.KeyFileEnv)
			r.Remedy = "set " + gitsync.KeyFileEnv + " to an absolute path"
		}
		if owner, ok := fileOwner(path); ok && owner != os.Geteuid() {
			r.Status = statusWarn
			r.Detail = fmt.Sprintf("%s holds the signing key (this connector is already enrolled), but it is owned by uid %d, not by uid %d, who ran this check; the connector can read it only if it runs as its owner", path, owner, os.Geteuid())
			r.Remedy = "run preflight as the user the connector runs as; a result for another user, root included, does not show what the connector will see"
		}
		if r.Status == statusPass {
			warnIfKeyCannotBeReplaced(&r, ks, path)
		}
		return r, enrolled
	case errors.Is(err, auth.ErrUnsafeKeyPermissions):
		// Do not delete a key to get past this: it cannot be recreated, only registered again.
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s exists but other users can access it: the connector refuses a signing key that is not owner-only, and cannot connect", path)
		r.Remedy = "run `chmod 600` on it as its owner and do not delete it (see \"Restoring the key file mode\" in the git-sync guide), then run preflight again; preflight does not change it"
		return r, enrolled
	case errors.Is(err, syscall.ENOTDIR):
		// A path component is a file: no key can exist there, and none can be saved.
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s cannot exist: a directory in its path is a file, so no signing key can be saved there", path)
		r.Remedy = "check " + gitsync.KeyFileEnv + " for a typo, and point it at a file inside a directory on a persistent writable volume"
		return r, notEnrolled
	case errors.Is(err, fs.ErrPermission):
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s cannot be read by uid %d, so whether the connector is enrolled is not known", path, os.Geteuid())
		r.Remedy = "run preflight as the user the connector runs as, or fix the file's owner (the key must be owned by that user, mode 0600)"
		return r, enrolmentUnknown
	case err != nil:
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s cannot be used as a signing key (it is not a regular file, is a symbolic link, is damaged, or cannot be read), so whether the connector is enrolled is not known", path)
		r.Remedy = "restore the key from a backup of the volume; if it is lost, the connector must be registered again with a new registration token from the portal. Do not delete a key that may still be valid"
		return r, enrolmentUnknown
	}

	// No key yet: the connector will register and must be able to save one.
	dir := filepath.Dir(path)
	_, haveCandidate, err := ks.LoadCandidate()
	if err != nil && !errors.Is(err, auth.ErrDamagedCandidate) {
		// A damaged candidate is replaced by the connector; any other error stops it from registering.
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s, the key of a registration that is not confirmed yet, cannot be used: it must be a regular file that only its owner can access", ks.CandidatePath())
		r.Remedy = "run preflight as the user the connector runs as; if it still fails, run `chmod 600` on the file as its owner. Do not delete it: the gateway may have accepted that key already"
		return r, enrolmentUnknown
	}
	if haveCandidate {
		r.Status = statusPass
		r.Detail = fmt.Sprintf("registration not confirmed yet: %s holds the key this connector made, and it becomes the signing key when the gateway confirms it", ks.CandidatePath())
		if err := ks.ProbeWritable(); err != nil {
			r.Status = statusWarn
			r.Detail += fmt.Sprintf("; but %s %s, so the connector can log in only if the gateway knows that key already, and it can neither register nor make it the signing key", dir, keyDirProblem(err))
			r.Remedy = "make the directory writable by the user the connector runs as, with room for a key (and mount the data volume read-write for this check)"
		}
		return r, unconfirmed
	}
	switch info, err := os.Stat(dir); {
	case err == nil && !info.IsDir():
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s is not a directory, so the signing key cannot be saved at %s", dir, path)
		r.Remedy = "point " + gitsync.KeyFileEnv + " at a file inside a directory on a persistent writable volume"
	case err == nil:
		r.Status, r.Detail, r.Remedy = keyDirProbe(ks, dir)
	case errors.Is(err, fs.ErrNotExist) && gitsync.CanCreateDir(dir):
		// The connector creates the directory (mode 0700) when it registers; preflight does not, because it
		// may be running as another user than the connector.
		r.Status = statusWarn
		r.Detail = fmt.Sprintf("%s does not exist yet; the connector creates it, owner-only, when it registers. Whether the key can be saved there, and the free space, were not tested", dir)
		r.Remedy = "create it as the user the connector runs as (mode 0700) and run preflight again to test it"
	case errors.Is(err, fs.ErrNotExist):
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s does not exist, and the connector's user cannot create it, so registration would fail", dir)
		r.Remedy = "mount a writable persistent volume there (a read-only root file system cannot create it), or point " + gitsync.KeyFileEnv + " at a path on one"
	default:
		r.Status = statusFail
		r.Detail = fmt.Sprintf("%s cannot be inspected: %s", dir, fsErrorReason(err))
		r.Remedy = "check the volume mount and its permissions for the user the connector runs as"
	}
	return r, notEnrolled
}

// warnIfKeyCannotBeReplaced turns a passing verdict for an enrolled connector into a warning when the
// connector could not replace its key if the gateway asked it to. It keeps working with the key it has.
func warnIfKeyCannotBeReplaced(r *checkResult, ks *auth.KeyStore, path string) {
	if _, _, err := ks.LoadCandidate(); err != nil && !errors.Is(err, auth.ErrDamagedCandidate) {
		r.Status = statusWarn
		r.Detail = fmt.Sprintf("%s holds the signing key (this connector is already enrolled), but %s, the new key that is to replace it, cannot be used: it must be a regular file that only its owner can access", path, ks.CandidatePath())
		r.Remedy = "run `chmod 600` on the new key as its owner. Do not delete it: the gateway may have accepted that key already"
		return
	}
	dir := filepath.Dir(path)
	if err := ks.ProbeWritable(); err != nil {
		r.Status = statusWarn
		r.Detail = fmt.Sprintf("%s holds the signing key (this connector is already enrolled), but %s %s: the connector works, but it cannot replace its key when the gateway asks it to", path, dir, keyDirProblem(err))
		r.Remedy = "make the directory writable by the user the connector runs as, with room for a second key (and mount the data volume read-write for this check)"
	}
}

// keyDirProblem says what an error of the key directory probe means for that directory.
func keyDirProblem(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "has no free space"
	case errors.Is(err, syscall.EROFS):
		return "is on a read-only file system"
	case errors.Is(err, auth.ErrNoFileLocks):
		return "is on a file system without file locks (flock)"
	case errors.Is(err, auth.ErrNotDurable):
		return "cannot be flushed to disk"
	default:
		return "is not writable by the user who ran this check"
	}
}

// fileOwner returns the uid that owns path.
func fileOwner(path string) (int, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// keyDirProbe runs the daemon's own writability probe on an existing key directory and turns its
// outcome into a status, detail and remedy. A device with no room is told apart because the fix
// differs: the probe writes as many bytes as the key has.
func keyDirProbe(ks *auth.KeyStore, dir string) (checkStatus, string, string) {
	return keyProbeVerdict(ks.ProbeWritable(), dir)
}

// keyProbeVerdict is the verdict for the outcome of the probe.
func keyProbeVerdict(err error, dir string) (checkStatus, string, string) {
	switch {
	case err == nil:
		return statusPass, fmt.Sprintf("not enrolled yet; %s is writable and has room for the signing key (a probe file of the key's size was written and removed)", dir), ""
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return statusFail, fmt.Sprintf("%s has no free space for the signing key", dir),
			"free space on that volume, or give it more; the connector does not register until it can save the key"
	case errors.Is(err, auth.ErrNoFileLocks):
		return statusFail, fmt.Sprintf("the file system of %s does not support file locks (flock), which the connector needs to save its key safely", dir),
			"put the data volume on a file system, or a storage class, that supports them"
	case errors.Is(err, auth.ErrNotDurable):
		return statusFail, fmt.Sprintf("%s cannot be flushed to disk, so the signing key might not survive a power loss, and the connector would not register", dir),
			"let the connector's user read the directory and those above it, or make it a volume of its own; if it is one already, check it for errors, or use a file system or storage class that supports flushing a directory (fsync)"
	case errors.Is(err, syscall.EROFS):
		return statusFail, fmt.Sprintf("%s is on a read-only file system, so the signing key cannot be saved", dir),
			"mount the data volume read-write, for this check as well as for the connector (a `:ro` mount cannot be used for the connector's own start)"
	default:
		return statusFail, fmt.Sprintf("%s is not writable by uid %d, so registration would fail", dir, os.Geteuid()),
			"make the directory writable by the user the connector runs as (for Docker, a volume mounted at /data; for Kubernetes, the pod's fsGroup), and run preflight again"
	}
}

// checkRegistrationToken judges where the connector would get its one-time registration token. It
// applies the daemon's own rules to REGISTRATION_TOKEN_FILE (absolute path, regular file, at most
// group read, within the size limit, not empty), which the daemon enforces at every start, so a
// bad file fails even for a connector that is already enrolled, and whether or not the key could be
// judged. A key that cannot be judged leaves enrolment unknown: a usable setting is then skipped,
// because whether a token is needed is not known. Whether the token is accepted is
// the gateway's to say at registration and is never asked here.
func checkRegistrationToken(state enrolment) checkResult {
	r := checkResult{ID: "registration-token"}
	src, err := config.CheckRegistrationToken()
	switch {
	case err != nil:
		// The daemon's error carries the path, which came from the environment, so a fixed text is
		// shown instead of it.
		r.Status = statusFail
		switch {
		case errors.Is(err, fs.ErrNotExist):
			r.Detail = "REGISTRATION_TOKEN_FILE names a file that does not exist: the connector would not start"
			r.Remedy = "mount the file (on Kubernetes, check the Secret and its key), or unset REGISTRATION_TOKEN_FILE if the connector is already enrolled"
		case errors.Is(err, fs.ErrPermission):
			r.Detail = fmt.Sprintf("REGISTRATION_TOKEN_FILE cannot be read by uid %d: the connector would not start", os.Geteuid())
			r.Remedy = "make the file readable by the user the connector runs as, with no access for others and no write for its group (mode 0600, 0640 or 0440)"
		default:
			r.Detail = "REGISTRATION_TOKEN_FILE is not usable: the connector would not start"
			r.Remedy = "it must be an absolute path to a regular file of at most 4096 bytes that is not empty, readable only by its owner (mode 0600), or also by its group (0640 or 0440): no access for others and no write for the group"
		}
	case state == enrolmentUnknown:
		// The file is sound, but whether it is needed depends on a key that could not be judged.
		r.Status = statusSkip
		r.Detail = "not fully checked: whether the connector is enrolled is not known (see key-file), so whether a token is needed is not known; the token settings themselves are usable"
	case state == enrolled && src == config.RegistrationTokenNone:
		r.Status = statusPass
		r.Detail = "no registration token is configured, and none is needed: the connector is already enrolled"
	case state == enrolled:
		r.Status = statusWarn
		r.Detail = "a registration token is still configured, but the connector is already enrolled and no longer needs it"
		r.Remedy = "remove it (see \"Remove the registration token\" in the git-sync guide), so a spent credential is not left on the host"
	case state == unconfirmed && src == config.RegistrationTokenNone:
		r.Status = statusWarn
		r.Detail = "no registration token is configured, and the registration is not confirmed yet: the connector can finish it only if the gateway already accepted its key"
		r.Remedy = "start the connector; if the gateway refuses it, set REGISTRATION_TOKEN_FILE to the file holding a new registration token from the portal"
	case src == config.RegistrationTokenFile:
		r.Status = statusPass
		r.Detail = "REGISTRATION_TOKEN_FILE is a usable file with a safe mode (its content is neither shown nor sent anywhere)"
		if os.Getenv("REGISTRATION_TOKEN") != "" {
			r.Detail += "; REGISTRATION_TOKEN is also set, and is ignored while the file is"
		}
	case src == config.RegistrationTokenEnv:
		r.Status = statusWarn
		r.Detail = "REGISTRATION_TOKEN is set in the environment (its value is neither shown nor sent anywhere)"
		r.Remedy = "prefer REGISTRATION_TOKEN_FILE with a mounted file: an environment variable is visible in `docker inspect` and in the Kubernetes pod specification"
	default:
		r.Status = statusFail
		r.Detail = "no registration token is configured, and the connector is not enrolled (no key file), so it could not register"
		r.Remedy = "set REGISTRATION_TOKEN_FILE to the file holding the token from your installation instructions; the connector needs it only for its first start"
	}
	return r
}
