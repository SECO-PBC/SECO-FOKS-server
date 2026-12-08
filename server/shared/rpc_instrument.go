// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-snowpack-rpc/rpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// InstrumentProtocol wraps every handler in p with a server span, a latency
// histogram, an in-flight gauge and an error counter, labelled by
// "<Protocol>.<method>". We wrap at registration because the snowpack RPC
// library's own instrumentation/log hooks see an empty method name for V2
// protocols on the server side.
//
// The RPC wire format carries no trace context, so each call is a root span
// within its service; spans are not linked across services.
//
// When telemetry is disabled p is returned unchanged (zero overhead).
func InstrumentProtocol(g *GlobalContext, p rpc.ProtocolV2) rpc.ProtocolV2 {
	t := g.Telemetry()
	if !t.Enabled() {
		return p
	}
	methods := make(map[rpc.Position]rpc.ServeHandlerDescriptionV2, len(p.Methods))
	for pos, d := range p.Methods {
		d.Handler = t.wrapRPC(p.Name+"."+d.Name, d.Handler)
		methods[pos] = d
	}
	p.Methods = methods
	return p
}

// instrumentingRegistrar is the ProtocolRegistrar serveConnection hands to
// each server type: every protocol registered through it is instrumented.
type instrumentingRegistrar struct {
	g   *GlobalContext
	srv interface{ RegisterV2(rpc.ProtocolV2) error }
}

func (r instrumentingRegistrar) RegisterV2(p rpc.ProtocolV2) error {
	return r.srv.RegisterV2(InstrumentProtocol(r.g, p))
}

func (t *Telemetry) wrapRPC(
	method string,
	h func(ctx context.Context, arg interface{}) (interface{}, error),
) func(ctx context.Context, arg interface{}) (interface{}, error) {
	methodAttr := attribute.String("rpc.method", method)
	methodOpt := metric.WithAttributes(methodAttr)
	okOpt := metric.WithAttributes(methodAttr, attribute.String("outcome", "ok"))
	errOutcome := attribute.String("outcome", "error")
	expectedOpt := metric.WithAttributes(methodAttr, attribute.String("outcome", "expected"))
	expected := expectedRPCErrors[method]
	inst := t.inst

	return func(ctx context.Context, arg interface{}) (ret interface{}, err error) {
		start := time.Now()
		inst.rpcActive.Add(ctx, 1, methodOpt)
		ctx, span := t.tracer.Start(ctx, method,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				methodAttr,
				attribute.String("rpc.system", "snowpack"),
				// Datadog uses resource.name to group spans in APM.
				attribute.String("resource.name", method),
			),
		)
		// Deferred so every return path records the call. Handler panics
		// aren't recovered (here, in serveConnection, or by snowpack-rpc):
		// they crash the process before anything is exported, so panics
		// show up as container restarts, not as RPC errors.
		defer func() {
			elapsed := ms(time.Since(start))
			inst.rpcActive.Add(ctx, -1, methodOpt)
			if err == nil {
				inst.rpcDuration.Record(ctx, elapsed, okOpt)
				span.End()
				return
			}
			code := statusCodeName(err)
			// Only the status code: raw error strings can echo user data.
			span.SetAttributes(attribute.String("error.code", code))
			if expected[code] {
				inst.rpcDuration.Record(ctx, elapsed, expectedOpt)
			} else {
				inst.rpcDuration.Record(ctx, elapsed, metric.WithAttributes(methodAttr, errOutcome))
				inst.rpcErrors.Add(ctx, 1, metric.WithAttributes(methodAttr, attribute.String("error.code", code)))
				span.SetStatus(codes.Error, code)
			}
			span.End()
		}()
		return h(ctx, arg)
	}
}

// ObserveCall records f, a call made inside another RPC (one of User.sync's
// batched loads), as the RPC it stands in for: its own span, latency, and
// error or expected-error counts under method. A batched load then shows in
// telemetry as the standalone call would, rather than vanishing into a
// successful batch. If ctx carries a start delay (WithSyncQueued), the span
// gets it as sync.queued_ms.
func (t *Telemetry) ObserveCall(ctx context.Context, method string, f func(context.Context) error) error {
	if t == nil || !t.Enabled() {
		return f(ctx)
	}
	h := t.wrapRPC(method, func(ctx context.Context, _ interface{}) (interface{}, error) {
		if d, ok := SyncQueued(ctx); ok {
			trace.SpanFromContext(ctx).SetAttributes(attribute.Float64("sync.queued_ms", ms(d)))
		}
		return nil, f(ctx)
	})
	_, err := h(ctx, nil)
	return err
}

// expectedRPCErrors maps a method to the status codes that answer the
// request rather than report a failure: "no such key" or "your cache is
// stale" from a kvGet, "your cache is stale" from kvCacheCheck. The same
// codes stay real errors on other methods: KV_STALE_CACHE_ERROR on a write
// (it comes from the version-vector check every KV request runs) means the
// write was rejected, and KV_NOENT_ERROR on e.g. kvGetEncryptedChunk means
// data is missing.
//
// Expected answers keep error.code on their spans but are not marked as
// errors, so they don't inflate APM error rates or fill Datadog's error
// retention filter (on staging they were ~50k indexed spans an hour, nearly
// all of the indexed-span bill). In the metrics they are recorded as
// outcome=expected and left out of foks.rpc.server.errors: on staging they
// were ~99% of that counter, which hid the real failures. A separate
// outcome keeps their rate visible and keeps fast misses out of the
// outcome=ok latency distribution.
var expectedRPCErrors = map[string]map[string]bool{
	"KVStore.kvGet": {
		"KV_NOENT_ERROR":       true,
		"KV_STALE_CACHE_ERROR": true,
	},
	"KVStore.kvCacheCheck": {
		"KV_STALE_CACHE_ERROR": true,
	},
	// Fork-only (docs/client-analytics.md): a client over its rate, or a
	// batch the bridge should have split, is the client's problem.
	"User.reportClientAnalytics": {
		"RATE_LIMIT_ERROR": true,
		"BAD_ARGS_ERROR":   true,
	},
}

// statusCodeName maps an error to its proto status code name, a small
// closed set that is safe to use as a metric label.
func statusCodeName(err error) string {
	st := core.ErrorToStatus(err)
	if s, ok := proto.StatusCodeRevMap[st.Sc]; ok {
		return s
	}
	return "unknown"
}

// RPCConnOpened / RPCConnClosed track open client connections.
func (t *Telemetry) RPCConnOpened(ctx context.Context) { t.inst.rpcConns.Add(ctx, 1) }
func (t *Telemetry) RPCConnClosed(ctx context.Context) { t.inst.rpcConns.Add(ctx, -1) }
