package shim

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A held pod is not scaled down, neither after being idle nor after a quiet wake.
func TestHeldPodIsNotScaledDown(t *testing.T) {
	nodev1.SetImageBasePath(t.TempDir())
	t.Cleanup(func() { nodev1.SetImageBasePath("/var/lib/zeropod/") })
	require.NoError(t, os.MkdirAll(filepath.Dir(nodev1.HoldPath("uid-1")), 0o700))
	require.NoError(t, os.WriteFile(nodev1.HoldPath("uid-1"), nil, 0o600))

	// no activator and no process: reaching either of them would panic
	c := &Container{context: context.Background(), CheckpointRestore: &sync.Mutex{},
		cfg: &v1.Config{AnnotationConfig: v1.AnnotationConfig{PodUID: "uid-1", ScaleDownDuration: time.Hour}}}
	assert.ErrorIs(t, c.scaleDownIfIdle(c.context, &time.Time{}), errHeld)

	c.quiet.Store(true)
	c.quietCheck()
	t.Cleanup(c.CancelScaleDown)
	assert.True(t, c.quiet.Load(), "a quiet wake stays quiet and is looked at again")
	assert.NotNil(t, c.scaleDownTimer)

	require.NoError(t, os.Remove(nodev1.HoldPath("uid-1")))
	assert.False(t, c.held())
}
