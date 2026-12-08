// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/integration-tests/common"
	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// TestMerkleBatcherNeedsOneServerConfigConn: when the merkle batcher finds
// processing hostchain links it calls the merkle server, dialing it on a cold
// client, and that TLS handshake resolves SNI through a server-config lookup.
// The batcher used to hold a server-config connection across that call, so
// with every other connection taken, the handshake (and every other user of
// the pool) waited on it until something else released one.
//
// The batcher's hook stops its first such poll just before the call, which
// can only happen once processing links exist. All but one connection are
// taken there, the poll goes on, and a cold lookup must still finish. Fails
// with the deadline on the old code.
func TestMerkleBatcherNeedsOneServerConfigConn(t *testing.T) {
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hook := func(ctx context.Context) {
		first := false
		once.Do(func() {
			first = true
			close(reached)
		})
		if !first {
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	// Whatever happens below, let the poll go, so the env can shut down.
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	defer letGo()

	// A small pool, so holding all but one of its connections doesn't fill
	// the shared Postgres the rest of the suite uses.
	env := globalTestEnv.Fork(t, common.SetupOpts{
		DbPoolMaxConns:          map[shared.DbType]int32{shared.DbTypeServerConfig: 4},
		MerkleBatcherPreRPCHook: hook,
	})
	defer func() {
		_ = env.ShutdownFn()
	}()
	m := env.MetaContext()
	cfg, err := m.G().Config().DbConfig(m.Ctx(), shared.DbTypeServerConfig)
	require.NoError(t, err)
	require.Equal(t, int32(4), cfg.MaxConns)

	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the merkle batcher never found processing hostchain links")
	}

	for i := int32(0); i < cfg.MaxConns-1; i++ {
		hm, cancel := m.WithContextTimeout(5 * time.Second)
		db, err := hm.Db(shared.DbTypeServerConfig)
		cancel()
		require.NoError(t, err)
		// Closed, not released: the env never closes its pools, so released
		// connections would stay open for the rest of the suite and starve
		// the shared Postgres of connection slots.
		defer func() {
			_ = db.Hijack().Close(context.Background())
		}()
	}
	letGo()

	part, err := core.RandomBase36String(10)
	require.NoError(t, err)
	unknown := proto.Hostname("unknown-" + part + ".example.com")
	mt, cancel := m.WithContextTimeout(5 * time.Second)
	defer cancel()
	res, err := shared.NewHostIDMap().LookupByHostname(mt, unknown)
	require.NoError(t, err)
	require.Equal(t, m.G().ShortHostID(), res.Short)
}
