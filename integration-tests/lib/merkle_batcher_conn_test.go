// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"context"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/integration-tests/common"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// TestMerkleBatcherNeedsOneServerConfigConn: the merkle batcher's first poll
// on a fresh env finds hostchain links still processing and dials the merkle
// server, whose TLS handshake resolves SNI through a server-config lookup.
// The batcher used to hold a server-config connection across that dial and
// RPC, so with every other connection taken the handshake, and every other
// user of the pool, waited on it until something else released one. Here all
// but one connection are taken as soon as the env is up, the batcher's first
// poll is given time to reach its dial, and a cold lookup must still finish.
// Fails with the deadline on the old code.
func TestMerkleBatcherNeedsOneServerConfigConn(t *testing.T) {
	// A small pool, so holding all but one of its connections doesn't fill
	// the shared Postgres the rest of the suite uses.
	env := globalTestEnv.Fork(t, common.SetupOpts{
		DbPoolMaxConns: map[shared.DbType]int32{shared.DbTypeServerConfig: 4},
	})
	defer func() {
		_ = env.ShutdownFn()
	}()
	m := env.MetaContext()
	cfg, err := m.G().Config().DbConfig(m.Ctx(), shared.DbTypeServerConfig)
	require.NoError(t, err)
	require.Equal(t, int32(4), cfg.MaxConns)

	for i := int32(0); i < cfg.MaxConns-1; i++ {
		db, err := m.Db(shared.DbTypeServerConfig)
		require.NoError(t, err)
		// Closed, not released: the env never closes its pools, so released
		// connections would stay open for the rest of the suite and starve
		// the shared Postgres of connection slots.
		defer func() {
			_ = db.Hijack().Close(context.Background())
		}()
	}

	// The batcher's first poll starts about half a second after the env is
	// up and its dial a little after that; there is no hook to wait on, and
	// a poll that has already dialed only makes this pass without testing.
	time.Sleep(3 * time.Second)

	mt, cancel := m.WithContextTimeout(5 * time.Second)
	defer cancel()
	res, err := shared.NewHostIDMap().LookupByHostname(mt, proto.Hostname("unknown.example.com"))
	require.NoError(t, err)
	require.Equal(t, m.G().ShortHostID(), res.Short)
}
