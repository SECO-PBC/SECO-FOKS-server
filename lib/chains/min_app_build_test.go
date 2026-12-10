// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package chains

import (
	"errors"
	"testing"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-snowpack-rpc/rpc"
	"github.com/stretchr/testify/require"
)

func TestMinAppBuildAnswer(t *testing.T) {
	// A missing method arrives as a Status and is decoded back into the
	// typed error, as it is on the wire.
	notFound := core.StatusToError(core.ErrorToStatus(
		rpc.NewMethodV2NotFoundError(0, 200, "minAppBuild"),
	))
	other := errors.New("boom")

	for _, tc := range []struct {
		name string
		n    uint64
		err  error
		want uint64
		werr error
	}{
		{"value", 42, nil, 42, nil},
		{"zero", 0, nil, 0, nil},
		{"old server", 0, notFound, 0, nil},
		{"other error", 0, other, 0, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := minAppBuildAnswer(tc.n, tc.err)
			require.Equal(t, tc.want, got)
			require.ErrorIs(t, err, tc.werr)
		})
	}
}

func TestFetchMinAppBuildNeedsAddr(t *testing.T) {
	d := &DiscoveryMgr{}
	_, err := d.FetchMinAppBuild(nil, proto.TCPAddr(""))
	require.ErrorIs(t, err, core.MissingHostError{})
}
