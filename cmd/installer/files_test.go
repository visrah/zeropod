package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallAndRemoveOnlyOwnFiles(t *testing.T) {
	opt := t.TempDir()
	write := func(path string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0644))
	}
	other := filepath.Join(opt, "io.containerd.content.v1.content", "blob")
	write(other)
	write(filepath.Join(opt, ".staging", "bin", "criu"))
	write(filepath.Join(opt, ".staging", "lib", "libcriu.so"))

	require.NoError(t, moveInstalled(filepath.Join(opt, ".staging"), opt))
	assert.FileExists(t, filepath.Join(opt, "lib", "libcriu.so"))

	require.NoError(t, removeInstalled(opt))
	assert.NoFileExists(t, filepath.Join(opt, "bin", "criu"))
	assert.NoFileExists(t, filepath.Join(opt, "lib", "libcriu.so"))
	assert.FileExists(t, other)
}
