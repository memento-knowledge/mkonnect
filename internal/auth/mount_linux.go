package auth

import "golang.org/x/sys/unix"

// mountID identifies the mount that holds dir. Comparing devices would miss a bind mount from the same
// file system; kernels before 5.8 and some sandboxes report no mount ID, and only there it must do.
var mountID = func(dir string) (uint64, error) {
	var stx unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, dir, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx)
	if err == nil && stx.Mask&unix.STATX_MNT_ID != 0 {
		return stx.Mnt_id, nil
	}
	return deviceID(dir)
}
