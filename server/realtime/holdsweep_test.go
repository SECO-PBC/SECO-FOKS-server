package realtime

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweepRun drives a holdSweeper through time, one tick per holdSweepInterval.
type sweepRun struct {
	s      holdSweeper
	now    time.Time
	down   bool
	sweeps int
}

func newSweepRun() *sweepRun {
	r := &sweepRun{now: time.Unix(1_000_000, 0)}
	fail := func() error {
		if r.down {
			return errors.New("database down")
		}
		return nil
	}
	r.s = holdSweeper{
		ping: fail,
		sweep: func() (int, error) {
			if err := fail(); err != nil {
				return 0, err
			}
			r.sweeps++
			return 1, nil
		},
	}
	return r
}

// run ticks for d, and returns the sweeps made meanwhile.
func (r *sweepRun) run(d time.Duration) int {
	before := r.sweeps
	for end := r.now.Add(d); r.now.Before(end); r.now = r.now.Add(holdSweepInterval) {
		_, _ = r.s.tick(r.now)
	}
	return r.sweeps - before
}

func TestHoldSweepWaitsALeaseAfterStart(t *testing.T) {
	r := newSweepRun()
	require.Zero(t, r.run(holdLease), "swept before a running holder could renew")
	require.Equal(t, 6, r.run(time.Minute), "then every interval")
}

func TestHoldSweepOneFailureStartsTheLeaseAgain(t *testing.T) {
	r := newSweepRun()
	r.run(holdLease + time.Minute)
	r.down = true
	require.Zero(t, r.run(holdSweepInterval))
	r.down = false
	require.Zero(t, r.run(holdLease))
	require.Equal(t, 1, r.run(holdSweepInterval))
}

// An outage longer than the lease: what counts is when it ended, not when it
// was first noticed.
func TestHoldSweepAfterALongOutage(t *testing.T) {
	for _, outage := range []time.Duration{
		holdLease - holdSweepInterval,
		holdLease,
		2*holdLease - holdSweepInterval,
		3 * holdLease,
	} {
		r := newSweepRun()
		r.run(holdLease + time.Minute)
		r.down = true
		require.Zero(t, r.run(outage))
		r.down = false
		require.Zero(t, r.run(holdLease), "outage of %s", outage)
		require.Equal(t, 1, r.run(holdSweepInterval), "outage of %s", outage)
	}
}

func TestHoldSweepFailureWhileWaiting(t *testing.T) {
	r := newSweepRun()
	r.run(holdLease - time.Minute)
	r.down = true
	r.run(holdSweepInterval)
	r.down = false
	require.Zero(t, r.run(holdLease))
	require.Equal(t, 1, r.run(holdSweepInterval))
}
