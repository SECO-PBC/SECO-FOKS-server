// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package lib

import (
	"testing"

	"github.com/foks-proj/go-foks/client/libclient"
	"github.com/foks-proj/go-foks/client/libkv"
	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/lib/kv"
	"github.com/foks-proj/go-foks/proto/lcl"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/stretchr/testify/require"
)

// kvVersionDB reads a team store's current versions straight from the KV
// shard, so the tests below can build version vectors the way a client's
// cache would, and know the exact answer to expect.
type kvVersionDB struct {
	tew *TestEnvWrapper
	pid proto.PartyID
}

func (k kvVersionDB) dir(t *testing.T, d proto.DirID) proto.KVVersion {
	m := k.tew.MetaContext()
	db, err := m.KVShard(k.pid)
	require.NoError(t, err)
	defer db.Release()
	var v int
	err = db.QueryRow(m.Ctx(),
		`SELECT MAX(version) FROM dir
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3`,
		int(m.ShortHostID()), k.pid.Shorten().ExportToDB(), d.ExportToDB(),
	).Scan(&v)
	require.NoError(t, err)
	return proto.KVVersion(v)
}

// dirents returns the current version of every dirent in d.
func (k kvVersionDB) dirents(t *testing.T, d proto.DirID) []proto.DirentVersion {
	m := k.tew.MetaContext()
	db, err := m.KVShard(k.pid)
	require.NoError(t, err)
	defer db.Release()
	rows, err := db.Query(m.Ctx(),
		`SELECT dirent_id, MAX(version) FROM dirent
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3
		 GROUP BY dirent_id ORDER BY dirent_id`,
		int(m.ShortHostID()), k.pid.Shorten().ExportToDB(), d.ExportToDB(),
	)
	require.NoError(t, err)
	defer rows.Close()
	var ret []proto.DirentVersion
	for rows.Next() {
		var raw []byte
		var v int
		require.NoError(t, rows.Scan(&raw, &v))
		var id proto.DirentID
		require.Equal(t, len(id), copy(id[:], raw))
		ret = append(ret, proto.DirentVersion{Id: id, Vers: proto.KVVersion(v)})
	}
	require.NoError(t, rows.Err())
	return ret
}

func (k kvVersionDB) root(t *testing.T) proto.KVVersion {
	m := k.tew.MetaContext()
	db, err := m.KVShard(k.pid)
	require.NoError(t, err)
	defer db.Release()
	var v int
	err = db.QueryRow(m.Ctx(),
		`SELECT MAX(root_node_version) FROM root WHERE short_host_id=$1 AND party_id=$2`,
		int(m.ShortHostID()), k.pid.ExportToDB(),
	).Scan(&v)
	require.NoError(t, err)
	return proto.KVVersion(v)
}

func (k kvVersionDB) exec(t *testing.T, sql string, args ...any) {
	m := k.tew.MetaContext()
	db, err := m.KVShard(k.pid)
	require.NoError(t, err)
	defer db.Release()
	_, err = db.Exec(m.Ctx(), sql, args...)
	require.NoError(t, err)
}

// cacheChecker sends raw KvCacheCheck calls as one team member.
func cacheChecker(t *testing.T, sc *privScene, u *TestUser) func(vv proto.PathVersionVector) error {
	m := sc.tew.NewClientMetaContext(t, u)
	cli := kvStoreClientForUser(t, sc.tew, u)
	auth := rem.NewKVAuthWithTeam(makeVOBearerTokenForUser(t, sc.tm, u, nil))
	return func(vv proto.PathVersionVector) error {
		return cli.KvCacheCheck(m.Ctx(), rem.KVReqHeader{Auth: auth, Precondition: &vv})
	}
}

func requireStale(t *testing.T, want proto.PathVersionVector, err error, msg string) {
	require.Error(t, err, msg)
	var se core.KVStaleCacheError
	require.ErrorAs(t, err, &se, msg)
	got := se.PathVersionVector
	require.Equal(t, want.Root, got.Root, msg)
	require.Len(t, got.Path, len(want.Path), msg)
	for i := range want.Path {
		require.Equal(t, want.Path[i].Id, got.Path[i].Id, msg)
		require.Equal(t, want.Path[i].Vers, got.Path[i].Vers, msg)
		require.ElementsMatch(t, want.Path[i].De, got.Path[i].De, msg)
	}
}

// TestKvCacheCheckVersionVector pins checkVersionVector's answers -- fresh,
// stale at each level, absent, too big, and forbidden -- and the order in
// which it reports them, since all of a vector's lookups now go to postgres
// in one pipelined batch and are read back in the order the serial code ran
// them.
func TestKvCacheCheckVersionVector(t *testing.T) {
	sc := setupPrivScene(t, true)
	pid := sc.teamID.ToPartyID()
	vdb := kvVersionDB{tew: sc.tew, pid: pid}

	cfg := lcl.KVConfig{
		ActingAs:    sc.teamCfg(),
		Roles:       proto.RolePairOpt{Read: &proto.DefaultRole, Write: &proto.DefaultRole},
		MkdirP:      true,
		OverwriteOk: true,
	}
	mA := libkv.NewMetaContext(sc.tew.NewClientMetaContextWithEracer(t, sc.alice.u))
	kvA := libkv.NewMinderWithCacheSettings(mA.G().ActiveUser(), libclient.CacheSettings{})

	top, err := core.RandomDomain()
	require.NoError(t, err)
	rPath := "/" + top
	sPath := rPath + "/s"
	rID, err := kvA.Mkdir(mA, cfg, proto.KVPath(rPath))
	require.NoError(t, err)
	sID, err := kvA.Mkdir(mA, cfg, proto.KVPath(sPath))
	require.NoError(t, err)
	for _, p := range []string{rPath + "/a.txt", rPath + "/b.txt", sPath + "/c.txt"} {
		_, err := kvA.PutFileFirst(mA, cfg, proto.KVPath(p), []byte("v1 "+p), true)
		require.NoError(t, err)
	}
	// Overwrite one file so a dirent sits above version 1.
	_, err = kvA.PutFileFirst(mA, cfg, proto.KVPath(sPath+"/c.txt"), []byte("v2"), true)
	require.NoError(t, err)

	rootV := vdb.root(t)
	rV := vdb.dir(t, *rID)
	sV := vdb.dir(t, *sID)
	rDe := vdb.dirents(t, *rID) // a.txt, b.txt, s
	sDe := vdb.dirents(t, *sID) // c.txt
	require.Len(t, rDe, 3)
	require.Len(t, sDe, 1)
	require.GreaterOrEqual(t, rootV, proto.KVVersion(1))
	require.Greater(t, sDe[0].Vers, proto.KVVersion(1))

	var ghostDir proto.DirID
	require.NoError(t, core.RandomFill(ghostDir[:]))
	var ghostDe proto.DirentID
	require.NoError(t, core.RandomFill(ghostDe[:]))

	// fresh is a vector exactly as a client caching all of the above holds it.
	fresh := func() proto.PathVersionVector {
		return proto.PathVersionVector{
			Root: rootV,
			Path: []proto.DirVersion{
				{Id: *rID, Vers: rV, De: append([]proto.DirentVersion(nil), rDe...)},
				{Id: *sID, Vers: sV, De: append([]proto.DirentVersion(nil), sDe...)},
			},
		}
	}

	checkA := cacheChecker(t, sc, sc.alice.u)
	checkC := cacheChecker(t, sc, sc.cleo.u)

	require.NoError(t, checkA(fresh()), "fresh cache")
	require.NoError(t, checkC(fresh()), "fresh cache, default-role member")
	require.NoError(t, checkA(proto.PathVersionVector{}), "empty vector, no root")
	require.NoError(t, checkA(proto.PathVersionVector{
		Path: []proto.DirVersion{{Id: *rID, Vers: rV}},
	}), "root not cached (vv.Root = 0) is not checked")

	// Size limits (kv.MaxVersionVectorDirs / MaxVersionVectorDirents). A
	// vector exactly at both limits -- real entries, repeated -- runs as one
	// batch and passes; one entry more is refused as bad args.
	atLimit := func() proto.PathVersionVector {
		vv := proto.PathVersionVector{Root: rootV}
		n := 0
		for i := 0; i < kv.MaxVersionVectorDirs; i++ {
			d := proto.DirVersion{Id: *rID, Vers: rV}
			for _, de := range rDe {
				if n == kv.MaxVersionVectorDirents {
					break
				}
				d.De = append(d.De, de)
				n++
			}
			vv.Path = append(vv.Path, d)
		}
		require.Equal(t, kv.MaxVersionVectorDirents, n)
		return vv
	}
	require.NoError(t, checkA(atLimit()), "vector at both size limits")
	vv := atLimit()
	vv.Path = append(vv.Path, proto.DirVersion{Id: *rID, Vers: rV})
	require.Equal(t, core.BadArgsError("version vector has too many dirs"), checkA(vv), "one dir over")
	vv = atLimit()
	vv.Path[len(vv.Path)-1].De = append(vv.Path[len(vv.Path)-1].De, rDe[0])
	require.Equal(t, core.BadArgsError("version vector has too many dirents"), checkA(vv), "one dirent over")

	// Stale dir: the answer names the dir at its current version, no dirents.
	vv = fresh()
	vv.Path[0].Vers = 0
	requireStale(t, proto.PathVersionVector{
		Root: rootV,
		Path: []proto.DirVersion{{Id: *rID, Vers: rV}},
	}, checkA(vv), "stale dir")

	// Stale dirent: the enclosing dir is reported at its (unchanged) version
	// with just the dirent that moved.
	vv = fresh()
	vv.Path[1].De[0].Vers = 1
	requireStale(t, proto.PathVersionVector{
		Root: rootV,
		Path: []proto.DirVersion{{Id: *sID, Vers: sV, De: []proto.DirentVersion{sDe[0]}}},
	}, checkA(vv), "stale dirent")

	// Stale at both levels, in two dirs: both reported, in path order.
	vv = fresh()
	vv.Path[0].Vers = 0
	vv.Path[0].De[1].Vers = 0
	vv.Path[1].De[0].Vers = 1
	requireStale(t, proto.PathVersionVector{
		Root: rootV,
		Path: []proto.DirVersion{
			{Id: *rID, Vers: rV, De: []proto.DirentVersion{rDe[1]}},
			{Id: *sID, Vers: sV, De: []proto.DirentVersion{sDe[0]}},
		},
	}, checkA(vv), "stale dir and dirents")

	// Missing nodes.
	vv = fresh()
	vv.Path[1].Id = ghostDir
	require.Equal(t, core.NotFoundError("cached dir"), checkA(vv), "missing dir")
	vv = fresh()
	vv.Path[0].De[2].Id = ghostDe
	require.Equal(t, core.NotFoundError("cached dirent"), checkA(vv), "missing dirent")

	// Too big.
	vv = fresh()
	vv.Path[0].De[0].Vers = rDe[0].Vers + 1
	require.Equal(t, core.BadArgsError("dirent version too big"), checkA(vv), "dirent too big")
	vv = fresh()
	vv.Root = rootV + 1
	require.Equal(t, core.BadArgsError("root version too big"), checkA(vv), "root too big")

	// Precedence follows the serial order: dir, its dirents, next dir, root.
	// An error anywhere beats staleness found earlier, and the first error
	// in that order is the one returned.
	vv = fresh()
	vv.Path[0].Vers = 0           // stale, would be reported...
	vv.Path[1].De[0].Id = ghostDe // ...but a later dirent is missing
	vv.Root = rootV + 1           // and the root too big, later still
	vv.Path[1].De = append(vv.Path[1].De, proto.DirentVersion{Id: sDe[0].Id, Vers: sDe[0].Vers + 5})
	require.Equal(t, core.NotFoundError("cached dirent"), checkA(vv), "first error wins over stale")
	vv = fresh()
	vv.Path[0].De[0].Vers = rDe[0].Vers + 1 // dirent too big in dir 0...
	vv.Path[1].Id = ghostDir                // ...before dir 1 is missing
	require.Equal(t, core.BadArgsError("dirent version too big"), checkA(vv), "earlier error first")

	// Permission: raise the dir's read role to admin. Cleo (a default-role
	// member) is refused, and that refusal comes before any of its dirents
	// is looked at -- even a missing one. Alice (owner) still passes.
	vdb.exec(t,
		`UPDATE dir SET read_role_type=$1, read_role_viz_level=0
		 WHERE short_host_id=$2 AND short_party_id=$3 AND dir_id=$4`,
		int(proto.RoleType_ADMIN), int(sc.tew.MetaContext().ShortHostID()),
		pid.Shorten().ExportToDB(), sID.ExportToDB(),
	)
	require.NoError(t, checkA(fresh()), "owner reads the admin-only dir")
	require.ErrorAs(t, checkC(fresh()), &core.KVPermssionError{}, "permission error")
	vv = fresh()
	vv.Path[1].De[0].Id = ghostDe
	require.ErrorAs(t, checkC(vv), &core.KVPermssionError{}, "dir's role gate before its dirents")

	// Stale root, last because it rewrites the store's root version.
	vdb.exec(t,
		`UPDATE root SET root_node_version=root_node_version+1
		 WHERE short_host_id=$1 AND party_id=$2`,
		int(sc.tew.MetaContext().ShortHostID()), pid.ExportToDB(),
	)
	requireStale(t, proto.PathVersionVector{Root: rootV + 1}, checkA(fresh()), "stale root")
	vv = fresh()
	vv.Path[0].Vers = 0
	requireStale(t, proto.PathVersionVector{
		Root: rootV + 1,
		Path: []proto.DirVersion{{Id: *rID, Vers: rV}},
	}, checkA(vv), "stale root and dir")
}

// TestKvCacheCheckChannelAclBatch extends TestKvChannelAclReadGate's version
// probe to dirents. checkVersionVector pipelines a dir's lookup and its
// dirents' lookups in one batch, so the dirent SQL runs before the dir's ACL
// gate is evaluated; nothing a dirent result says may show through for a dir
// the caller is denied. Each probe of a real channel dir, whatever its
// dirents would have answered -- fresh, stale, missing, too big -- must equal
// the same probe of a dir that does not exist.
func TestKvCacheCheckChannelAclBatch(t *testing.T) {
	k := setupKvChannelScene(t)
	sc := k.sc
	vdb := kvVersionDB{tew: sc.tew, pid: k.pid}
	rV := vdb.dir(t, k.rootID)
	de := vdb.dirents(t, k.rootID)
	require.NotEmpty(t, de)

	var ghostDir proto.DirID
	require.NoError(t, core.RandomFill(ghostDir[:]))
	var ghostDe proto.DirentID
	require.NoError(t, core.RandomFill(ghostDe[:]))

	probe := func(check func(proto.PathVersionVector) error, dir proto.DirID, dv proto.KVVersion, des []proto.DirentVersion) error {
		return check(proto.PathVersionVector{
			Path: []proto.DirVersion{{Id: dir, Vers: dv, De: des}},
		})
	}
	cases := map[string][]proto.DirentVersion{
		"fresh dirents":    de,
		"stale dirent":     {{Id: de[0].Id, Vers: 0}},
		"missing dirent":   {{Id: ghostDe, Vers: 1}},
		"too-big dirent":   {{Id: de[0].Id, Vers: de[0].Vers + 1}},
		"missing then big": {{Id: ghostDe, Vers: 1}, {Id: de[0].Id, Vers: de[0].Vers + 1}},
	}

	checkC := cacheChecker(t, sc, sc.cleo.u)
	for name, des := range cases {
		errReal := probe(checkC, k.rootID, rV, des)
		errGhost := probe(checkC, ghostDir, rV, des)
		require.Error(t, errReal, name)
		require.Equal(t, core.NotFoundError("cached dir"), errReal, name)
		require.Equal(t, errGhost, errReal, name+": masked exactly as absent")
	}

	// A denied dir behind an allowed one. Untag the store's other dirs (the
	// team root above k.rootID) so the first dir passes the gate and has
	// staleness to report; the denied second dir must still answer exactly
	// as a missing one, with nothing from the first dir or from its own
	// dirents showing through.
	m := sc.tew.MetaContext()
	kvdb, err := m.KVShard(k.pid)
	require.NoError(t, err)
	var otherRaw []byte
	err = kvdb.QueryRow(m.Ctx(),
		`SELECT dir_id FROM dir
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id<>$3
		 LIMIT 1`,
		int(m.ShortHostID()), k.pid.Shorten().ExportToDB(), k.rootID.ExportToDB(),
	).Scan(&otherRaw)
	require.NoError(t, err)
	var other proto.DirID
	require.NoError(t, other.ImportFromDB(otherRaw))
	_, err = kvdb.Exec(m.Ctx(),
		`UPDATE dir SET channel_id=NULL
		 WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3`,
		int(m.ShortHostID()), k.pid.Shorten().ExportToDB(), other.ExportToDB(),
	)
	kvdb.Release()
	require.NoError(t, err)
	oV := vdb.dir(t, other)
	require.NoError(t, checkC(proto.PathVersionVector{
		Path: []proto.DirVersion{{Id: other, Vers: oV}},
	}), "the untagged dir is readable")
	for name, des := range cases {
		two := func(second proto.DirID) error {
			return checkC(proto.PathVersionVector{Path: []proto.DirVersion{
				{Id: other, Vers: 0}, // stale: would be reported if reached the end
				{Id: second, Vers: rV, De: des},
			}})
		}
		errReal := two(k.rootID)
		require.Equal(t, core.NotFoundError("cached dir"), errReal, name)
		require.Equal(t, two(ghostDir), errReal, name+": second dir masked exactly as absent")
	}

	// Alice, a member, gets the real answers through the same batch.
	checkA := cacheChecker(t, sc, sc.alice.u)
	require.NoError(t, probe(checkA, k.rootID, rV, de), "member, fresh")
	require.Equal(t, core.NotFoundError("cached dirent"),
		probe(checkA, k.rootID, rV, cases["missing dirent"]), "member, missing dirent")
	require.Equal(t, core.BadArgsError("dirent version too big"),
		probe(checkA, k.rootID, rV, cases["too-big dirent"]), "member, too-big dirent")
	requireStale(t, proto.PathVersionVector{
		Path: []proto.DirVersion{{Id: k.rootID, Vers: rV, De: []proto.DirentVersion{de[0]}}},
	}, probe(checkA, k.rootID, rV, cases["stale dirent"]), "member, stale dirent")

	// And granting cleo turns the masked answers into the real ones.
	sc.grant(t, sc.alice, sc.cleo, false)
	checkC2 := cacheChecker(t, sc, sc.cleo.u)
	require.NoError(t, probe(checkC2, k.rootID, rV, de), "granted, fresh")
	require.Equal(t, core.BadArgsError("dirent version too big"),
		probe(checkC2, k.rootID, rV, cases["too-big dirent"]), "granted, too-big dirent")
}
