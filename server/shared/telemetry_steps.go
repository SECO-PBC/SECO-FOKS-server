// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Step runs f, one step of a handler, as a child span named name. A trace
// then shows where a handler spends its time between queries: CPU work,
// waits and calls to other services are otherwise only gaps in the parent.
// name must be a fixed string (it is the span name and resource), never a
// value derived from the request. f can add attributes from the allowlist
// with trace.SpanFromContext(m.Ctx()).SetAttributes.
//
// Without a sampled parent no span is made and f just runs.
func (t *Telemetry) Step(m MetaContext, name string, f func(m MetaContext) error) error {
	if !t.Enabled() {
		return f(m)
	}
	ctx, span := t.childSpan(m.Ctx(), name,
		trace.WithAttributes(attribute.String("resource.name", name)))
	err := f(m.WithContext(ctx))
	if err != nil {
		// The status code only; raw error strings can echo user data.
		code := statusCodeName(err)
		span.SetAttributes(attribute.String("error.code", code))
		span.SetStatus(codes.Error, code)
	}
	span.End()
	return err
}

// Step is MetaContext shorthand for G().Telemetry().Step.
func (m MetaContext) Step(name string, f func(m MetaContext) error) error {
	return m.G().Telemetry().Step(m, name, f)
}
