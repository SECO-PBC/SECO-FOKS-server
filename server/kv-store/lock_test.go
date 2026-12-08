// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package kvStore

import (
	"math"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/stretchr/testify/require"
)

// TestNewLockOverrideAfter pins the conversion of the client's lock timeout:
// values up to the cap pass through in milliseconds, and anything larger is
// refused rather than wrapped. proto.DurationMilli.Duration() overflows to a
// negative time.Duration well before math.MaxUint64.
func TestNewLockOverrideAfter(t *testing.T) {
	maxMs := proto.DurationMilli(maxLockOverrideAfter / time.Millisecond)
	for _, ok := range []proto.DurationMilli{0, 1, 60_000, maxMs} {
		got, err := newLockOverrideAfter(ok)
		require.NoError(t, err)
		require.Equal(t, int64(ok), got.ms)
	}
	for _, bad := range []proto.DurationMilli{
		maxMs + 1,
		proto.DurationMilli(math.MaxInt64 / int64(time.Millisecond)),
		math.MaxUint64,
	} {
		_, err := newLockOverrideAfter(bad)
		require.Equal(t, core.BadArgsError("lock timeout too large"), err)
	}
}
