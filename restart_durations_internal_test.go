package controls

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestADurationThatIsNotPositiveSelectsItsDefault(t *testing.T) {
	t.Parallel()

	want := restartTimings{
		backoff:       defaultInitialBackoff,
		maxBackoff:    defaultMaxBackoff,
		resetInterval: DefaultRestartResetInterval,
	}

	for _, d := range []time.Duration{0, -1, -time.Hour} {
		require.Equal(t, want, resolveRestartTimings(&RestartPolicy{
			InitialBackoff: d, MaxBackoff: d, RestartResetInterval: d,
		}))
	}

	require.Equal(t, restartTimings{backoff: 1, maxBackoff: 2, resetInterval: 3},
		resolveRestartTimings(&RestartPolicy{InitialBackoff: 1, MaxBackoff: 2, RestartResetInterval: 3}))
}

func TestANegativeHealthCheckIntervalDoesNotSpin(t *testing.T) {
	t.Parallel()

	var polls atomic.Int64

	c := NewController(context.Background())
	c.Register("polled",
		WithStart(func(context.Context) error { return nil }),
		WithStatus(func() error { polls.Add(1); return nil }),
		WithRestartPolicy(RestartPolicy{HealthFailureThreshold: 1, HealthCheckInterval: -time.Second}),
	)
	c.Start()
	time.Sleep(100 * time.Millisecond)
	c.Stop()
	c.Wait()

	require.Zero(t, polls.Load(), "the default interval is far longer than this test")
}
