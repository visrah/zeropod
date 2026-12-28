package shim

import (
	"context"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	"github.com/stretchr/testify/assert"
)

type waitProcess struct {
	process.Process
	exited chan struct{}
	status int
}

func (p *waitProcess) Wait(ctx context.Context) error {
	select {
	case <-p.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *waitProcess) ExitStatus() int     { return p.status }
func (p *waitProcess) ExitedAt() time.Time { return time.Unix(1, 0) }

// A wait made after a restore must still return once the container exits, even
// though the process it would find then is checkpointed and replaced.
func TestWaitInitAfterRestore(t *testing.T) {
	initial := &waitProcess{exited: make(chan struct{}), status: 3}
	c := &Container{initialProcess: initial, process: &waitProcess{exited: make(chan struct{})}}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		c.process = &waitProcess{exited: make(chan struct{})}
		close(initial.exited)
	}()

	status, _, ok, err := c.WaitInit(ctx)
	assert.True(t, ok)
	assert.NoError(t, err)
	assert.Equal(t, 3, status)

	_, _, ok, _ = (&Container{}).WaitInit(ctx)
	assert.False(t, ok)
}
