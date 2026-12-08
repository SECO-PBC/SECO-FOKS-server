// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StepName names a Step span. It becomes the span name and resource, so it
// must be a fixed string: write it as a constant. Being its own type, a
// plain string variable (one built from a request, say) doesn't compile as
// one, as with TxName.
type StepName string

// Step runs f, one step of a handler, as a child span named name. A trace
// then shows where a handler spends its time between queries: CPU work,
// waits and calls to other services are otherwise only gaps in the parent.
// f can add attributes from the allowlist with
// trace.SpanFromContext(m.Ctx()).SetAttributes.
//
// A failed step carries error.code but not an error status. The RPC span
// already has that, and the steps around a failure would otherwise each be
// another error span, all of which Datadog indexes (see expectedRPCErrors).
//
// Without a sampled parent no span is made and f just runs.
func (t *Telemetry) Step(m MetaContext, name StepName, f func(m MetaContext) error) error {
	if !t.Enabled() {
		return f(m)
	}
	ctx, span := t.childSpan(m.Ctx(), string(name),
		trace.WithAttributes(attribute.String("resource.name", string(name))))
	err := f(m.WithContext(ctx))
	if err != nil {
		// The status code only; raw error strings can echo user data.
		span.SetAttributes(attribute.String("error.code", statusCodeName(err)))
	}
	span.End()
	return err
}

// Step is MetaContext shorthand for G().Telemetry().Step.
func (m MetaContext) Step(name StepName, f func(m MetaContext) error) error {
	return m.G().Telemetry().Step(m, name, f)
}

type syncQueuedKey struct{}

// WithSyncQueued records on ctx how long after its User.sync batch began a
// batched call started. ObserveCall puts it on the call's span as
// sync.queued_ms.
func WithSyncQueued(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, syncQueuedKey{}, d)
}

// SyncQueued is what WithSyncQueued put on ctx, if anything.
func SyncQueued(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(syncQueuedKey{}).(time.Duration)
	return d, ok
}
