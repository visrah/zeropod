package shim

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPeekForwardsOnlyWhileAwake(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer backend.Close()
	var dials atomic.Int32
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()

	front, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer front.Close()
	var asleep atomic.Bool
	p := peeker{asleep: asleep.Load, dial: func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", backend.Addr().String())
	}}
	go p.serve(context.Background(), front)

	ask := func() (string, error) {
		conn, err := net.Dial("tcp", front.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, _ = conn.Write([]byte("ping"))
		buf := make([]byte, 4)
		_, err = io.ReadFull(conn, buf)
		return string(buf), err
	}

	got, err := ask()
	require.NoError(t, err)
	assert.Equal(t, "ping", got)

	// a connection that was open before the container slept carries nothing into it
	old, err := net.Dial("tcp", front.Addr().String())
	require.NoError(t, err)
	defer old.Close()
	require.NoError(t, old.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = old.Write([]byte("ping"))
	require.NoError(t, err)
	_, err = io.ReadFull(old, make([]byte, 4))
	require.NoError(t, err)
	asleep.Store(true)
	_, _ = old.Write([]byte("late"))
	n, err := old.Read(make([]byte, 4))
	assert.Zero(t, n, "late bytes must not reach the container")
	require.Error(t, err)
	asleep.Store(false)

	asleep.Store(true)
	_, err = ask()
	require.Error(t, err, "a sleeping container must hang up")
	var ne net.Error
	assert.False(t, errors.As(err, &ne) && ne.Timeout(), "it must hang up at once, not time out: %v", err)
	assert.EqualValues(t, 2, dials.Load(), "a sleeping container must not be dialled")
}

// A container that closes without a word while awake is not asleep.
func TestPeekDoesNotHangUpWhenTheContainerDoes(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer backend.Close()
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer front.Close()
	p := peeker{asleep: func() bool { return false }, dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", backend.Addr().String())
	}}
	go p.serve(context.Background(), front)
	for range 20 {
		conn, err := net.Dial("tcp", front.Addr().String())
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(50*time.Millisecond)))
		_, _ = conn.Write([]byte("hello"))
		_, err = conn.Read(make([]byte, 1))
		var ne net.Error
		require.True(t, errors.As(err, &ne) && ne.Timeout(), "got %v", err)
		_ = conn.Close()
	}
}

// A caller must not mistake a failed dial for sleep: it is left to time out.
func TestPeekDoesNotHangUpWhenTheDialFails(t *testing.T) {
	front, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer front.Close()
	p := peeker{asleep: func() bool { return false }, dial: func(context.Context) (net.Conn, error) {
		return nil, errors.New("refused")
	}}
	go p.serve(context.Background(), front)
	conn, err := net.Dial("tcp", front.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(500*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	var ne net.Error
	require.True(t, errors.As(err, &ne) && ne.Timeout(), "got %v", err)
}
