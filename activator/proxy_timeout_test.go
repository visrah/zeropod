package activator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestProxyContext(t *testing.T) {
	t.Run("positive timeout sets a deadline", func(t *testing.T) {
		ctx, cancel := proxyContext(context.Background(), time.Minute)
		defer cancel()
		_, ok := ctx.Deadline()
		assert.True(t, ok)
	})
	for _, d := range []time.Duration{0, -time.Second} {
		t.Run(d.String()+" has no deadline", func(t *testing.T) {
			ctx, cancel := proxyContext(context.Background(), d)
			defer cancel()
			_, ok := ctx.Deadline()
			assert.False(t, ok)
			cancel()
			assert.Error(t, ctx.Err())
		})
	}
}
