package shim

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var errNotCgroupV2 = errors.New("cgroup v2 is required")

// cgroupLimiter reads the cgroup v2 files of the cgroup a process lives in. It resolves the cgroup through /proc/<pid>/cgroup
// instead of the runtime's cgroup path, so it does not depend on the cgroup
// driver (systemd or cgroupfs) the node uses.
type cgroupLimiter struct {
	// sysfs is where the cgroup v2 hierarchy is mounted.
	sysfs string
	// proc is where procfs is mounted.
	proc string
}

func newCgroupLimiter() cgroupLimiter {
	return cgroupLimiter{sysfs: "/sys/fs/cgroup", proc: "/proc"}
}

func (l cgroupLimiter) cgroupDir(pid int) (string, error) {
	f, err := os.Open(filepath.Join(l.proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", err
	}
	//nolint:errcheck
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "0::"); ok {
			return filepath.Join(l.sysfs, filepath.Clean("/"+rest)), nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errNotCgroupV2
}

func readCgroupFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

// cpuUsageUsec returns the total CPU time in microseconds used by the cgroup
// of pid (usage_usec in cpu.stat).
func (l cgroupLimiter) cpuUsageUsec(pid int) (uint64, error) {
	dir, err := l.cgroupDir(pid)
	if err != nil {
		return 0, err
	}
	stat, err := readCgroupFile(dir, "cpu.stat")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(stat, "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			return strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, errors.New("usage_usec not found in cpu.stat")
}
