package shim

import (
	"os"
	"path/filepath"
	"testing"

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

func TestSqueezeAndLift(t *testing.T) {
	l, dir := fakeCgroup(t, v2Line)

	s, err := l.squeeze(42, "1000 100000", 64<<20)
	require.NoError(t, err)
	assert.Equal(t, "1000 100000", read(t, dir, "cpu.max"))
	assert.Equal(t, "67108864", read(t, dir, "memory.high"))

	require.NoError(t, l.lift(s))
	assert.Equal(t, "max 100000", read(t, dir, "cpu.max"))
	assert.Equal(t, "max", read(t, dir, "memory.high"))
}

func TestSqueezeCPUOnlyLeavesMemoryAlone(t *testing.T) {
	l, dir := fakeCgroup(t, v2Line)
	s, err := l.squeeze(42, "1000 100000", 0)
	require.NoError(t, err)
	assert.Equal(t, "max\n", read(t, dir, "memory.high"))
	require.NoError(t, l.lift(s))
	assert.Equal(t, "max 100000", read(t, dir, "cpu.max"))
}

func TestLiftKeepsValuesChangedByOthers(t *testing.T) {
	l, dir := fakeCgroup(t, v2Line)
	s, err := l.squeeze(42, "1000 100000", 0)
	require.NoError(t, err)
	// something like a kubelet resize sets a new limit while squeezed
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu.max"), []byte("50000 100000\n"), 0o644))
	require.NoError(t, l.lift(s))
	assert.Equal(t, "50000 100000\n", read(t, dir, "cpu.max"))
}

func TestSqueezeRequiresCgroupV2(t *testing.T) {
	l, dir := fakeCgroup(t, "12:cpu,cpuacct:/kubepods/pod1/abc\n")
	_, err := l.squeeze(42, "1000 100000", 0)
	assert.ErrorIs(t, err, errNotCgroupV2)
	assert.Equal(t, "max 100000\n", read(t, dir, "cpu.max"))
}

func TestSqueezeRollsBackOnFailure(t *testing.T) {
	l, dir := fakeCgroup(t, v2Line)
	require.NoError(t, os.Remove(filepath.Join(dir, "memory.high")))
	_, err := l.squeeze(42, "1000 100000", 1<<20)
	assert.Error(t, err)
	assert.Equal(t, "max 100000", normalizeCgroupValue(read(t, dir, "cpu.max")))
}
