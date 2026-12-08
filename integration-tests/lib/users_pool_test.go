// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/client/libclient"
	"github.com/foks-proj/go-foks/integration-tests/common"
	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// TestUserServerNeedsOneUsersConn: what a client asks the user server for
// finishes with a single free foks_users connection. A call that holds one
// connection from the pool while it takes a second deadlocks the user server
// once pool-max-conns of them run at once: every connection is held by a call
// waiting for another (staging, 2026-11-30).
//
// Covered: everything a ListMemberships asks for -- batched in User.sync, or
// one load at a time against a server without it, on a fresh home (minting
// view tokens) or a warm one -- and team admin calls behind a team bearer
// token (inTeamRoleContext): the team inbox and the team's certs.
func TestUserServerNeedsOneUsersConn(t *testing.T) {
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
	var tm *teamObj
	for range nTeams {
		tm = tew.makeTeamForOwner(t, owner)
	}
	tew.DirectDoubleMerklePokeInTest(t)
	adminTok := makeTeamBearerToken(t, owner, tm, core.AdminRole)

	// The servers share the env's global context, so these are the user
	// server's connections. Taken under a deadline, so a pool something else
	// keeps busy fails here rather than hanging the suite.
	sm := tew.MetaContext()
	cfg, err := sm.G().Config().DbConfig(sm.Ctx(), shared.DbTypeUsers)
	require.NoError(t, err)
	require.Equal(t, int32(4), cfg.MaxConns)
	hm, cancel := sm.WithContextTimeout(10 * time.Second)
	defer cancel()
	for i := int32(0); i < cfg.MaxConns-1; i++ {
		db, err := hm.Db(shared.DbTypeUsers)
		require.NoError(t, err)
		// Closed, not released: the env never closes its pools, so released
		// connections would stay open for the rest of the suite and starve
		// the shared Postgres of connection slots.
		defer func() {
			_ = db.Hijack().Close(context.Background())
		}()
	}

	clientAt := func(t *testing.T, home string) (libclient.MetaContext, *libclient.TeamMinder) {
		m := tew.NewClientMetaContextAtHome(t, owner, home)
		ctx, cancel := context.WithTimeout(m.Ctx(), 10*time.Second)
		t.Cleanup(cancel)
		m.MetaContext = m.MetaContext.WithContext(ctx)
		tmm, err := m.G().TeamMinder()
		require.NoError(t, err)
		return m, tmm
	}

	list := func(t *testing.T, home string, older bool) {
		m, tmm := clientAt(t, home)
		if older {
			m = withOlderServer(m, "User.sync")
		}
		m = libclient.WithPrefetchScope(m)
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

	// Calls behind a team bearer token: the token check and what each
	// call then loads.
	t.Run("team admin", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tcli, closer := owner.newTeamAdminClient(t, ctx)
		defer closer()
		_, err := tcli.LoadTeamRawInbox(ctx, rem.LoadTeamRawInboxArg{Tok: adminTok})
		require.NoError(t, err)
		_, err = tcli.GetCurrentTeamCerts(ctx, adminTok)
		require.NoError(t, err)
	})
}

// TestMerkleLookupHoldsNoUsersConn: a chain load gives its foks_users
// connection back before it asks merkle_query for its paths. That lookup is
// an RPC to another service; a load holding a pool connection through it
// leaves the connection idle and checked out for as long as merkle_query
// takes, and User.sync runs 8 loads at once.
//
// All but one of a 4-connection users pool are held, and a hook in every
// merkle lookup takes the last one. On a load that still held it, the hook
// would time out.
func TestMerkleLookupHoldsNoUsersConn(t *testing.T) {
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

	sm := tew.MetaContext()
	cfg, err := sm.G().Config().DbConfig(sm.Ctx(), shared.DbTypeUsers)
	require.NoError(t, err)
	hm, cancel := sm.WithContextTimeout(10 * time.Second)
	defer cancel()
	for i := int32(0); i < cfg.MaxConns-1; i++ {
		db, err := hm.Db(shared.DbTypeUsers)
		require.NoError(t, err)
		// Closed, not released, as in TestUserServerNeedsOneUsersConn.
		defer func() {
			_ = db.Hijack().Close(context.Background())
		}()
	}

	var mu sync.Mutex
	lookups := 0
	var failures []error
	restore := shared.SetMerkleLookupTestHook(func(m shared.MetaContext) {
		// Long enough that a background loop briefly holding the free
		// connection doesn't fail the test; a load holding it for the
		// whole lookup does.
		cm, cancel := m.WithContextTimeout(2 * time.Second)
		defer cancel()
		db, err := cm.Db(shared.DbTypeUsers)
		mu.Lock()
		defer mu.Unlock()
		lookups++
		if err != nil {
			failures = append(failures, err)
			return
		}
		db.Release()
	})
	defer restore()

	for _, tc := range []struct {
		name  string
		older bool
	}{
		{"batched", false},
		{"one at a time", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tew.NewClientMetaContextAtHome(t, owner, t.TempDir())
			ctx, cancel := context.WithTimeout(m.Ctx(), 30*time.Second)
			defer cancel()
			m.MetaContext = m.MetaContext.WithContext(ctx)
			if tc.older {
				m = withOlderServer(m, "User.sync")
			}
			m = libclient.WithPrefetchScope(m)
			tmm, err := m.G().TeamMinder()
			require.NoError(t, err)
			lst, err := tmm.ListMemberships(m, nil)
			require.NoError(t, err)
			require.Len(t, lst.Teams, nTeams)
		})
	}

	mu.Lock()
	defer mu.Unlock()
	// Team, membership and user chain loads each look up merkle paths.
	require.Greater(t, lookups, 2*nTeams)
	require.Empty(t, failures, "a merkle lookup ran while its load held the last users connection")
}
