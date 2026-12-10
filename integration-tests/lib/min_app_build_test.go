// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"testing"
	"time"

	"github.com/foks-proj/go-foks/integration-tests/common"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// The probe service answers the configured minimum app build, and 0 when the
// config sets none -- to a client that has not signed in.
func TestMinAppBuild(t *testing.T) {
	env := globalTestEnv.Fork(t, common.SetupOpts{MerklePollWait: time.Hour})
	defer func() { _ = env.ShutdownFn() }()
	m := env.MetaContext()

	cm, clean := makeCliMetaContext(t)
	defer clean()
	_, rootCAs, err := m.G().Config().ProbeRootCAs(m.Ctx())
	require.NoError(t, err)
	cm.G().Cfg().TestSetProbeRootCAs(rootCAs)

	addr := proto.TCPAddr(env.ProbeSrv().ListenerAddr().String())
	fetch := func() uint64 {
		mc, cancel := cm.WithContextTimeout(10 * time.Second)
		defer cancel()
		n, err := cm.G().DiscoveryMgr().FetchMinAppBuild(mc, addr)
		require.NoError(t, err)
		return n
	}

	cfg, ok := m.G().Config().(*shared.ConfigJSonnet)
	require.True(t, ok)
	prev := cfg.Data.Client
	defer func() { cfg.Data.Client = prev }()

	cfg.Data.Client = nil
	require.Equal(t, uint64(0), fetch())

	cfg.Data.Client = &shared.ClientConfigJSON{MinAppBuild_: 112}
	require.Equal(t, uint64(112), fetch())

	// A lower value replaces a higher one: the server says what it says now.
	cfg.Data.Client = &shared.ClientConfigJSON{MinAppBuild_: 90}
	require.Equal(t, uint64(90), fetch())
}
