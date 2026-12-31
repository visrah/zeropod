package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/containerd/log"
	"github.com/containernetworking/plugins/pkg/ns"
)

// A peek port lets a controller read from a container without keeping it awake or
// waking it: while the container runs, a connection is forwarded to the real port from
// inside the pod's network namespace (localhost traffic is not tracked as activity);
// while it is scaled down, the connection is closed at once. A caller can rely on that
// hang-up: nothing can have changed since the container went to sleep, because any
// client that could change it would have woken it.
// So a sleeping container is the only reason to hang up without having been asked:
// every other problem leaves the caller to time out.

// maxPeekConns bounds the forwarded connections of one peek port.
const maxPeekConns = 128

// peekStall is how long a caller is left waiting when the container can't be dialled.
const peekStall = 10 * time.Second

type peeker struct {
	asleep func() bool
	dial   func(context.Context) (net.Conn, error)
}

func (p peeker) serve(ctx context.Context, ln net.Listener) {
	slots := make(chan struct{}, maxPeekConns)
	for {
		// taken before accepting: a caller beyond the limit waits, it is not hung up on
		slots <- struct{}{}
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { <-slots }()
			p.forward(ctx, conn)
		}()
	}
}

func (p peeker) forward(ctx context.Context, client net.Conn) {
	defer client.Close()
	if p.asleep() {
		return
	}
	server, err := p.dial(ctx)
	if err != nil {
		log.G(ctx).WithError(err).Debug("peek: dialing the container")
		_ = client.SetReadDeadline(time.Now().Add(peekStall))
		_, _ = io.Copy(io.Discard, client)
		return
	}
	defer server.Close()
	gone := make(chan struct{}) // closed when nothing more comes from the caller
	go func() {
		defer close(gone)
		defer server.Close()
		// nothing may be sent into a container that has since gone to sleep
		_, err := io.Copy(server, whileAwake{client, p.asleep})
		if errors.Is(err, errAsleep) {
			_ = client.Close()
			return
		}
		// the container stopped taking data: that is no reason to hang up
		_, _ = io.Copy(io.Discard, client)
	}()
	answered, _ := io.Copy(client, server)
	// A container that closes without a word (at its client limit, restarting)
	// is not asleep: let the caller time out.
	if answered == 0 && !p.asleep() {
		select {
		case <-gone:
		case <-time.After(peekStall):
		}
	}
	_ = client.Close()
	<-gone
}

type whileAwake struct {
	r      io.Reader
	asleep func() bool
}

var errAsleep = errors.New("container is scaled down")

func (w whileAwake) Read(b []byte) (int, error) {
	n, err := w.r.Read(b)
	if w.asleep() {
		return 0, errAsleep
	}
	return n, err
}

// startPeekPorts listens on the configured peek ports inside the pod's network namespace.
func (c *Container) startPeekPorts(ctx context.Context) error {
	for peek, target := range c.cfg.PeekPorts {
		var ln net.Listener
		if err := c.netNS.Do(func(ns.NetNS) error {
			var err error
			ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf(":%d", peek))
			return err
		}); err != nil {
			return fmt.Errorf("listening on peek port %d: %w", peek, err)
		}
		c.peekListeners = append(c.peekListeners, ln)
		p := peeker{
			asleep: func() bool { return c.ScaledDown() || c.scalingDown.Load() || c.stopping.Load() },
			dial: func(ctx context.Context) (conn net.Conn, err error) {
				// the socket stays in the namespace it was created in
				err = c.netNS.Do(func(ns.NetNS) error {
					d := net.Dialer{Timeout: 2 * time.Second}
					conn, err = d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", target))
					return err
				})
				return conn, err
			},
		}
		go p.serve(ctx, ln)
	}
	return nil
}

func (c *Container) stopPeekPorts() {
	for _, ln := range c.peekListeners {
		_ = ln.Close()
	}
	c.peekListeners = nil
}
