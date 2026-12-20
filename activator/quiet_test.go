package activator

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHookForQuietPorts(t *testing.T) {
	normal := func() (int, error) { return 1, nil }
	quiet := func() (int, error) { return 2, nil }
	s := &Server{restoreHook: normal}
	QuietRestore([]uint16{8000}, quiet)(s)

	for port, want := range map[uint16]int{8000: 2, 5432: 1} {
		got, err := s.hookFor(port)()
		assert.NoError(t, err)
		assert.Equal(t, want, got, "port %d", port)
	}
}
