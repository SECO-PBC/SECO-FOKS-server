// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package kvStore

import (
	"context"
	"errors"

	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/lib/kv"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/jackc/pgx/v5"
)

// batchQuerier is what checkVersionVector needs from its connection: one
// pipelined round trip for all of a version vector's lookups. *pgxpool.Conn
// (both callers) and pgx.Tx satisfy it.
type batchQuerier interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// pendingVersion reads the result of one version query queued on a
// pgx.Batch. pgx hands back a batch's results strictly in queue order, so a
// pendingVersion must be called exactly once, in the order it was queued;
// versionPlan is the one structure that does both, which is what keeps the
// two orders the same.
type pendingVersion func(br pgx.BatchResults) (proto.KVVersion, error)

// queueDirVersion queues the lookup of a dir's current version. The returned
// reader is the channel-ACL chokepoint for version numbers: it authorizes the
// row before returning anything derived from it.
func queueDirVersion(
	m shared.MetaContext,
	b *pgx.Batch,
	pid proto.PartyID,
	role *core.RoleKey,
	dir proto.DirID,
) pendingVersion {
	b.Queue(
		`SELECT version, read_role_type, read_role_viz_level, channel_id
		 FROM dir 
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3
		 ORDER BY version DESC LIMIT 1`,
		int(m.ShortHostID()), pid.Shorten().ExportToDB(), dir.ExportToDB(),
	)
	return func(br pgx.BatchResults) (proto.KVVersion, error) {
		var v, rt, vl int
		var chid *int64
		err := br.QueryRow().Scan(&v, &rt, &vl, &chid)
		if err != nil && errors.Is(err, pgx.ErrNoRows) {
			return 0, core.NotFoundError("cached dir")
		}
		if err != nil {
			return 0, err
		}
		// Channel-ACL chokepoint (acl.go): version numbers are a probing side
		// channel (docs/kv-channel-acl.md §6 row 11); masked before the role
		// check below, as the same not-found a missing dir answers.
		err = authorizeKVNodeRead(m, pid, chid)
		if errors.Is(err, errKVNodeMasked) {
			return 0, core.NotFoundError("cached dir")
		}
		if err != nil {
			return 0, err
		}
		rkDb, err := core.ImportRoleKeyFromDB(rt, vl)
		if err != nil {
			return 0, err
		}
		if !rkDb.LessThanOrEqual(*role) {
			return 0, core.KVPermssionError{}
		}
		return proto.KVVersion(v), nil
	}
}

// queueDirentVersion queues the lookup of a dirent's current version. It has
// no ACL check of its own, by design (docs/kv-channel-acl.md §6 row 12): its
// only caller is versionPlan, which queues it behind the enclosing dir's
// queueDirVersion and reads it only after that dir's reader has passed. The
// SQL may already have run by then (it rides the same pipeline), but its
// result is never read for a denied dir, so it cannot shape the answer.
func queueDirentVersion(
	m shared.MetaContext,
	b *pgx.Batch,
	pid proto.PartyID,
	dir proto.DirID,
	dirent proto.DirentID,
) pendingVersion {
	b.Queue(
		`SELECT version
		 FROM dirent 
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3 AND dirent_id=$4
		 ORDER BY version DESC LIMIT 1
		 `,
		int(m.ShortHostID()), pid.Shorten().ExportToDB(), dir.ExportToDB(), dirent.ExportToDB(),
	)
	return func(br pgx.BatchResults) (proto.KVVersion, error) {
		var v int
		err := br.QueryRow().Scan(&v)
		if err != nil && errors.Is(err, pgx.ErrNoRows) {
			return 0, core.NotFoundError("cached dirent")
		}
		if err != nil {
			return 0, err
		}
		return proto.KVVersion(v), nil
	}
}

func queueRootVersion(
	m shared.MetaContext,
	b *pgx.Batch,
	pid proto.PartyID,
	role *core.RoleKey,
) pendingVersion {
	b.Queue(
		`SELECT root_node_version, read_role_type, read_role_viz_level
		 FROM root 
		 WHERE short_host_id=$1 AND party_id=$2
		 ORDER BY root_node_version DESC LIMIT 1 `,
		int(m.ShortHostID()), pid.ExportToDB(),
	)
	return func(br pgx.BatchResults) (proto.KVVersion, error) {
		var v, rt, lv int
		err := br.QueryRow().Scan(&v, &rt, &lv)
		if err != nil && errors.Is(err, pgx.ErrNoRows) {
			return 0, core.NotFoundError("cached root")
		}
		if err != nil {
			return 0, err
		}
		rkDb, err := core.ImportRoleKeyFromDB(rt, lv)
		if err != nil {
			return 0, err
		}
		if !rkDb.LessThanOrEqual(*role) {
			return 0, core.KVPermssionError{}
		}
		return proto.KVVersion(v), nil
	}
}

type direntPlan struct {
	in   proto.DirentVersion
	read pendingVersion
}

type dirPlan struct {
	in      proto.DirVersion
	read    pendingVersion
	dirents []direntPlan
}

// versionPlan is a version vector's lookups, queued on one pgx.Batch in the
// order they are to be read: each dir, then that dir's dirents, then the root.
type versionPlan struct {
	batch pgx.Batch
	dirs  []dirPlan
	root  pendingVersion // nil when vv.Root == 0: no root lookup
}

func newVersionPlan(
	m shared.MetaContext,
	pid proto.PartyID,
	role *core.RoleKey,
	vv *proto.PathVersionVector,
) *versionPlan {
	p := &versionPlan{dirs: make([]dirPlan, 0, len(vv.Path))}
	for _, d := range vv.Path {
		dp := dirPlan{
			in:      d,
			read:    queueDirVersion(m, &p.batch, pid, role, d.Id),
			dirents: make([]direntPlan, 0, len(d.De)),
		}
		for _, de := range d.De {
			dp.dirents = append(dp.dirents, direntPlan{
				in:   de,
				read: queueDirentVersion(m, &p.batch, pid, d.Id, de.Id),
			})
		}
		p.dirs = append(p.dirs, dp)
	}
	// vv.Root = 0 implies we didn't hit the cache, since we'l only cache a version >= 1.
	// That is also how a walk from the system root looks, and a team using only
	// its system store has no ordinary root for this query to find.
	if vv.Root != 0 {
		p.root = queueRootVersion(m, &p.batch, pid, role)
	}
	return p
}

// checkVersionVectorSize refuses a vector larger than any real client sends
// (see kv.MaxVersionVectorDirs). It runs before anything is queued: each
// entry costs a query, and the whole batch is sent before any result is
// read, so without it a caller could make the server build, send and run
// an arbitrary number of queries behind one missing dir.
func checkVersionVectorSize(vv *proto.PathVersionVector) error {
	if len(vv.Path) > kv.MaxVersionVectorDirs {
		return core.BadArgsError("version vector has too many dirs")
	}
	n := 0
	for _, d := range vv.Path {
		n += len(d.De)
		if n > kv.MaxVersionVectorDirents {
			return core.BadArgsError("version vector has too many dirents")
		}
	}
	return nil
}

// checkVersionVector checks a client's cached versions against the current
// ones, and answers KVStaleCacheError naming every node that moved.
//
// All the lookups go to postgres in one pipelined round trip (pgx.Batch)
// rather than one round trip each; a cache check used to be 20-odd serial
// queries. Results are then read, and acted on, in exactly the order the
// serial version ran them, so the errors are the same ones in the same
// precedence. In particular, for the channel ACL (docs/kv-channel-acl.md §6
// rows 11, 12): each dir's reader, which holds the ACL check, runs before
// any of that dir's dirent results is read, and a dir that fails returns at
// once, so a dirent result under a denied dir -- present, missing or "too
// big" -- never reaches the response. Unread results are drained and
// discarded by br.Close.
func checkVersionVector(
	m shared.MetaContext,
	rq batchQuerier,
	pid proto.PartyID,
	rp proto.Role,
	vv *proto.PathVersionVector,
) (err error) {
	if vv == nil {
		return nil
	}
	err = checkVersionVectorSize(vv)
	if err != nil {
		return err
	}
	role, err := core.ImportRole(rp)
	if err != nil {
		return err
	}

	plan := newVersionPlan(m, pid, role, vv)
	if plan.batch.Len() == 0 {
		// Nothing cached, nothing to check: the same nil the loop below
		// would reach with an empty path and vv.Root = 0.
		return nil
	}

	br := rq.SendBatch(m.Ctx(), &plan.batch)
	defer func() {
		// Close must run before the connection is used again, on every
		// path. An early return already carries the error that matters, so
		// a Close error only surfaces when everything else succeeded.
		cerr := br.Close()
		if err == nil {
			err = cerr
		}
	}()

	var ret proto.PathVersionVector

	for _, d := range plan.dirs {

		v, err := d.read(br)
		if err != nil {
			return err
		}

		// Only now, with the dir's gate passed, are its dirents read.
		var dv []proto.DirentVersion
		for _, de := range d.dirents {
			v, err := de.read(br)
			if err != nil {
				return err
			}
			if v < de.in.Vers {
				return core.BadArgsError("dirent version too big")
			}
			if v > de.in.Vers {
				dv = append(dv, proto.DirentVersion{Id: de.in.Id, Vers: v})
			}
		}

		if v > d.in.Vers || len(dv) > 0 {
			ret.Path = append(ret.Path, proto.DirVersion{Id: d.in.Id, Vers: v, De: dv})
		}
	}

	var v proto.KVVersion
	if plan.root != nil {
		v, err = plan.root(br)
		if err != nil {
			return err
		}
		if v < vv.Root {
			return core.BadArgsError("root version too big")
		}
	}

	if v == vv.Root && len(ret.Path) == 0 {
		return nil
	}

	ret.Root = v
	return core.KVStaleCacheError{
		PathVersionVector: ret,
	}
}
