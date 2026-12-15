package shim

import (
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// prefetchSnapshot asks the kernel to start reading all files of the
// checkpoint into the page cache. The call returns right away, the reads
// happen in the background and run in parallel, instead of CRIU hitting the
// disk file by file when it needs the pages. After a long idle time the
// snapshot is not in the page cache anymore.
func prefetchSnapshot(dir string) int {
	n := 0
	//nolint:errcheck
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		//nolint:errcheck
		defer f.Close()
		if unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_WILLNEED) == nil {
			n++
		}
		return nil
	})
	return n
}
