package shim

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fakeCgroup(t *testing.T, procCgroup string) (cgroupLimiter, string) {
	t.Helper()
	root := t.TempDir()
	l := cgroupLimiter{sysfs: filepath.Join(root, "sys"), proc: filepath.Join(root, "proc")}
	require.NoError(t, os.MkdirAll(filepath.Join(l.proc, "42"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.proc, "42", "cgroup"), []byte(procCgroup), 0o644))
	dir := filepath.Join(l.sysfs, "kubepods.slice", "cri-containerd-abc.scope")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.sysfs, "cgroup.controllers"), []byte("cpu memory\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu.max"), []byte("max 100000\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max\n"), 0o644))
	return l, dir
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return string(b)
}

const v2Line = "0::/kubepods.slice/cri-containerd-abc.scope\n"

func TestCPUUsageUsec(t *testing.T) {
	l, dir := fakeCgroup(t, v2Line)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu.stat"),
		[]byte("usage_usec 123456\nuser_usec 100000\nsystem_usec 23456\n"), 0o644))
	got, err := l.cpuUsageUsec(42)
	require.NoError(t, err)
	assert.Equal(t, uint64(123456), got)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("user_usec 1\n"), 0o644))
	_, err = l.cpuUsageUsec(42)
	assert.Error(t, err)
}

func TestCPUPercent(t *testing.T) {
	// 1s of CPU in 10s is 10% of one CPU, 20s in 10s is two full CPUs
	assert.InDelta(t, 10, cpuPercent(0, 1_000_000, 10*time.Second), 0.001)
	assert.InDelta(t, 200, cpuPercent(5, 20_000_005, 10*time.Second), 0.001)
	assert.Zero(t, cpuPercent(0, 100, 0))
}

func TestCPUUsageUsecV1(t *testing.T) {
	root := t.TempDir()
	l := cgroupLimiter{sysfs: filepath.Join(root, "sys"), proc: filepath.Join(root, "proc")}
	require.NoError(t, os.MkdirAll(filepath.Join(l.proc, "42"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.proc, "42", "cgroup"),
		[]byte("12:memory:/kubepods/x\n4:cpu,cpuacct:/kubepods/x/abc\n1:name=systemd:/\n"), 0o644))
	dir := filepath.Join(l.sysfs, "cpu,cpuacct", "kubepods", "x", "abc")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpuacct.usage"), []byte("2500000000\n"), 0o644))
	got, err := l.cpuUsageUsec(42)
	require.NoError(t, err)
	assert.Equal(t, uint64(2500000), got)
}

// On a cgroup v1 or hybrid node every process has a "0::/" line, but the
// v2 hierarchy is not what sysfs points at. It must not be taken for v2.
func TestCgroupDirHybridIsNotV2(t *testing.T) {
	l, _ := fakeCgroup(t, "10:cpu,cpuacct:/kubepods/x\n0::/\n")
	require.NoError(t, os.Remove(filepath.Join(l.sysfs, "cgroup.controllers")))
	_, err := l.cgroupDir(42)
	assert.ErrorIs(t, err, errNotCgroupV2)
}
