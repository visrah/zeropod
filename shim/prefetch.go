package shim

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// prefetchSlice is small because the kernel reads ahead at most about the
// device's maximum request size for each call, however much is asked for.
const prefetchSlice = 128 << 10

// prefetchPages starts reading the memory of a snapshot from disk while runc
// and CRIU set up. It is only a hint, so errors are ignored.
func prefetchPages(dir string) {
	files, _ := filepath.Glob(filepath.Join(dir, "pages-*.img"))
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		if info, err := f.Stat(); err == nil {
			for off := int64(0); off < info.Size(); off += prefetchSlice {
				if unix.Fadvise(int(f.Fd()), off, prefetchSlice, unix.FADV_WILLNEED) != nil {
					break
				}
			}
		}
		_ = f.Close()
	}
}
