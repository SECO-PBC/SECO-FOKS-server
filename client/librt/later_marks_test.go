package librt

import (
	"context"
	"testing"
	"time"

	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/stretchr/testify/require"
)

// requireBlocked asserts nothing arrives on ch for a short while.
func requireBlocked(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("wait returned (%v) with an earlier mark still in flight", err)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestLaterMarksWait(t *testing.T) {
	var l laterMarks
	ctx := context.Background()

	// Nothing in flight: no wait.
	require.NoError(t, l.wait(ctx))

	// A waiter waits for a mark started before it.
	done1 := l.start()
	waited := make(chan error, 1)
	go func() { waited <- l.wait(ctx) }()
	requireBlocked(t, waited)
	done1()
	require.NoError(t, <-waited)

	// A finished mark is no longer waited for.
	require.NoError(t, l.wait(ctx))

	// A waiter gives up when its context ends.
	done2 := l.start()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, l.wait(cctx), context.Canceled)
	done2()
}

// TestLaterMarksWaitNotStarved: a waiter waits only for the marks in flight
// when it began, not for ones started after.
func TestLaterMarksWaitNotStarved(t *testing.T) {
	var l laterMarks
	ctx := context.Background()

	doneA := l.start()
	snap := l.snapshot() // what wait takes on entry: {A}
	doneB := l.start()
	defer doneB()
	doneA()
	require.NoError(t, waitFor(ctx, snap))
}

func TestReadFloors(t *testing.T) {
	var f readFloors
	var a, b proto.RTChannelID
	a[0], b[0] = 1, 2

	// No floor: nothing to raise the row by.
	require.Equal(t, proto.RTMsgSeq(0), f.above(a, 3))

	// A floor ahead of the synced row raises it; the max of raises wins.
	f.raise(a, 5)
	f.raise(a, 4)
	require.Equal(t, proto.RTMsgSeq(5), f.above(a, 3))
	require.Equal(t, proto.RTMsgSeq(0), f.above(b, 3))

	// Once the row catches up, the floor is dropped for good.
	require.Equal(t, proto.RTMsgSeq(0), f.above(a, 5))
	require.Equal(t, proto.RTMsgSeq(0), f.above(a, 1))

	// A rejected mark retracts its floor, but not one raised past it since.
	f.raise(a, 7)
	f.retract(a, 6)
	require.Equal(t, proto.RTMsgSeq(7), f.above(a, 1))
	f.retract(a, 7)
	require.Equal(t, proto.RTMsgSeq(0), f.above(a, 1))
}
