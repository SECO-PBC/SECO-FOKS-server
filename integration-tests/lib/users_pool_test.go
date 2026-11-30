// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"context"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/client/libclient"
	"github.com/foks-proj/go-foks/integration-tests/common"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// TestListMembershipsNeedsOneUsersConn: everything a ListMemberships asks
// the user server for -- batched in User.sync, or one load at a time
// against a server without it, on a fresh home (minting view tokens) or a
// warm one -- finishes with a single free foks_users connection. A load that
// holds one connection from the pool while it takes a second deadlocks the
// user server once pool-max-conns of them run at once: every connection is
// held by a load waiting for another (staging, 2026-11-30).
func TestListMembershipsNeedsOneUsersConn(t *testing.T) {
	// A small pool, so holding all but one of its connections doesn't fill
	// the shared Postgres the rest of the suite uses.
	tew := ForkNewTestEnvWrapperWithOpts(t, common.SetupOpts{
		DbPoolMaxConns: map[shared.DbType]int32{shared.DbTypeUsers: 4},
	})
	defer tew.Shutdown()
	tew.DirectDoubleMerklePokeInTest(t)
	owner := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)
	const nTeams = 2
	for range nTeams {
		tew.makeTeamForOwner(t, owner)
	}
	tew.DirectDoubleMerklePokeInTest(t)

	// The servers share the env's global context, so these are the user
	// server's connections.
	sm := tew.MetaContext()
	cfg, err := sm.G().Config().DbConfig(sm.Ctx(), shared.DbTypeUsers)
	require.NoError(t, err)
	require.Equal(t, int32(4), cfg.MaxConns)
	for i := int32(0); i < cfg.MaxConns-1; i++ {
		db, err := sm.Db(shared.DbTypeUsers)
		require.NoError(t, err)
		// Closed, not released: the env never closes its pools, so released
		// connections would stay open for the rest of the suite and starve
		// the shared Postgres of connection slots.
		defer func() {
			_ = db.Hijack().Close(context.Background())
		}()
	}

	list := func(t *testing.T, home string, older bool) {
		m := tew.NewClientMetaContextAtHome(t, owner, home)
		if older {
			m = withOlderServer(m, "User.sync")
		}
		ctx, cancel := context.WithTimeout(m.Ctx(), 10*time.Second)
		defer cancel()
		m.MetaContext = m.MetaContext.WithContext(ctx)
		m = libclient.WithPrefetchScope(m)
		tmm, err := m.G().TeamMinder()
		require.NoError(t, err)
		lst, err := tmm.ListMemberships(m, nil)
		require.NoError(t, err)
		require.Len(t, lst.Teams, nTeams)
	}

	for _, tc := range []struct {
		name  string
		older bool
	}{
		{"batched", false},
		{"one at a time", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			list(t, home, tc.older)
			list(t, home, tc.older)
		})
	}
}
