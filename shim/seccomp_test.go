package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDenyIOUring(t *testing.T) {
	run := func(t *testing.T, config string) map[string]any {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		require.NoError(t, os.WriteFile(path, []byte(config), 0o644))
		require.NoError(t, DenyIOUring(dir))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		doc, err := decodeObject(data)
		require.NoError(t, err)
		return doc["linux"].(map[string]any)["seccomp"].(map[string]any)
	}

	t.Run("no profile", func(t *testing.T) {
		p := run(t, `{"linux":{}}`)
		assert.Equal(t, "SCMP_ACT_ALLOW", p["defaultAction"])
		assert.NotEmpty(t, p["architectures"])
		assert.Len(t, p["syscalls"], 1)
	})

	t.Run("allow list", func(t *testing.T) {
		p := run(t, `{"linux":{"seccomp":{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[
			{"names":["read","io_uring_setup"],"action":"SCMP_ACT_ALLOW"},
			{"names":["io_uring_setup"],"action":"SCMP_ACT_ALLOW"}]}}}`)
		require.Len(t, p["syscalls"], 2)
		assert.Equal(t, []any{"read"}, p["syscalls"].([]any)[0].(map[string]any)["names"])
		assert.Equal(t, "SCMP_ACT_ERRNO", p["syscalls"].([]any)[1].(map[string]any)["action"])
	})

	t.Run("default allow profile", func(t *testing.T) {
		p := run(t, `{"linux":{"seccomp":{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[
			{"names":["keyctl"],"action":"SCMP_ACT_ERRNO"}]}}}`)
		assert.Len(t, p["syscalls"], 2)
	})
}
