package controls_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/phpboyscout/go/controls"
)

func stopWithin(t *testing.T, g *controls.Generational[*run], budget time.Duration) error {
	t.Helper()

	require.NoError(t, g.Start(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	return g.Stop(ctx)
}

func TestAReleaseThatFailsAtOnceWaitsOutItsAttempt(t *testing.T) {
	t.Parallel()

	var (
		calls atomic.Int64
		well  atomic.Bool
	)

	errDown := errors.New("dependency down")
	g := &controls.Generational[*run]{
		Build: build,
		Release: func(context.Context, *run) error {
			calls.Add(1)

			if well.Load() {
				return nil
			}

			return errDown
		},
		ReleaseAttempt: 50 * time.Millisecond,
	}

	err := stopWithin(t, g, 220*time.Millisecond)
	require.ErrorIs(t, err, controls.ErrStopTimeout)
	require.ErrorIs(t, err, errDown, "the operator needs the cause, not only the timeout")
	require.LessOrEqual(t, calls.Load(), int64(5), "one call for each 50ms of the 220ms")

	well.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, g.Start(ctx), "the disposer is still trying, so a release that recovers lets Start through")
}

func TestAPanicInReleaseIsAFailedAttempt(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64

	g := &controls.Generational[*run]{
		Build: build,
		Release: func(context.Context, *run) error {
			if calls.Add(1) == 1 {
				panic("release bug")
			}

			return nil
		},
		ReleaseAttempt: 20 * time.Millisecond,
	}

	require.NoError(t, stopWithin(t, g, 5*time.Second))
	require.Equal(t, int64(2), calls.Load())
}

func TestStopReportsAPanicInRelease(t *testing.T) {
	t.Parallel()

	g := &controls.Generational[*run]{
		Build:          build,
		Release:        func(context.Context, *run) error { panic("release bug") },
		ReleaseAttempt: 20 * time.Millisecond,
	}

	err := stopWithin(t, g, 50*time.Millisecond)
	require.ErrorIs(t, err, controls.ErrStopTimeout)
	require.ErrorIs(t, err, controls.ErrPanicked)
	require.ErrorContains(t, err, "release bug")
}

func TestALosingStartReportsAPanicInRelease(t *testing.T) {
	t.Parallel()

	var (
		g     *controls.Generational[*run]
		depth atomic.Int64
	)

	g = &controls.Generational[*run]{
		Build: func(ctx context.Context) (*run, error) {
			// The outer Start loses to the one its own Build runs.
			if depth.Add(1) == 1 {
				return &run{}, g.Start(ctx)
			}

			return &run{}, nil
		},
		Release: func(context.Context, *run) error { panic("release bug") },
	}

	err := g.Start(context.Background())
	require.ErrorIs(t, err, controls.ErrGenerationRunning)
	require.ErrorIs(t, err, controls.ErrPanicked)
}
