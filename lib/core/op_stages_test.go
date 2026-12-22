// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpStagesNilIsInert(t *testing.T) {
	var st *RpcStats
	require.NotPanics(t, func() {
		st.AddStage(StageDBWait, time.Second)
	})
	require.Nil(t, st.Stages())

	// Outside a scope the timer is a no-op, and must still be callable.
	require.NotPanics(t, func() {
		TimeStage(context.Background(), StageLoadMe)()
	})
}

func TestOpStagesTotalsLongestFirst(t *testing.T) {
	st := NewRpcStats()
	st.AddStage(StageDBWait, 10*time.Millisecond)
	st.AddStage(StageDBWait, 15*time.Millisecond)
	st.AddStage(StageLoadMe, 40*time.Millisecond)

	require.Equal(t, []OpStageStat{
		{Stage: StageLoadMe, Count: 1, Dur: 40 * time.Millisecond},
		{Stage: StageDBWait, Count: 2, Dur: 25 * time.Millisecond},
	}, st.Stages())

	args := st.LogArgs(time.Second, 0)
	require.Contains(t, args, "stages")
	require.Contains(t, args, "loadMe=1x40ms dbWait=2x25ms")
}

// A stage counts in its own scope and every enclosing one, as RPCs do: an
// outer operation sees the waits of the inner operations it ran.
func TestOpStagesReachEnclosingScopes(t *testing.T) {
	outerCtx, outer := WithRpcStats(context.Background())
	innerCtx, inner := WithRpcStats(outerCtx)

	TimeStage(innerCtx, StageUserLockWait)()
	TimeStage(outerCtx, StageProbeRun)()

	require.Len(t, inner.Stages(), 1)
	require.Equal(t, StageUserLockWait, inner.Stages()[0].Stage)

	got := map[OpStage]int{}
	for _, s := range outer.Stages() {
		got[s.Stage] = s.Count
	}
	require.Equal(t, map[OpStage]int{StageUserLockWait: 1, StageProbeRun: 1}, got)
}

func TestTimeStageMeasuresElapsed(t *testing.T) {
	ctx, st := WithRpcStats(context.Background())
	done := TimeStage(ctx, StageChainRetryWait)
	time.Sleep(5 * time.Millisecond)
	done()
	require.GreaterOrEqual(t, st.Stages()[0].Dur, 5*time.Millisecond)
}
