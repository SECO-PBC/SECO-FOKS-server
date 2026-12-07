// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package merkle

import "go.opentelemetry.io/otel/trace"

const traceScope = "github.com/foks-proj/go-foks/lib/merkle"

// rlockTraced takes the engine's read lock. Under a sampled span it records
// the wait as a merkle.rlock span: the batcher holds the write lock for the
// whole of each insert transaction, and a waiting writer also holds off new
// readers, so a lookup can stall here without running a single query. The
// span comes from the caller's tracer provider, so this package needs no
// telemetry setup of its own, and does nothing when the server has none.
func (e *Engine) rlockTraced(m MetaContext) {
	parent := trace.SpanFromContext(m.Ctx())
	if !parent.IsRecording() {
		e.RLock()
		return
	}
	_, span := parent.TracerProvider().Tracer(traceScope).Start(m.Ctx(), "merkle.rlock")
	e.RLock()
	span.End()
}
