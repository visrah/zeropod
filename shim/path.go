package shim

import (
	"os"
	"path/filepath"
	"strings"
)

// hasBusyboxTar reports whether dir holds a tar that is a link to busybox.
// k3s and rke2 put a directory like that in front of the PATH of everything
// they start (<data-dir>/data/<hash>/bin). CRIU runs tar to dump tmpfs mounts
// and fails with the busybox one.
func hasBusyboxTar(dir string) bool {
	target, err := os.Readlink(filepath.Join(dir, "tar"))
	return err == nil && filepath.Base(target) == "busybox"
}

// ReorderPath returns path with the directories that have a busybox tar moved
// to the end, so the system tools win. Nothing is removed and the order of all
// other entries is kept.
func ReorderPath(path string) string {
	var first, last []string
	for _, p := range filepath.SplitList(path) {
		if p != "" && hasBusyboxTar(p) {
			last = append(last, p)
		} else {
			first = append(first, p)
		}
	}
	return strings.Join(append(first, last...), string(os.PathListSeparator))
}

// FixPath applies [ReorderPath] to the PATH of this process.
func FixPath() {
	if p, ok := os.LookupEnv("PATH"); ok {
		os.Setenv("PATH", ReorderPath(p)) //nolint:errcheck
	}
}
