// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package kvStore

import (
	"context"
	"testing"

	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/lib/kv"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// noBatch fails the test if checkVersionVector sends anything.
type noBatch struct{ t *testing.T }

func (n noBatch) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	n.t.Fatal("an oversized version vector reached the database")
	return nil
}

func vectorOfSize(dirs, direntsPerDir int) *proto.PathVersionVector {
	vv := &proto.PathVersionVector{Root: 1, Path: make([]proto.DirVersion, dirs)}
	for i := range vv.Path {
		vv.Path[i] = proto.DirVersion{Vers: 1, De: make([]proto.DirentVersion, direntsPerDir)}
	}
	return vv
}

// An oversized vector is refused before a single query is queued or sent.
func TestCheckVersionVectorRejectsOversized(t *testing.T) {
	q := noBatch{t}
	m := shared.MetaContext{}

	err := checkVersionVector(m, q, proto.PartyID{}, proto.OwnerRole,
		vectorOfSize(kv.MaxVersionVectorDirs+1, 0))
	require.Equal(t, core.BadArgsError("version vector has too many dirs"), err)

	// Dirents are counted across dirs: each dir is small, the sum is not.
	per := kv.MaxVersionVectorDirents/kv.MaxVersionVectorDirs + 1
	err = checkVersionVector(m, q, proto.PartyID{}, proto.OwnerRole,
		vectorOfSize(kv.MaxVersionVectorDirs, per))
	require.Equal(t, core.BadArgsError("version vector has too many dirents"), err)

	err = checkVersionVector(m, q, proto.PartyID{}, proto.OwnerRole,
		vectorOfSize(1, kv.MaxVersionVectorDirents+1))
	require.Equal(t, core.BadArgsError("version vector has too many dirents"), err)
}

func TestCheckVersionVectorSizeAtLimit(t *testing.T) {
	require.NoError(t, checkVersionVectorSize(vectorOfSize(kv.MaxVersionVectorDirs, 0)))
	require.NoError(t, checkVersionVectorSize(vectorOfSize(1, kv.MaxVersionVectorDirents)))
	require.NoError(t, checkVersionVectorSize(vectorOfSize(kv.MaxVersionVectorDirs,
		kv.MaxVersionVectorDirents/kv.MaxVersionVectorDirs)))
	// What a real client can send: two full-depth walks, two dirents a step.
	require.NoError(t, checkVersionVectorSize(vectorOfSize(2*kv.MaxPathLength, 2)))
}
