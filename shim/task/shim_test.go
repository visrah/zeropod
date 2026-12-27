package task

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestWaitForShimID(t *testing.T) {
	calls := 0
	id, err := waitForShimID(context.Background(), func() (string, error) {
		if calls++; calls < 3 {
			return "", errors.New("not written yet")
		}
		return "abc", nil
	}, time.Second)
	assert.NoError(t, err)
	assert.Equal(t, "abc", id)

	_, err = waitForShimID(context.Background(), func() (string, error) {
		return "", errors.New("never")
	}, 10*time.Millisecond)
	assert.Error(t, err)
}
