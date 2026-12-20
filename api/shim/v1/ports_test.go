package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParsePortList(t *testing.T) {
	ports, err := parsePortList("8000, 9000")
	assert.NoError(t, err)
	assert.Equal(t, []uint16{8000, 9000}, ports)

	none, err := parsePortList("")
	assert.NoError(t, err)
	assert.Empty(t, none)

	_, err = parsePortList("http")
	assert.Error(t, err)
}
