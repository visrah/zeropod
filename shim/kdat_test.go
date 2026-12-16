package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnsureRootOnlyDir(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to check ownership")
	}
	base := t.TempDir()

	t.Run("creates", func(t *testing.T) {
		dir := filepath.Join(base, "new")
		require.NoError(t, ensureRootOnlyDir(dir))
		fi, err := os.Lstat(dir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
	})
	t.Run("keeps a good dir and its content", func(t *testing.T) {
		dir := filepath.Join(base, "good")
		require.NoError(t, ensureRootOnlyDir(dir))
		f := filepath.Join(dir, "criu.kdat")
		require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
		require.NoError(t, ensureRootOnlyDir(dir))
		_, err := os.Stat(f)
		require.NoError(t, err)
	})
	t.Run("replaces a loose dir", func(t *testing.T) {
		dir := filepath.Join(base, "loose")
		require.NoError(t, os.Mkdir(dir, 0o777))
		require.NoError(t, os.Chmod(dir, 0o777))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "criu.kdat"), []byte("evil"), 0o666))
		require.NoError(t, ensureRootOnlyDir(dir))
		fi, err := os.Lstat(dir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
		entries, _ := os.ReadDir(dir)
		require.Empty(t, entries)
	})
	t.Run("replaces a symlink without touching the target", func(t *testing.T) {
		target := filepath.Join(base, "target")
		require.NoError(t, os.Mkdir(target, 0o755))
		dir := filepath.Join(base, "link")
		require.NoError(t, os.Symlink(target, dir))
		require.NoError(t, ensureRootOnlyDir(dir))
		fi, err := os.Lstat(dir)
		require.NoError(t, err)
		require.True(t, fi.IsDir())
		_, err = os.Stat(target)
		require.NoError(t, err)
	})
}
