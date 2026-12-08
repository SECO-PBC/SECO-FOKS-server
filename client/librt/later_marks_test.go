package librt

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLaterMarksWait(t *testing.T) {
	var l laterMarks
	ctx := context.Background()

	// Nothing in flight: no wait.
	require.NoError(t, l.wait(ctx))

	// A waiter waits for a mark started before it.
	done1 := l.start()
	waited := make(chan error, 1)
	go func() { waited <- l.wait(ctx) }()

	select {
	case <-waited:
		t.Fatal("wait returned with an earlier mark still in flight")
	case <-time.After(20 * time.Millisecond):
	}
	done1()
	require.NoError(t, <-waited)

	// A finished mark is no longer waited for.
	require.NoError(t, l.wait(ctx))

	// A waiter gives up when its context ends.
	done2 := l.start()
	defer done2()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, l.wait(cctx), context.Canceled)
}
