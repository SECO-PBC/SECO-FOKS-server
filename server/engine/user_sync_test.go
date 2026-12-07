// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func syncListReply(n int) rem.SyncReply {
	return rem.NewSyncReplyWithTeamlistservertrust(make(rem.LocalTeamList, n))
}

func syncResultSize(t *testing.T, r rem.SyncResult) int {
	b, err := core.EncodeToBytes(&r)
	require.NoError(t, err)
	return len(b)
}

func syncOK(t *testing.T, r rem.SyncResult) bool {
	ok, err := r.GetOk()
	require.NoError(t, err)
	return ok
}

// TestSyncReplyBudget: replies are kept while they fit the budget; errors
// pass through; a reply past it is refused as too big. small and big don't
// both fit, and whichever completes second is the one refused.
func TestSyncReplyBudget(t *testing.T) {
	small, big := syncListReply(1), syncListReply(50)
	smallSz := syncResultSize(t, rem.NewSyncResultWithTrue(small))
	bigSz := syncResultSize(t, rem.NewSyncResultWithTrue(big))

	run := func(budget int, replies []rem.SyncReply, errs []error) []rem.SyncResult {
		return runSyncBatch(context.Background(), len(replies), budget,
			func(_ context.Context, i int) (rem.SyncReply, error) {
				return replies[i], errs[i]
			})
	}
	ret := run(smallSz+bigSz-1,
		[]rem.SyncReply{small, {}, big},
		[]error{nil, core.PermissionError("no"), nil})
	require.False(t, syncOK(t, ret[1]))
	require.Equal(t, proto.StatusCode_PERMISSION_ERROR, ret[1].False().Sc)
	// Exactly one of small and big is kept: whichever completed first. The
	// other is refused as too big.
	require.NotEqual(t, syncOK(t, ret[0]), syncOK(t, ret[2]))
	refused := ret[0]
	if !syncOK(t, ret[2]) {
		refused = ret[2]
	}
	require.Equal(t, proto.StatusCode_KV_TOO_BIG_ERROR, refused.False().Sc)
}

// TestSyncBudgetStopsStartingCalls: a batch of many large calls stops
// starting calls once the budget is spent -- it neither runs nor holds all
// of them -- and answers the rest too big. What it keeps fits the budget.
func TestSyncBudgetStopsStartingCalls(t *testing.T) {
	big := syncListReply(2000)
	bigSz := syncResultSize(t, rem.NewSyncResultWithTrue(big))
	budget := 4*bigSz + bigSz/2
	n := rem.MaxSyncCalls

	var started atomic.Int32
	ret := runSyncBatch(context.Background(), n, budget,
		func(context.Context, int) (rem.SyncReply, error) {
			started.Add(1)
			return big, nil
		})

	kept, used := 0, 0
	for _, r := range ret {
		if syncOK(t, r) {
			kept++
			used += syncResultSize(t, r)
			continue
		}
		require.Equal(t, proto.StatusCode_KV_TOO_BIG_ERROR, r.False().Sc)
	}
	require.Equal(t, 4, kept)
	require.LessOrEqual(t, used, budget)
	// The first refusal ends the starting; at most the calls already in
	// flight then (syncParallelism) still run.
	require.LessOrEqual(t, int(started.Load()), kept+1+syncParallelism)
	require.Less(t, int(started.Load()), n)
}

// A cancelled batch answers the calls it hadn't started with the context's
// error.
func TestSyncBatchCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ret := runSyncBatch(ctx, 3*syncParallelism, rem.MaxSyncReplyBytes,
		func(context.Context, int) (rem.SyncReply, error) {
			return syncListReply(1), nil
		})
	notOK := 0
	for _, r := range ret {
		if !syncOK(t, r) {
			notOK++
		}
	}
	require.Positive(t, notOK)
}

// TestSyncBatchTelemetry: the batch span gets its call count, answer size
// and too-big count, and each call's span its start delay.
func TestSyncBatchTelemetry(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tr := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	small, big := syncListReply(1), syncListReply(50)
	smallSz := syncResultSize(t, rem.NewSyncResultWithTrue(small))
	bigSz := syncResultSize(t, rem.NewSyncResultWithTrue(big))

	ctx, batch := tr.Start(context.Background(), "User.sync")
	runSyncBatch(ctx, 2, smallSz+bigSz-1, func(ctx context.Context, i int) (rem.SyncReply, error) {
		ctx, call := tr.Start(ctx, "call")
		defer call.End()
		markSyncCall(ctx)
		return []rem.SyncReply{small, big}[i], nil
	})
	batch.End()

	attrs := func(name string) []map[attribute.Key]attribute.Value {
		var ret []map[attribute.Key]attribute.Value
		for _, s := range rec.Ended() {
			if s.Name() == name {
				m := map[attribute.Key]attribute.Value{}
				for _, kv := range s.Attributes() {
					m[kv.Key] = kv.Value
				}
				ret = append(ret, m)
			}
		}
		return ret
	}
	b := attrs("User.sync")
	require.Len(t, b, 1)
	require.Equal(t, int64(2), b[0]["sync.calls"].AsInt64())
	require.Equal(t, int64(1), b[0]["sync.too_big"].AsInt64())
	// Whichever of the two finished first was kept.
	kept := b[0]["sync.reply_bytes"].AsInt64()
	require.Contains(t, []int64{int64(smallSz), int64(bigSz)}, kept)
	calls := attrs("call")
	require.Len(t, calls, 2)
	for _, c := range calls {
		require.GreaterOrEqual(t, c["sync.queued_ms"].AsFloat64(), 0.0)
		require.Equal(t, attribute.FLOAT64, c["sync.queued_ms"].Type())
	}

	// A call past the first syncParallelism waits for a slot, and says so.
	rec2 := tracetest.NewSpanRecorder()
	tr2 := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec2)).Tracer("test")
	const hold = 30 * time.Millisecond
	n := syncParallelism + 1
	release := make(chan struct{})
	time.AfterFunc(hold, func() { close(release) })
	runSyncBatch(context.Background(), n, rem.MaxSyncReplyBytes, func(ctx context.Context, i int) (rem.SyncReply, error) {
		ctx, call := tr2.Start(ctx, "call", trace.WithAttributes(attribute.Int("i", i)))
		defer call.End()
		markSyncCall(ctx)
		if i < syncParallelism {
			<-release
		}
		return small, nil
	})
	var late, early int
	for _, s := range rec2.Ended() {
		var i int64
		var q float64
		for _, kv := range s.Attributes() {
			switch kv.Key {
			case "i":
				i = kv.Value.AsInt64()
			case "sync.queued_ms":
				q = kv.Value.AsFloat64()
			}
		}
		if i == int64(syncParallelism) {
			require.GreaterOrEqual(t, q, float64(hold/time.Millisecond))
			late++
		} else {
			require.Less(t, q, float64(hold/time.Millisecond))
			early++
		}
	}
	require.Equal(t, 1, late)
	require.Equal(t, syncParallelism, early)

	// Without a recording span nothing is set and nothing breaks.
	markSyncCall(context.Background())
	require.False(t, trace.SpanFromContext(context.Background()).IsRecording())
}
