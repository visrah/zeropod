package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

const testConfig = `{"ociVersion":"1.0.2","process":{"args":["a"]},"linux":{"resources":{"memory":{"limit":1073741824},"cpu":{"shares":256,"quota":25000,"period":100000}}}}`

func TestRestoreCPUBoost(t *testing.T) {
	for name, v2 := range map[string]bool{"cgroup v1": false, "cgroup v2": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sysfs := filepath.Join(root, "sys")
			proc := filepath.Join(root, "proc")
			bundle := filepath.Join(root, "bundle")
			writeFile(t, filepath.Join(bundle, "config.json"), testConfig)

			rel := "/kubepods/burstable/pod1/ctr"
			var podLimit, podOrig, ctrFile string
			var old cpuLimit
			if v2 {
				writeFile(t, filepath.Join(sysfs, "cgroup.controllers"), "cpu memory\n")
				writeFile(t, filepath.Join(proc, "11", "cgroup"), "0::"+rel+"\n")
				old = cpuLimit{dir: filepath.Join(sysfs, rel), v2: true}
				podLimit = filepath.Join(sysfs, "kubepods/burstable/pod1/cpu.max")
				podOrig = "25000 100000"
				writeFile(t, podLimit, podOrig+"\n")
				ctrFile = filepath.Join(sysfs, rel, "cpu.max")
			} else {
				writeFile(t, filepath.Join(proc, "11", "cgroup"), "4:cpu,cpuacct:"+rel+"\n3:cpuset:"+rel+"\n")
				old = cpuLimit{dir: filepath.Join(sysfs, "cpu,cpuacct", rel)}
				podLimit = filepath.Join(sysfs, "cpu,cpuacct/kubepods/burstable/pod1/cpu.cfs_quota_us")
				podOrig = "25000"
				writeFile(t, podLimit, podOrig+"\n")
				ctrFile = filepath.Join(sysfs, "cpu,cpuacct", rel, "cpu.cfs_quota_us")
			}
			limiter := cgroupLimiter{sysfs: sysfs, proc: proc}

			b := startCPUBoost(log.L, limiter, bundle, 25000, old)
			require.NotNil(t, b)
			assert.Contains(t, readFile(t, filepath.Join(bundle, "config.json")), `"quota":-1`)
			assert.Contains(t, readFile(t, filepath.Join(bundle, "config.json")), `"limit":1073741824`, "other fields are kept")
			if v2 {
				assert.Equal(t, "max 100000", readFile(t, podLimit))
			} else {
				assert.Equal(t, "-1", readFile(t, podLimit))
			}

			// runc creates the container cgroup from the edited config.json
			if v2 {
				writeFile(t, ctrFile, "max 100000\n")
			} else {
				writeFile(t, ctrFile, "-1\n")
			}
			b.settle(11, 0)
			b.finish()
			b.finish() // idempotent

			assert.JSONEq(t, testConfig, readFile(t, filepath.Join(bundle, "config.json")))
			assert.Equal(t, podOrig, readFile(t, podLimit))
			assert.Equal(t, podOrig, readFile(t, ctrFile))
		})
	}
}

func TestRestoreCPUBoostSkipsWithoutLimit(t *testing.T) {
	b := startCPUBoost(log.L, newCgroupLimiter(), t.TempDir(), 0, cpuLimit{})
	assert.Nil(t, b)
	b.settle(1, 0) // nil safe
	b.finish()
	b.abort()
}

func TestRestoreCPUBoostRestoresConfigOnFailedRestore(t *testing.T) {
	bundle := t.TempDir()
	writeFile(t, filepath.Join(bundle, "config.json"), testConfig)
	b := startCPUBoost(log.L, cgroupLimiter{sysfs: t.TempDir(), proc: t.TempDir()}, bundle, 25000, cpuLimit{})
	require.NotNil(t, b)
	b.abort() // restore failed, no process
	assert.JSONEq(t, testConfig, readFile(t, filepath.Join(bundle, "config.json")))
}

func TestRestoreBoostPodWeight(t *testing.T) {
	for name, tc := range map[string]struct{ file, before, raised, resized, after string }{
		"put back":              {"cpu.weight", "1", "38", "", "1"},
		"resized meanwhile":     {"cpu.weight", "1", "38", "2", "2"},
		"resized to one CPU":    {"cpu.weight", "1", "38", "39", "39"},
		"already above":         {"cpu.weight", "79", "79", "", "79"},
		"cgroup v1 is put back": {"cpu.shares", "2", "1023", "", "2"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, tc.file)
			writeFile(t, file, tc.before)
			pod := cpuLimit{dir: dir, v2: tc.file == "cpu.weight"}
			old, err := pod.raiseWeight()
			require.NoError(t, err)
			assert.Equal(t, tc.raised, readFile(t, file))
			if tc.resized != "" {
				writeFile(t, file, tc.resized)
			}
			if old != "" {
				require.NoError(t, pod.resetWeight(old))
			}
			assert.Equal(t, tc.after, readFile(t, file))
		})
	}
}

func TestRestoreBoostSharedPodAndNoLimit(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "pod", "cpu.weight")
	writeFile(t, file, "1")
	ctr := cpuLimit{dir: filepath.Join(root, "pod", "ctr"), v2: true}

	// without a CPU limit the config is left alone, the weight is still raised
	a := startCPUBoost(log.L, cgroupLimiter{}, root, 0, ctr)
	require.NotNil(t, a)
	b := startCPUBoost(log.L, cgroupLimiter{}, root, 0, ctr)
	require.NotNil(t, b)
	a.finish()
	assert.Equal(t, "38", readFile(t, file), "still held by the second container")
	b.abort()
	assert.Equal(t, "1", readFile(t, file))
	assert.Nil(t, startCPUBoost(log.L, cgroupLimiter{}, root, 0, cpuLimit{}))
}

func TestRestoreBoostSharedPodAfterResize(t *testing.T) {
	root := t.TempDir()
	pod := filepath.Join(root, "pod")
	weight, max := filepath.Join(pod, "cpu.weight"), filepath.Join(pod, "cpu.max")
	writeFile(t, weight, "1")
	writeFile(t, max, "25000 100000")
	p := cpuLimit{dir: pod, v2: true}

	_, _, err := p.holdPod(true)
	require.NoError(t, err)
	// a resize while the first boost is on
	writeFile(t, weight, "20")
	writeFile(t, max, "50000 100000")
	_, _, err = p.holdPod(true)
	require.NoError(t, err)
	require.NoError(t, p.releasePod())
	assert.Equal(t, "max 100000", readFile(t, max), "the second holder still needs it")
	require.NoError(t, p.releasePod())
	assert.Equal(t, "20", readFile(t, weight))
	assert.Equal(t, "50000 100000", readFile(t, max))
}
