package resolver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNextRetry(t *testing.T) {
	before := time.Now()
	next := NextRetry(2 * time.Second)
	require.NotNil(t, next)
	require.True(t, !next.Before(before.Add(2*time.Second)))
	require.True(t, next.Before(before.Add(3*time.Second)))

	fallback := NextRetry(0)
	require.NotNil(t, fallback)
	require.True(t, !fallback.Before(before.Add(time.Second)))
}
