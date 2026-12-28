package shim

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/pkg/stdio"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProcess struct {
	process.Process
	exitStatus atomic.Int32
}

func (p *fakeProcess) Stdio() stdio.Stdio   { return stdio.Stdio{} }
func (p *fakeProcess) SetExited(status int) { p.exitStatus.Store(int32(status)) }

// newFailingRestoreContainer returns a scaled down container whose bundle has
// no config.json, so every restore attempt fails right away.
func newFailingRestoreContainer(t *testing.T, annotations map[string]string) (*Container, *fakeProcess) {
	cfg, err := v1.NewConfig(t.Context(), &specs.Spec{Annotations: annotations})
	require.NoError(t, err)
	cfg.CapacityRequest = false

	proc := &fakeProcess{}
	proc.exitStatus.Store(-1)
	c := &Container{
		id:                t.Name(),
		Container:         &runc.Container{Bundle: t.TempDir()},
		context:           t.Context(),
		CheckpointRestore: &sync.Mutex{},
		cfg:               cfg,
		metrics:           &v1.ContainerMetrics{},
		events:            make(chan *v1.ContainerStatus, 100),
		process:           proc,
		initialProcess:    proc,
	}
	c.scaledDown.Store(true)
	return c, proc
}

func TestRestoreFailureIsFinal(t *testing.T) {
	c, proc := newFailingRestoreContainer(t, map[string]string{})

	handler := c.restoreHandler(t.Context())
	wg := sync.WaitGroup{}
	for range 10 {
		wg.Go(func() {
			_, err := handler()
			assert.ErrorIs(t, err, ErrRecoveryFailed)
		})
	}
	wg.Wait()

	assert.True(t, c.restoreFailed)
	assert.EqualValues(t, 2, c.metrics.RestoreErrors, "the snapshot is tried twice, by the first caller only")
	assert.EqualValues(t, 1, proc.exitStatus.Load())
}

func TestFailedColdStartIsNotFinal(t *testing.T) {
	c, _ := newFailingRestoreContainer(t, map[string]string{
		v1.DisableCheckpoiningAnnotationKey: "true",
	})

	_, _, err := c.Restore(t.Context())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRecoveryFailed)
	assert.False(t, c.restoreFailed)
}

func TestDisableRedirectsWithRetry(t *testing.T) {
	calls := 0
	err := disableRedirectsWithRetry(context.Background(), func() error {
		calls++
		if calls < 3 {
			return errors.New("busy")
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)

	calls = 0
	err = disableRedirectsWithRetry(context.Background(), func() error {
		calls++
		return errors.New("broken")
	})
	require.Error(t, err)
	assert.Equal(t, 3, calls)
}
