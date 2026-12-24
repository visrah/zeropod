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
	// On a cgroup v1 or hybrid node every process also has a "0::/" line,
	// but the cgroup v2 hierarchy is not mounted at sysfs. Only a pure v2 node
	// has cgroup.controllers at the root.
	if _, err := os.Stat(filepath.Join(l.sysfs, "cgroup.controllers")); err != nil {
		return "", errNotCgroupV2
	}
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
	if errors.Is(err, errNotCgroupV2) {
		return l.cpuUsageUsecV1(pid)
	}
	if err != nil {
		return 0, err
	}
	stat, err := readCgroupFile(dir, "cpu.stat")
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(stat, "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			return strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, errors.New("usage_usec not found in cpu.stat")
}

// cpuUsageUsecV1 reads cpuacct.usage (nanoseconds) of the cpuacct cgroup of
// pid on a cgroup v1 node.
func (l cgroupLimiter) cpuUsageUsecV1(pid int) (uint64, error) {
	f, err := os.Open(filepath.Join(l.proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return 0, err
	}
	//nolint:errcheck
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// format: <id>:<comma separated controllers>:<path>
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		for ctrl := range strings.SplitSeq(parts[1], ",") {
			if ctrl != "cpuacct" {
				continue
			}
			dir := filepath.Join(l.sysfs, parts[1], filepath.Clean("/"+parts[2]))
			if _, err := os.Stat(dir); err != nil {
				// some distributions only mount it as /sys/fs/cgroup/cpuacct
				dir = filepath.Join(l.sysfs, "cpuacct", filepath.Clean("/"+parts[2]))
			}
			v, err := readCgroupFile(dir, "cpuacct.usage")
			if err != nil {
				return 0, err
			}
			ns, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return 0, err
			}
			return ns / 1000, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("no cgroup v2 or cpuacct cgroup found")
}
