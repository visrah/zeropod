package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParsePeekPorts(t *testing.T) {
	got, err := parsePeekPorts("6380=6379", []uint16{6379})
	assert.NoError(t, err)
	assert.Equal(t, map[uint16]uint16{6380: 6379}, got)
	got, err = parsePeekPorts("", nil)
	assert.NoError(t, err)
	assert.Nil(t, got)
	for _, bad := range []string{"6380", "x=6379", "0=6379", "6379=6379", "6379=6380", "70000=1"} {
		_, err := parsePeekPorts(bad, []uint16{6379})
		assert.Error(t, err, bad)
	}
}
