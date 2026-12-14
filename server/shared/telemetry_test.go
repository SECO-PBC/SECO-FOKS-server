// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-snowpack-rpc/rpc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// allowedTelemetryKeys is the complete set of attribute keys server telemetry
// may emit. Adding a key here is a privacy decision: it must never carry a
// user, team, channel or device identifier, or any message metadata.
var allowedTelemetryKeys = map[attribute.Key]bool{
	"rpc.method":              true,
	"rpc.system":              true,
	"resource.name":           true,
	"outcome":                 true,
	"error.code":              true,
	"db.type":                 true,
	"db.kv_shard":             true,
	"db.system.name":          true,
	"db.operation.name":       true,
	"db.response.status_code": true,
	"db.query.text":           true,
	"db.operation.batch.size": true, // statements in one pgx.Batch
	"db.tx.name":              true,
	"db.tx.retries":           true,
	"db.tx.attempt":           true,
	"phase":                   true,
	"op":                      true,
	"status":                  true,
	"result":                  true,
	"rt.fanout.members":       true,
	"merkle.cache.kind":       true, // node or leaf (merkle_read_cache.go)
	// Counts, sizes and waits on the User.sync and merkle paths.
	"merkle.keys":      true, // keys in one merkle lookup
	"sync.calls":       true, // calls in one User.sync batch
	"sync.reply_bytes": true, // encoded size of a batch's answers
	"sync.too_big":     true, // batched calls answered TooBigError
	"sync.queued_ms":   true, // a batched call's wait for a slot
	// seco.client.* (telemetry_client.go): fixed strings from its switches.
	"client.metric":      true,
	"client.platform":    true,
	"client.drop_reason": true,
	"client.app_version": true, // a release, bounded by clientVersionTagCap
	"client.source":      true, // channel opens: memory/warm/cold/offline
}

// A stand-in for user data that must never reach telemetry.
const secretMarker = "SECRET-UID-7f3a9c"

type telemetryHarness struct {
	g      *GlobalContext
	t      *Telemetry
	reader *sdkmetric.ManualReader
	spans  *tracetest.SpanRecorder
}

func newTelemetryHarness(t *testing.T, dbStatement bool) *telemetryHarness {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	tel, err := newTelemetry(mp, tp, dbStatement)
	require.NoError(t, err)
	g := NewGlobalContext(&GlobalContextOpts{Testing: true})
	g.telemetry.p.Store(tel)
	return &telemetryHarness{g: g, t: tel, reader: reader, spans: rec}
}

func (h *telemetryHarness) collect(t *testing.T) metricdata.ResourceMetrics {
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	return rm
}

func findMetric(rm metricdata.ResourceMetrics, name string) *metricdata.Metrics {
	for _, sm := range rm.ScopeMetrics {
		for i := range sm.Metrics {
			if sm.Metrics[i].Name == name {
				return &sm.Metrics[i]
			}
		}
	}
	return nil
}

// metricAttrSets returns every data point's attribute set, for any metric type.
func metricAttrSets(m metricdata.Metrics) []attribute.Set {
	var ret []attribute.Set
	switch d := m.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, p := range d.DataPoints {
			ret = append(ret, p.Attributes)
		}
	case metricdata.Histogram[int64]:
		for _, p := range d.DataPoints {
			ret = append(ret, p.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, p := range d.DataPoints {
			ret = append(ret, p.Attributes)
		}
	case metricdata.Sum[float64]:
		for _, p := range d.DataPoints {
			ret = append(ret, p.Attributes)
		}
	case metricdata.Gauge[int64]:
		for _, p := range d.DataPoints {
			ret = append(ret, p.Attributes)
		}
	}
	return ret
}

// assertPrivate checks every exported metric and span against the key
// allowlist, and that the secret marker appears nowhere.
func (h *telemetryHarness) assertPrivate(t *testing.T) {
	rm := h.collect(t)
	check := func(where string, kv attribute.KeyValue) {
		require.Truef(t, allowedTelemetryKeys[kv.Key], "%s: attribute key %q not in allowlist", where, kv.Key)
		require.NotContainsf(t, kv.Value.String(), secretMarker, "%s: %q leaks user data", where, kv.Key)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			for _, set := range metricAttrSets(m) {
				for _, kv := range set.ToSlice() {
					check("metric "+m.Name, kv)
				}
			}
		}
	}
	for _, s := range h.spans.Ended() {
		for _, kv := range s.Attributes() {
			check("span "+s.Name(), kv)
		}
		require.NotContains(t, s.Name(), secretMarker)
		require.NotContains(t, s.Status().Description, secretMarker)
		for _, ev := range s.Events() {
			require.NotContains(t, ev.Name, secretMarker)
			for _, kv := range ev.Attributes {
				require.NotContains(t, kv.Value.String(), secretMarker)
			}
		}
	}
}

func testProtocol(okH, errH func(ctx context.Context, arg interface{}) (interface{}, error)) rpc.ProtocolV2 {
	return rpc.ProtocolV2{
		Name: "TestProto",
		Methods: map[rpc.Position]rpc.ServeHandlerDescriptionV2{
			0: {Name: "good", ServeHandlerDescription: rpc.ServeHandlerDescription{Handler: okH}},
			1: {Name: "bad", ServeHandlerDescription: rpc.ServeHandlerDescription{Handler: errH}},
		},
	}
}

func TestInstrumentProtocol(t *testing.T) {
	h := newTelemetryHarness(t, false)
	okH := func(ctx context.Context, arg interface{}) (interface{}, error) { return "ok", nil }
	errH := func(ctx context.Context, arg interface{}) (interface{}, error) {
		return nil, core.NotFoundError("user " + secretMarker)
	}
	p := InstrumentProtocol(h.g, testProtocol(okH, errH))

	for range 3 {
		ret, err := p.Methods[0].Handler(context.Background(), secretMarker)
		require.NoError(t, err)
		require.Equal(t, "ok", ret)
	}
	_, err := p.Methods[1].Handler(context.Background(), secretMarker)
	require.Error(t, err)

	rm := h.collect(t)

	dur := findMetric(rm, "foks.rpc.server.duration")
	require.NotNil(t, dur)
	counts := map[string]uint64{}
	for _, dp := range dur.Data.(metricdata.Histogram[float64]).DataPoints {
		m, _ := dp.Attributes.Value("rpc.method")
		o, _ := dp.Attributes.Value("outcome")
		counts[m.AsString()+"/"+o.AsString()] += dp.Count
	}
	require.Equal(t, map[string]uint64{"TestProto.good/ok": 3, "TestProto.bad/error": 1}, counts)

	errs := findMetric(rm, "foks.rpc.server.errors")
	require.NotNil(t, errs)
	dps := errs.Data.(metricdata.Sum[int64]).DataPoints
	require.Len(t, dps, 1)
	code, _ := dps[0].Attributes.Value("error.code")
	require.NotEqual(t, "unknown", code.AsString())
	require.NotEmpty(t, code.AsString())

	// In-flight gauge returns to zero.
	active := findMetric(rm, "foks.rpc.server.active")
	require.NotNil(t, active)
	for _, dp := range active.Data.(metricdata.Sum[int64]).DataPoints {
		require.Zero(t, dp.Value)
	}

	ended := h.spans.Ended()
	require.Len(t, ended, 4)
	require.Equal(t, "TestProto.bad", ended[3].Name())
	require.Equal(t, codes.Error, ended[3].Status().Code)

	h.assertPrivate(t)
}

// Expected answers (per method) keep error.code on the span, but neither the
// span nor the metrics treat them as errors. The same codes on other methods,
// and other codes on the exempt methods, are still errors.
func TestInstrumentProtocolExpectedErrors(t *testing.T) {
	h := newTelemetryHarness(t, false)
	noent := func(ctx context.Context, arg interface{}) (interface{}, error) {
		return nil, core.KVNoentError{Path: proto.KVPath("/" + secretMarker)}
	}
	stale := func(ctx context.Context, arg interface{}) (interface{}, error) {
		return nil, core.KVStaleCacheError{}
	}
	perm := func(ctx context.Context, arg interface{}) (interface{}, error) {
		return nil, core.KVPermssionError{}
	}
	type call struct {
		method string
		h      func(ctx context.Context, arg interface{}) (interface{}, error)
	}
	calls := []call{
		{"kvGet", noent},               // expected
		{"kvGet", stale},               // expected
		{"kvCacheCheck", stale},        // expected
		{"kvGet", perm},                // real error on an exempt method
		{"kvCacheCheck", noent},        // code not exempt for this method
		{"kvPut", stale},               // rejected write
		{"kvGetEncryptedChunk", noent}, // missing data
	}
	methods := map[rpc.Position]rpc.ServeHandlerDescriptionV2{}
	for i, c := range calls {
		methods[rpc.Position(i)] = rpc.ServeHandlerDescriptionV2{
			Name: c.method, ServeHandlerDescription: rpc.ServeHandlerDescription{Handler: c.h},
		}
	}
	p := InstrumentProtocol(h.g, rpc.ProtocolV2{Name: "KVStore", Methods: methods})
	for i := range calls {
		_, err := p.Methods[rpc.Position(i)].Handler(context.Background(), nil)
		require.Error(t, err)
	}

	type key struct{ method, code string }
	ended := h.spans.Ended()
	require.Len(t, ended, len(calls))
	gotSpans := map[key]codes.Code{}
	for _, sp := range ended {
		gotSpans[key{sp.Name(), spanAttr(sp, "error.code").AsString()}] = sp.Status().Code
	}
	require.Equal(t, map[key]codes.Code{
		{"KVStore.kvGet", "KV_NOENT_ERROR"}:               codes.Unset,
		{"KVStore.kvGet", "KV_STALE_CACHE_ERROR"}:         codes.Unset,
		{"KVStore.kvCacheCheck", "KV_STALE_CACHE_ERROR"}:  codes.Unset,
		{"KVStore.kvGet", "KV_PERM_ERROR"}:                codes.Error,
		{"KVStore.kvCacheCheck", "KV_NOENT_ERROR"}:        codes.Error,
		{"KVStore.kvPut", "KV_STALE_CACHE_ERROR"}:         codes.Error,
		{"KVStore.kvGetEncryptedChunk", "KV_NOENT_ERROR"}: codes.Error,
	}, gotSpans)

	rm := h.collect(t)
	dur := findMetric(rm, "foks.rpc.server.duration")
	require.NotNil(t, dur)
	outcomes := map[key]uint64{}
	for _, dp := range dur.Data.(metricdata.Histogram[float64]).DataPoints {
		m, _ := dp.Attributes.Value("rpc.method")
		o, _ := dp.Attributes.Value("outcome")
		outcomes[key{m.AsString(), o.AsString()}] += dp.Count
	}
	require.Equal(t, map[key]uint64{
		{"KVStore.kvGet", "expected"}:            2,
		{"KVStore.kvCacheCheck", "expected"}:     1,
		{"KVStore.kvGet", "error"}:               1,
		{"KVStore.kvCacheCheck", "error"}:        1,
		{"KVStore.kvPut", "error"}:               1,
		{"KVStore.kvGetEncryptedChunk", "error"}: 1,
	}, outcomes)

	errs := findMetric(rm, "foks.rpc.server.errors")
	require.NotNil(t, errs)
	gotErrs := map[key]int64{}
	for _, dp := range errs.Data.(metricdata.Sum[int64]).DataPoints {
		m, _ := dp.Attributes.Value("rpc.method")
		c, _ := dp.Attributes.Value("error.code")
		gotErrs[key{m.AsString(), c.AsString()}] += dp.Value
	}
	require.Equal(t, map[key]int64{
		{"KVStore.kvGet", "KV_PERM_ERROR"}:                1,
		{"KVStore.kvCacheCheck", "KV_NOENT_ERROR"}:        1,
		{"KVStore.kvPut", "KV_STALE_CACHE_ERROR"}:         1,
		{"KVStore.kvGetEncryptedChunk", "KV_NOENT_ERROR"}: 1,
	}, gotErrs)
	h.assertPrivate(t)
}

func TestInstrumentProtocolDisabledIsIdentity(t *testing.T) {
	g := NewGlobalContext(&GlobalContextOpts{Testing: true})
	require.False(t, g.Telemetry().Enabled())
	called := false
	okH := func(ctx context.Context, arg interface{}) (interface{}, error) { called = true; return nil, nil }
	p := InstrumentProtocol(g, testProtocol(okH, okH))
	_, _ = p.Methods[0].Handler(context.Background(), nil)
	require.True(t, called)
}

func TestSQLOp(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT 1":                             "SELECT",
		"\n\t  insert into x values ($1)":      "INSERT",
		"(SELECT a FROM b) UNION SELECT 1":     "SELECT",
		"WITH t AS (SELECT 1) SELECT * FROM t": "WITH",
		"VACUUM":                               "OTHER",
		"":                                     "OTHER",
	} {
		require.Equal(t, want, sqlOp(in), in)
	}
}

func TestPgTracer(t *testing.T) {
	h := newTelemetryHarness(t, false)
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	h.t.InstallPgTracer(cfg, DbTypeRealTime.ToString())
	tr := cfg.ConnConfig.Tracer.(*pgTracer)

	// A parent span, as an RPC would provide.
	ctx, parent := h.t.tracer.Start(context.Background(), "parent")

	q := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT * FROM users WHERE uid=$1", Args: []any{secretMarker}})
	tr.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{})

	q = tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "INSERT INTO t VALUES ($1)", Args: []any{secretMarker}})
	tr.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{
		Code:    "23505",
		Message: `duplicate key value violates unique constraint, uid=` + secretMarker,
	}})

	a := tr.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	time.Sleep(time.Millisecond)
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{})
	parent.End()

	rm := h.collect(t)
	qd := findMetric(rm, "foks.db.query.duration")
	require.NotNil(t, qd)
	require.Len(t, qd.Data.(metricdata.Histogram[float64]).DataPoints, 2)

	qe := findMetric(rm, "foks.db.query.errors")
	require.NotNil(t, qe)
	dp := qe.Data.(metricdata.Sum[int64]).DataPoints[0]
	code, _ := dp.Attributes.Value("db.response.status_code")
	require.Equal(t, "23505", code.AsString())

	require.NotNil(t, findMetric(rm, "foks.db.pool.acquire.duration"))

	var names []string
	for _, s := range h.spans.Ended() {
		names = append(names, s.Name())
		// db_statement is off: no SQL text anywhere on the span.
		for _, kv := range s.Attributes() {
			require.NotContains(t, kv.Value.String(), "FROM users")
		}
	}
	require.ElementsMatch(t, []string{"pg.SELECT", "pg.INSERT", "pg.acquire", "parent"}, names)

	h.assertPrivate(t)
}

// A pgx.Batch is one round trip: one pg.BATCH span and one duration sample,
// with a statement error counted under the statement's own operation.
func TestPgTracerBatch(t *testing.T) {
	h := newTelemetryHarness(t, false)
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	h.t.InstallPgTracer(cfg, DbTypeKVStore.ToString())
	tr := cfg.ConnConfig.Tracer.(*pgTracer)

	ctx, parent := h.t.tracer.Start(context.Background(), "parent")
	var b pgx.Batch
	b.Queue("SELECT version FROM dir WHERE dir_id=$1", secretMarker)
	b.Queue("SELECT version FROM dirent WHERE dirent_id=$1", secretMarker)
	b.Queue("SELECT root_node_version FROM root WHERE party_id=$1", secretMarker)

	bc := tr.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: &b})
	tr.TraceBatchQuery(bc, nil, pgx.TraceBatchQueryData{SQL: b.QueuedQueries[0].SQL})
	pgErr := &pgconn.PgError{Code: "57014", Message: "canceled " + secretMarker}
	tr.TraceBatchQuery(bc, nil, pgx.TraceBatchQueryData{SQL: b.QueuedQueries[1].SQL, Err: pgErr})
	tr.TraceBatchQuery(bc, nil, pgx.TraceBatchQueryData{SQL: b.QueuedQueries[2].SQL, Err: pgErr})
	tr.TraceBatchEnd(bc, nil, pgx.TraceBatchEndData{Err: pgErr})
	// pgx may end a batch twice (SendBatch's early error, then Close).
	tr.TraceBatchEnd(bc, nil, pgx.TraceBatchEndData{Err: pgErr})
	parent.End()

	sp := spanByName(t, h.spans.Ended(), "pg.BATCH")
	require.Equal(t, int64(3), spanAttr(sp, "db.operation.batch.size").AsInt64())
	require.Equal(t, "BATCH", spanAttr(sp, "db.operation.name").AsString())
	require.Equal(t, codes.Error, sp.Status().Code)
	require.Equal(t, "57014", spanAttr(sp, "db.response.status_code").AsString())
	require.Len(t, h.spans.Ended(), 2)

	rm := h.collect(t)
	qd := findMetric(rm, "foks.db.query.duration")
	require.NotNil(t, qd)
	dps := qd.Data.(metricdata.Histogram[float64]).DataPoints
	require.Len(t, dps, 1)
	require.Equal(t, uint64(1), dps[0].Count)
	op, _ := dps[0].Attributes.Value("db.operation.name")
	require.Equal(t, "BATCH", op.AsString())

	qe := findMetric(rm, "foks.db.query.errors")
	require.NotNil(t, qe)
	edps := qe.Data.(metricdata.Sum[int64]).DataPoints
	require.Len(t, edps, 1)
	require.Equal(t, int64(2), edps[0].Value)
	eop, _ := edps[0].Attributes.Value("db.operation.name")
	require.Equal(t, "SELECT", eop.AsString())

	h.assertPrivate(t)
}

func TestPgTracerNoParentNoSpan(t *testing.T) {
	h := newTelemetryHarness(t, false)
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	h.t.InstallPgTracer(cfg, DbTypeUsers.ToString())
	tr := cfg.ConnConfig.Tracer.(*pgTracer)
	q := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tr.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{})
	require.Empty(t, h.spans.Ended())
	require.NotNil(t, findMetric(h.collect(t), "foks.db.query.duration"))
}

// spanByName returns the single ended span with this name.
func spanByName(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	var ret []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.Name() == name {
			ret = append(ret, s)
		}
	}
	require.Lenf(t, ret, 1, "span %q", name)
	return ret[0]
}

func spanAttr(s sdktrace.ReadOnlySpan, k attribute.Key) attribute.Value {
	for _, kv := range s.Attributes() {
		if kv.Key == k {
			return kv.Value
		}
	}
	return attribute.Value{}
}

func TestTxTelemetryAndRTHelpers(t *testing.T) {
	h := newTelemetryHarness(t, false)

	// Without a parent span: metrics only, no root spans.
	bg := NewMetaContext(context.Background(), h.g)
	bm, bgTx := h.t.StartTx(bg, "merkle.poll")
	_, bgAttempt := bgTx.Attempt(bm, 0, false)
	bgAttempt(false, nil)
	bgTx.End(0, nil)
	_, bgHook := bgTx.PostCommit(bm)
	bgHook()
	_, bgWake := h.t.RTWake(bg, "send", 5)
	bgWake()
	require.Empty(t, h.spans.Ended())

	// Under an RPC-style parent, replay the spans RetryTx2 makes for a send
	// whose first COMMIT fails retryably (never reached the server). The
	// real loop is tested in db_retry_test.go.
	pctx, parent := h.t.tracer.Start(context.Background(), "RealTime.rtSend")
	m := NewMetaContext(pctx, h.g)

	tm, tx := h.t.StartTx(m, "realtime.SendMessage")

	am, attemptDone := tx.Attempt(tm, 0, false)
	_, ph := h.t.RTPhase(am, "fanout")
	ph()
	attemptDone(true, nil) // retried

	am, attemptDone = tx.Attempt(tm, 1, false)
	_, ph = h.t.RTPhase(am, "fanout")
	ph()
	attemptDone(false, nil) // committed

	tx.End(1, nil)

	hm, hookDone := tx.PostCommit(tm)
	_, wake := h.t.RTWake(hm, "send", 42)
	wake()
	hookDone()

	// A failed transaction: the attempt's status carries only the SQLSTATE.
	fm, ftx := h.t.StartTx(m, "realtime.MarkRead")
	_, fDone := ftx.Attempt(fm, 0, true)
	pgErr := &pgconn.PgError{Code: "23505", Message: "dup " + secretMarker}
	fDone(false, pgErr)
	ftx.End(0, pgErr)

	// Retries exhausted: the last attempt's retryable failure ends as
	// "exhausted", not "retry".
	xm, xtx := h.t.StartTx(m, "realtime.Exhaust")
	_, xa0 := xtx.Attempt(xm, 0, false)
	xa0(true, nil)
	_, xa1 := xtx.Attempt(xm, 1, true)
	xa1(true, nil)
	xtx.End(1, core.TxRetryError{})

	h.t.RTPollDone(m.Ctx(), 5*time.Millisecond, "timeout")
	h.t.RTReconcile(m.Ctx(), "memory")
	parent.End()

	rm := h.collect(t)
	for _, n := range []string{
		"foks.db.tx.duration", "foks.db.tx.retries", "foks.db.tx.post_commit.duration",
		"foks.rt.phase.duration", "foks.rt.fanout.members",
		"foks.rt.poll.duration", "foks.rt.reconcile",
	} {
		require.NotNil(t, findMetric(rm, n), n)
	}
	retries := findMetric(rm, "foks.db.tx.retries").Data.(metricdata.Sum[int64]).DataPoints[0]
	require.EqualValues(t, 1, retries.Value)

	ended := h.spans.Ended()
	rpc := spanByName(t, ended, "RealTime.rtSend")
	var sendTx sdktrace.ReadOnlySpan
	for _, s := range ended {
		if s.Name() == "db.tx" && spanAttr(s, "db.tx.name").AsString() == "realtime.SendMessage" {
			sendTx = s
		}
	}
	require.NotNil(t, sendTx)
	post := spanByName(t, ended, "db.tx.post_commit")
	wakeSpan := spanByName(t, ended, "rt.wake")
	require.Equal(t, "send", spanAttr(wakeSpan, "op").AsString())
	require.EqualValues(t, 42, spanAttr(wakeSpan, "rt.fanout.members").AsInt64())

	// db.tx and db.tx.post_commit are siblings under the RPC; the wake is
	// under post_commit, not inside the transaction.
	require.Equal(t, rpc.SpanContext().SpanID(), sendTx.Parent().SpanID())
	require.Equal(t, rpc.SpanContext().SpanID(), post.Parent().SpanID())
	require.Equal(t, post.SpanContext().SpanID(), wakeSpan.Parent().SpanID())
	require.False(t, sendTx.EndTime().After(post.StartTime()), "db.tx must end before the hook starts")
	require.EqualValues(t, 1, spanAttr(sendTx, "db.tx.retries").AsInt64())

	// Two attempts under the send tx, with their results; each attempt
	// holds its own phase span.
	results := map[int64]string{}
	for _, s := range ended {
		if s.Name() == "db.tx.attempt" && s.Parent().SpanID() == sendTx.SpanContext().SpanID() {
			results[spanAttr(s, "db.tx.attempt").AsInt64()] = spanAttr(s, "result").AsString()
		}
	}
	require.Equal(t, map[int64]string{0: "retry", 1: "committed"}, results)

	var failed sdktrace.ReadOnlySpan
	for _, s := range ended {
		if s.Name() == "db.tx.attempt" && spanAttr(s, "result").AsString() == "error" {
			failed = s
		}
	}
	require.NotNil(t, failed)
	require.Equal(t, "23505", failed.Status().Description)

	var exhausted sdktrace.ReadOnlySpan
	for _, s := range ended {
		if s.Name() == "db.tx.attempt" && spanAttr(s, "result").AsString() == "exhausted" {
			exhausted = s
		}
	}
	require.NotNil(t, exhausted)
	require.EqualValues(t, 1, spanAttr(exhausted, "db.tx.attempt").AsInt64())
	require.Equal(t, "retries_exhausted", exhausted.Status().Description)

	h.assertPrivate(t)
}

func TestNoopTelemetryIsSafe(t *testing.T) {
	g := NewGlobalContext(&GlobalContextOpts{Testing: true})
	tel := g.Telemetry()
	m := NewMetaContext(context.Background(), g)
	tm, tx := tel.StartTx(m, "x")
	am, attemptDone := tx.Attempt(tm, 0, true)
	require.Equal(t, m.Ctx(), am.Ctx())
	attemptDone(false, nil)
	tx.End(0, nil)
	_, hookDone := tx.PostCommit(tm)
	hookDone()
	_, pdone := tel.RTPhase(m, "lock")
	pdone()
	_, wdone := tel.RTWake(m, "send", 3)
	wdone()
	tel.RTPollDone(m.Ctx(), time.Millisecond, "bumped")
	tel.RTReconcile(m.Ctx(), "full")
	tel.RPCConnOpened(m.Ctx())
	tel.RPCConnClosed(m.Ctx())
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	tel.InstallPgTracer(cfg, "x")
	require.Nil(t, cfg.ConnConfig.Tracer)
	g.ShutdownTelemetry()
	require.False(t, g.Telemetry().Enabled())
}

func TestMethodSampler(t *testing.T) {
	s, problems := newMethodSampler(0, map[string]float64{
		"RealTime.rtSend":  1.0,
		"RealTime.rtGone":  0,
		"not-a-method":     1.0,
		"RealTime.rtWrong": 2,
	})
	require.Len(t, problems, 2)
	require.Contains(t, problems[0], "RealTime.rtWrong")
	require.Contains(t, problems[1], "not-a-method")

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(rec),
		sdktrace.WithSampler(sdktrace.ParentBased(s)),
	)
	tr := tp.Tracer("test")

	// Overridden to 1.0: the root and its child are both recorded.
	ctx, root := tr.Start(context.Background(), "RealTime.rtSend")
	require.True(t, root.IsRecording())
	_, child := tr.Start(ctx, "pg.SELECT")
	require.True(t, child.IsRecording())
	child.End()
	root.End()

	// Default 0, and an explicit 0 override: neither root is recorded, and a
	// child follows its root even though "pg.SELECT" has no override.
	for _, name := range []string{"RealTime.rtPollInbox", "RealTime.rtGone"} {
		ctx, root := tr.Start(context.Background(), name)
		require.False(t, root.IsRecording(), name)
		_, child := tr.Start(ctx, "pg.SELECT")
		require.False(t, child.IsRecording(), name)
		child.End()
		root.End()
	}
	require.Len(t, rec.Ended(), 2)

	// No overrides: identical to the plain ratio sampler.
	all, problems := newMethodSampler(1.0, nil)
	require.Empty(t, problems)
	_, sp := sdktrace.NewTracerProvider(sdktrace.WithSampler(all)).Tracer("t").Start(context.Background(), "User.anything")
	require.True(t, sp.IsRecording())
}

// Telemetry's own queries (the push_outbox probe) are marked so the pgx
// tracer records nothing for them: no metrics and no spans, even under a
// recording parent.
func TestPgTracerSkipsMarkedContext(t *testing.T) {
	h := newTelemetryHarness(t, false)
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	h.t.InstallPgTracer(cfg, DbTypeRealTime.ToString())
	tr := cfg.ConnConfig.Tracer.(*pgTracer)

	pctx, parent := h.t.tracer.Start(context.Background(), "parent")
	ctx := withoutPgTelemetry(pctx)

	q := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	require.Equal(t, ctx, q)
	tr.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{})
	a := tr.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{})
	parent.End()

	rm := h.collect(t)
	require.Nil(t, findMetric(rm, "foks.db.query.duration"))
	require.Nil(t, findMetric(rm, "foks.db.pool.acquire.duration"))
	require.Len(t, h.spans.Ended(), 1, "only the parent span")
}

type capturingServer struct{ got []rpc.ProtocolV2 }

func (c *capturingServer) RegisterV2(p rpc.ProtocolV2) error {
	c.got = append(c.got, p)
	return nil
}

// serveConnection registers protocols through instrumentingRegistrar, so a
// server type's plain srv.RegisterV2(XProtocol(c)) is instrumented without
// opting in.
func TestInstrumentingRegistrar(t *testing.T) {
	h := newTelemetryHarness(t, false)
	okH := func(ctx context.Context, arg interface{}) (interface{}, error) { return "ok", nil }
	srv := &capturingServer{}
	var reg ProtocolRegistrar = instrumentingRegistrar{g: h.g, srv: srv}

	require.NoError(t, reg.RegisterV2(testProtocol(okH, okH)))
	require.Len(t, srv.got, 1)
	ret, err := srv.got[0].Methods[0].Handler(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, "ok", ret)

	rm := h.collect(t)
	require.NotNil(t, findMetric(rm, "foks.rpc.server.duration"))
	require.Len(t, h.spans.Ended(), 1)
	require.Equal(t, "TestProto.good", h.spans.Ended()[0].Name())
}

// With telemetry off (the default), per-transaction instrumentation must not
// allocate: RetryTx2 calls it on every transaction.
func TestDisabledTxTelemetryAllocatesNothing(t *testing.T) {
	g := NewGlobalContext(&GlobalContextOpts{Testing: true})
	tel := g.Telemetry()
	require.False(t, tel.Enabled())
	m := NewMetaContext(context.Background(), g)
	allocs := testing.AllocsPerRun(100, func() {
		tm, tx := tel.StartTx(m, "test.tx")
		am, done := tx.Attempt(tm, 0, false)
		done(false, nil)
		tx.End(0, nil)
		_, hookDone := tx.PostCommit(am)
		hookDone()
	})
	require.Zero(t, allocs)
}

func TestOtelErrorHandlerRateLimits(t *testing.T) {
	type entry struct {
		level      string
		suppressed int
	}
	var log []entry
	now := time.Unix(1000, 0)
	h := &otelErrorHandler{
		warn: func(_ string, kv ...interface{}) {
			log = append(log, entry{"warn", kv[3].(int)})
		},
		debug: func(string, ...interface{}) { log = append(log, entry{"debug", 0}) },
		now:   func() time.Time { return now },
		every: time.Minute,
	}
	boom := errors.New("export failed")

	h.Handle(boom) // first: Warn immediately
	for range 3 {
		now = now.Add(10 * time.Second)
		h.Handle(boom) // within the minute: Debug
	}
	now = now.Add(31 * time.Second) // 61s after the first Warn
	h.Handle(boom)                  // Warn again, reporting 3 suppressed
	now = now.Add(time.Second)
	h.Handle(boom)

	require.Equal(t, []entry{
		{"warn", 0},
		{"debug", 0}, {"debug", 0}, {"debug", 0},
		{"warn", 3},
		{"debug", 0},
	}, log)
}

func TestPgAcquireSpan(t *testing.T) {
	h := newTelemetryHarness(t, false)
	cfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	h.t.InstallPgTracer(cfg, DbTypeUsers.ToString())
	tr := cfg.ConnConfig.Tracer.(*pgTracer)

	// No parent: the wait is a metric only, however long.
	a := tr.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	time.Sleep(2 * pgAcquireSpanMin)
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{})
	require.Empty(t, h.spans.Ended())

	ctx, parent := h.t.tracer.Start(context.Background(), "parent")

	// A quick acquire (an idle connection): no span.
	a = tr.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{})
	require.Empty(t, h.spans.Ended())

	// A wait: a span under the caller's, backdated to the acquire's start.
	before := time.Now()
	a = tr.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	time.Sleep(2 * pgAcquireSpanMin)
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{})
	s := spanByName(t, h.spans.Ended(), "pg.acquire")
	require.Equal(t, parent.SpanContext().SpanID(), s.Parent().SpanID())
	require.Equal(t, DbTypeUsers.ToString(), spanAttr(s, "db.type").AsString())
	require.False(t, s.StartTime().Before(before))
	require.GreaterOrEqual(t, s.EndTime().Sub(s.StartTime()), 2*pgAcquireSpanMin)

	// A failed acquire, however quick: a span with the error class, and no
	// error status (the RPC span carries the failure).
	a = tr.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	tr.TraceAcquireEnd(a, nil, pgxpool.TraceAcquireEndData{Err: context.DeadlineExceeded})
	parent.End()
	var failed sdktrace.ReadOnlySpan
	for _, sp := range h.spans.Ended() {
		if sp.Name() == "pg.acquire" && spanAttr(sp, "db.response.status_code").AsString() != "" {
			failed = sp
		}
	}
	require.NotNil(t, failed)
	require.Equal(t, "deadline", spanAttr(failed, "db.response.status_code").AsString())
	require.Equal(t, codes.Unset, failed.Status().Code)
	h.assertPrivate(t)
}

func TestStep(t *testing.T) {
	h := newTelemetryHarness(t, false)

	// No parent: f runs, no span.
	m := NewMetaContext(context.Background(), h.g)
	ran := false
	require.NoError(t, m.Step("team_loader.init", func(MetaContext) error { ran = true; return nil }))
	require.True(t, ran)
	require.Empty(t, h.spans.Ended())

	ctx, parent := h.t.tracer.Start(context.Background(), "parent")
	m = NewMetaContext(ctx, h.g)
	err := m.Step("team_loader.load_merkle", func(m MetaContext) error {
		// Work inside the step nests under it.
		return m.Step("merkle.mlookup", func(MetaContext) error {
			return core.PermissionError("uid=" + secretMarker)
		})
	})
	require.Error(t, err)
	parent.End()

	outer := spanByName(t, h.spans.Ended(), "team_loader.load_merkle")
	inner := spanByName(t, h.spans.Ended(), "merkle.mlookup")
	require.Equal(t, parent.SpanContext().SpanID(), outer.Parent().SpanID())
	require.Equal(t, outer.SpanContext().SpanID(), inner.Parent().SpanID())
	require.Equal(t, "merkle.mlookup", spanAttr(inner, "resource.name").AsString())
	// error.code only: the RPC span carries the error status.
	require.Equal(t, codes.Unset, inner.Status().Code)
	require.Equal(t, codes.Unset, outer.Status().Code)
	require.Equal(t, "PERMISSION_ERROR", spanAttr(outer, "error.code").AsString())
	require.Equal(t, "PERMISSION_ERROR", spanAttr(inner, "error.code").AsString())
	h.assertPrivate(t)
}

func TestStepDisabledRuns(t *testing.T) {
	g := NewGlobalContext(&GlobalContextOpts{Testing: true})
	g.telemetry.p.Store(newNoopTelemetry())
	m := NewMetaContext(context.Background(), g)
	ran := false
	require.NoError(t, m.Step("x", func(MetaContext) error { ran = true; return nil }))
	require.True(t, ran)
}

// TestObserveCallSyncQueued: a batched call's start delay lands on the span
// of the method it stands in for.
func TestObserveCallSyncQueued(t *testing.T) {
	h := newTelemetryHarness(t, false)
	ctx, parent := h.t.tracer.Start(context.Background(), "User.sync")
	require.NoError(t, h.t.ObserveCall(WithSyncQueued(ctx, 7*time.Millisecond), "TeamLoader.loadTeamChain",
		func(context.Context) error { return nil }))
	require.NoError(t, h.t.ObserveCall(ctx, "User.loadUserChain",
		func(context.Context) error { return nil }))
	parent.End()

	s := spanByName(t, h.spans.Ended(), "TeamLoader.loadTeamChain")
	require.Equal(t, parent.SpanContext().SpanID(), s.Parent().SpanID())
	require.InDelta(t, 7.0, spanAttr(s, "sync.queued_ms").AsFloat64(), 1e-9)
	// No delay on ctx, no attribute.
	u := spanByName(t, h.spans.Ended(), "User.loadUserChain")
	for _, kv := range u.Attributes() {
		require.NotEqual(t, attribute.Key("sync.queued_ms"), kv.Key)
	}
	h.assertPrivate(t)
}
