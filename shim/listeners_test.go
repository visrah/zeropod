package shim

import (
	"testing"

	"github.com/laravel/zeropod/activator"
	"github.com/laravel/zeropod/activator/reuse"
	"github.com/stretchr/testify/assert"
)

func TestWithMissingPorts(t *testing.T) {
	lns := activator.Listeners{{Port: 80, Network: activator.NetworkTCP4}}
	got := (&Container{}).withMissingPorts(lns, 80, 9000)
	assert.Equal(t, []uint16{80, 9000}, got.Ports())
	assert.Equal(t, activator.NetworkTCP4, got[0].Network, "what the app listened on is kept")

	c := &Container{activator: &reuse.Activator{}}
	assert.Equal(t, []uint16{80}, c.withMissingPorts(lns, 80, 9000).Ports(), "wake fails on a port nothing listens on")
}
