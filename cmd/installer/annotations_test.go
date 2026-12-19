package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/laravel/zeropod/api/shim/v1"
)

const newestAnnotation = v1.RestoreCPUBoostAnnotationKey

// withoutAnnotation removes one annotation from a config the way an install of
// an older version would have written it.
func withoutAnnotation(t *testing.T, content, annotation string) string {
	t.Helper()
	line := fmt.Sprintf("'%s',\n", annotation)
	idx := strings.Index(content, line)
	require.NotEqual(t, -1, idx, "annotation %s not in config", annotation)
	// drop the whole line including the indent
	start := strings.LastIndex(content[:idx], "\n") + 1
	return content[:start] + content[idx+len(line):]
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

// installV2 does a fresh install and returns the config path.
func installV2(t *testing.T, runtime containerRuntime, containerdConfig string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(containerdConfig), 0644))
	restart, err := configureContainerdv2(context.Background(), runtime, path)
	require.NoError(t, err)
	require.True(t, restart)
	if runtime == runtimeK3S || runtime == runtimeRKE2 {
		// the node renders its containerd config from the template on start
		require.NoError(t, os.WriteFile(path, []byte(readFile(t, path+templateSuffix)), 0644))
	}
	return path
}

func TestConfigureContainerdv2UpdatesAnnotations(t *testing.T) {
	for name, tc := range map[string]struct {
		runtime containerRuntime
		config  string
	}{
		"containerd v2 config": {runtimeContainerd, fullContainerdConfigV2},
		"containerd v3 config": {runtimeContainerd, configV3},
		"k3s":                  {runtimeK3S, fullContainerdConfigV2},
		"rke2":                 {runtimeRKE2, fullContainerdConfigV2},
		"custom opt path":      {runtimeContainerd, configWithOptPlugin},
	} {
		t.Run(name, func(t *testing.T) {
			path := installV2(t, tc.runtime, tc.config)
			runtimeFile := zeropodRuntimeConfigPath(path)

			// what a node looks like that was installed by an older version
			fresh := readFile(t, runtimeFile)
			require.Contains(t, fresh, newestAnnotation)
			old := withoutAnnotation(t, fresh, newestAnnotation)
			require.NoError(t, os.WriteFile(runtimeFile, []byte(old), 0644))
			mainBefore := readFile(t, path)

			restart, err := configureContainerdv2(context.Background(), tc.runtime, path)
			require.NoError(t, err)
			assert.True(t, restart, "an out of date list needs a containerd restart")

			updated := readFile(t, runtimeFile)
			assert.Contains(t, updated, newestAnnotation)
			assert.Equal(t, fresh, updated, "only the list changes, the rest of the file is kept")
			assert.Equal(t, mainBefore, readFile(t, path), "the main config is not touched")

			// second run changes nothing and does not restart
			restart, err = configureContainerdv2(context.Background(), tc.runtime, path)
			require.NoError(t, err)
			assert.False(t, restart)
			assert.Equal(t, updated, readFile(t, runtimeFile))
		})
	}
}

func TestConfigureContainerdv2UpToDate(t *testing.T) {
	path := installV2(t, runtimeContainerd, fullContainerdConfigV2)
	runtimeFile := zeropodRuntimeConfigPath(path)
	before := readFile(t, runtimeFile)
	info, err := os.Stat(runtimeFile)
	require.NoError(t, err)

	restart, err := configureContainerdv2(context.Background(), runtimeContainerd, path)
	require.NoError(t, err)
	assert.False(t, restart)
	assert.Equal(t, before, readFile(t, runtimeFile))
	after, err := os.Stat(runtimeFile)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime(), after.ModTime(), "an up to date file is not rewritten")
}

func TestConfigureContainerdv2KeepsHandEdits(t *testing.T) {
	path := installV2(t, runtimeContainerd, fullContainerdConfigV2)
	runtimeFile := zeropodRuntimeConfigPath(path)
	edited := readFile(t, runtimeFile)
	edited = strings.Replace(edited, "SystemdCgroup = true", "SystemdCgroup = false # cgroupfs node", 1)
	edited = strings.Replace(edited, `pod_annotations = [`, "pod_annotations = [\n    'example.com/custom',", 1)
	edited = withoutAnnotation(t, edited, newestAnnotation)
	require.NoError(t, os.WriteFile(runtimeFile, []byte(edited), 0644))

	restart, err := configureContainerdv2(context.Background(), runtimeContainerd, path)
	require.NoError(t, err)
	assert.True(t, restart)
	updated := readFile(t, runtimeFile)
	assert.Contains(t, updated, newestAnnotation)
	assert.Contains(t, updated, "'example.com/custom'", "entries added by hand stay")
	assert.Contains(t, updated, "SystemdCgroup = false # cgroupfs node")
	assert.Contains(t, updated, "/bin/containerd-shim-zeropod-v2")
}

func TestConfigureContainerdv2ExtraEntriesAreUpToDate(t *testing.T) {
	path := installV2(t, runtimeContainerd, fullContainerdConfigV2)
	runtimeFile := zeropodRuntimeConfigPath(path)
	edited := strings.Replace(readFile(t, runtimeFile), `pod_annotations = [`, "pod_annotations = [\n    'example.com/custom',", 1)
	require.NoError(t, os.WriteFile(runtimeFile, []byte(edited), 0644))
	restart, err := configureContainerdv2(context.Background(), runtimeContainerd, path)
	require.NoError(t, err)
	assert.False(t, restart)
	assert.Equal(t, edited, readFile(t, runtimeFile))
}

func TestConfigureContainerdv2BrokenRuntimeFile(t *testing.T) {
	path := installV2(t, runtimeContainerd, fullContainerdConfigV2)
	runtimeFile := zeropodRuntimeConfigPath(path)
	require.NoError(t, os.WriteFile(runtimeFile, []byte("version = 2\n"), 0644))

	_, err := configureContainerdv2(context.Background(), runtimeContainerd, path)
	require.ErrorIs(t, err, errUpdatePodAnnotations)
	assert.Equal(t, "version = 2\n", readFile(t, runtimeFile), "a file that can't be updated is left alone")
}

func TestConfigureContainerdv1UpdatesAnnotations(t *testing.T) {
	for name, runtime := range map[string]containerRuntime{
		"containerd": runtimeContainerd,
		"k3s":        runtimeK3S,
		"rke2":       runtimeRKE2,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(fullContainerdConfigV2), 0644))
			restart, err := configureContainerdv1(context.Background(), runtime, path)
			require.NoError(t, err)
			require.True(t, restart)

			// k3s and rke2 get the config in the template, which is what the
			// node renders its containerd config from
			target := containerdConfigFile(runtime, path)
			fresh := readFile(t, target)
			require.Contains(t, fresh, newestAnnotation)
			require.NoError(t, os.WriteFile(target, []byte(withoutAnnotation(t, fresh, newestAnnotation)), 0644))
			if runtime != runtimeContainerd {
				// the rendered config of the node has the old list too
				require.NoError(t, os.WriteFile(path, []byte(readFile(t, target)), 0644))
			}

			restart, err = configureContainerdv1(context.Background(), runtime, path)
			require.NoError(t, err)
			assert.True(t, restart)
			assert.Equal(t, fresh, readFile(t, target))

			restart, err = configureContainerdv1(context.Background(), runtime, path)
			require.NoError(t, err)
			assert.False(t, restart)
		})
	}
}

func TestUpdatePodAnnotationsForms(t *testing.T) {
	want := []string{"a/one", "a/two"}
	for name, tc := range map[string]struct {
		in      string
		changed bool
		out     string
	}{
		"single line list": {
			in:      "[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\"a/one\"]\n  runtime_type = \"r\"\n",
			changed: true,
			out:     "[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\n    'a/one',\n    'a/two'\n]\n  runtime_type = \"r\"\n",
		},
		"list is missing": {
			in:      "[plugins.\"x\".containerd.runtimes.zeropod]\n  runtime_type = \"r\"\n",
			changed: true,
			out:     "[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\n    'a/one',\n    'a/two'\n]\n  runtime_type = \"r\"\n",
		},
		"other runtime keeps its list": {
			in:      "[plugins.\"x\".containerd.runtimes.runc]\n  pod_annotations = [\"keep\"]\n[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\"a/one\"]\n",
			changed: true,
			out:     "[plugins.\"x\".containerd.runtimes.runc]\n  pod_annotations = [\"keep\"]\n[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\n    'a/one',\n    'a/two'\n]\n",
		},
		"up to date": {
			in:      "[plugins.\"x\".containerd.runtimes.zeropod]\n  pod_annotations = [\"a/two\", \"a/one\"]\n",
			changed: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "r.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.in), 0600))
			changed, err := updatePodAnnotations(path, want)
			require.NoError(t, err)
			assert.Equal(t, tc.changed, changed)
			got := readFile(t, path)
			if tc.changed {
				assert.Equal(t, tc.out, got)
			} else {
				assert.Equal(t, tc.in, got)
			}
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "mode is kept")
		})
	}
}

func TestAnnotationsToml(t *testing.T) {
	var parsed struct {
		PodAnnotations []string `toml:"pod_annotations"`
	}
	annotations, err := annotationsToml()
	require.NoError(t, err)
	require.NoError(t, toml.Unmarshal([]byte(annotations), &parsed))
	assert.Equal(t, v1.ContainerdAnnotations, parsed.PodAnnotations)
}
