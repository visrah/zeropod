package shim

import (
	"testing"
	"time"

	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoppingContainerIsNeverWoken(t *testing.T) {
	c, proc := newFailingRestoreContainer(t, map[string]string{})
	c.MarkStopping()

	_, err := c.restoreHandler(t.Context())()
	assert.ErrorIs(t, err, ErrNotAttempted)
	assert.EqualValues(t, -1, proc.exitStatus.Load(), "must not be exited")
	assert.Zero(t, c.metrics.RestoreErrors)
}

// After a failed checkpoint or restore the container must never be scaled down
// again, as that would be done by killing it.
func TestFallbackStaysAwake(t *testing.T) {
	c, _ := newFailingRestoreContainer(t, map[string]string{})
	c.scaledDown.Store(false)
	c.disableCheckpointing()

	require.NoError(t, c.scaleDown(t.Context()))
	assert.False(t, c.ScaledDown())
	c.scheduleScaleDownIn(time.Millisecond)
	assert.Nil(t, c.scaleDownTimer)
}

func TestRestoreCPUBoostIsCapped(t *testing.T) {
	c, _ := newFailingRestoreContainer(t, map[string]string{v1.RestoreCPUBoostAnnotationKey: "1h"})
	assert.Equal(t, 30*time.Second, c.cfg.RestoreCPUBoost)
}
