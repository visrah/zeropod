package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReorderPath(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "anywhere", "data", "abc", "bin")
	system := filepath.Join(root, "usr", "bin")
	require.NoError(t, os.MkdirAll(bundled, 0o755))
	require.NoError(t, os.MkdirAll(system, 0o755))
	require.NoError(t, os.Symlink("busybox", filepath.Join(bundled, "tar")))
	require.NoError(t, os.WriteFile(filepath.Join(system, "tar"), nil, 0o755))

	in := bundled + ":" + system + ":/does/not/exist"
	assert.Equal(t, system+":/does/not/exist:"+bundled, ReorderPath(in))
	assert.Equal(t, system, ReorderPath(system))
	assert.Equal(t, "", ReorderPath(""))
}
