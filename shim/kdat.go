package shim

import (
	"fmt"
	"os"
	"syscall"
)

// KdatDir is where the shipped CRIU keeps its kernel feature cache
// (criu.kdat). CRIU trusts that file without checking its owner, so the
// directory must belong to root and be closed to everybody else. /dev/shm
// itself is world writable.
const KdatDir = "/dev/shm/zeropod"

// ensureRootOnlyDir makes sure dir exists as a directory owned by root with
// mode 0700. Anything else found at that path (a file, a symlink, a directory
// of another user) is removed first.
func ensureRootOnlyDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if ok && fi.IsDir() && st.Uid == 0 && fi.Mode().Perm() == 0o700 {
			return nil
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("removing untrusted %s: %w", dir, err)
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	// the umask may have narrowed the mode, make it exact
	return os.Chmod(dir, 0o700)
}
