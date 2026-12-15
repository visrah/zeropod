package shim

import (
	"os"
	"path/filepath"
	"strings"
)

// bundledToolDirs are the directories k3s and rke2 add to the front of the PATH
// of everything they start. They hold busybox applets that replace the system
// tools, for example a busybox tar, and CRIU runs tar to dump tmpfs mounts and
// fails with it.
var bundledToolDirs = []string{"/var/lib/rancher/k3s/data/", "/var/lib/rancher/rke2/data/"}

// ReorderPath returns path with the entries of bundled k3s and rke2 tool
// directories moved to the end, so system tools win. Nothing is removed, the
// order of all other entries is kept.
func ReorderPath(path string) string {
	var first, last []string
	for _, p := range filepath.SplitList(path) {
		bundled := false
		for _, d := range bundledToolDirs {
			if strings.HasPrefix(p, d) {
				bundled = true
				break
			}
		}
		if bundled {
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
