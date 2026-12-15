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

// cgroupLimiter lowers and restores the cpu.max and memory.high files of the
// cgroup a process lives in. It resolves the cgroup through /proc/<pid>/cgroup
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

// squeezedLimits remembers what was there before so it can be put back.
type squeezedLimits struct {
	dir string
	// previous values, empty if the file was not touched.
	cpuMax, memHigh string
	// values we wrote, used to detect that somebody else changed the file in
	// the meantime (for example a kubelet resize).
	appliedCPU, appliedMem string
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

// squeeze applies cpuMax (a cpu.max value like "1000 100000") and, if
// memHigh is greater than zero, memory.high to the cgroup of pid. If anything
// fails, the files that were already changed are put back.
func (l cgroupLimiter) squeeze(pid int, cpuMax string, memHigh int64) (*squeezedLimits, error) {
	dir, err := l.cgroupDir(pid)
	if err != nil {
		return nil, err
	}
	s := &squeezedLimits{dir: dir}
	if cpuMax != "" {
		prev, err := readCgroupFile(dir, "cpu.max")
		if err != nil {
			return nil, err
		}
		if err := writeCgroupFile(dir, "cpu.max", cpuMax); err != nil {
			return nil, err
		}
		s.cpuMax, s.appliedCPU = prev, cpuMax
	}
	if memHigh > 0 {
		prev, err := readCgroupFile(dir, "memory.high")
		if err == nil {
			err = writeCgroupFile(dir, "memory.high", strconv.FormatInt(memHigh, 10))
		}
		if err != nil {
			_ = l.lift(s)
			return nil, err
		}
		s.memHigh, s.appliedMem = prev, strconv.FormatInt(memHigh, 10)
	}
	return s, nil
}

// lift restores the values from before squeeze. A file whose current value is
// not the one we wrote is left alone, as somebody else owns it now.
func (l cgroupLimiter) lift(s *squeezedLimits) error {
	var errs []error
	for _, f := range []struct{ name, prev, applied string }{
		{"cpu.max", s.cpuMax, s.appliedCPU},
		{"memory.high", s.memHigh, s.appliedMem},
	} {
		if f.applied == "" {
			continue
		}
		cur, err := readCgroupFile(s.dir, f.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if normalizeCgroupValue(cur) != normalizeCgroupValue(f.applied) {
			continue
		}
		if err := writeCgroupFile(s.dir, f.name, f.prev); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// normalizeCgroupValue makes "1000 100000" and "1000 100000\n" comparable.
func normalizeCgroupValue(v string) string {
	return strings.Join(strings.Fields(v), " ")
}

func readCgroupFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func writeCgroupFile(dir, name, value string) error {
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0); err != nil {
		return fmt.Errorf("writing %s: %w", name, err)
	}
	return nil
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
