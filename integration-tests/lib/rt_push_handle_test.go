// Push handles (fork; push-event-handle in SECO-FOKS).
//
// Every push_outbox row carries 16 random bytes. The relay sends a message
// wake's and a read push's handle instead of anything that names a channel or
// a message, and the recipient's device turns it back into (channel, seq) with
// rtResolvePush. Only the row's own recipient can, and only while they can
// still read the channel; every other caller gets the same not-found.
package lib

import (
	"testing"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

// pushHandle is the handle of a's one row of kind at seq in chid.
func (s *privScene) pushHandle(
	t *testing.T, chid proto.RTChannelID, a *privActor, kind string, seq proto.RTMsgSeq,
) rem.RTPushHandle {
	t.Helper()
	m := s.tew.MetaContext()
	db, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer db.Release()
	var raw []byte
	require.NoError(t, db.QueryRow(m.Ctx(),
		`SELECT handle FROM push_outbox
		 WHERE short_host_id=$1 AND channel_id=$2 AND uid=$3 AND kind=$4 AND seq=$5`,
		m.ShortHostID(), chid.Short().Int64(), a.u.uid.ExportToDB(), kind, seq.Int64(),
	).Scan(&raw))
	var h rem.RTPushHandle
	require.Len(t, raw, len(h))
	copy(h[:], raw)
	return h
}

// systemRowHandle inserts a 'system' row for a, the shape the holder's
// summary notify writes, and returns the handle the database gave it.
func (s *privScene) systemRowHandle(t *testing.T, chid proto.RTChannelID, a *privActor) rem.RTPushHandle {
	t.Helper()
	m := s.tew.MetaContext()
	db, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer db.Release()
	var raw []byte
	require.NoError(t, db.QueryRow(m.Ctx(),
		`INSERT INTO push_outbox (short_host_id, uid, channel_id, kind, seq, data, status, ctime, mtime)
		 VALUES ($1, $2, $3, 'system', NULL, '\x01'::bytea, 'done', NOW(), NOW())
		 RETURNING handle`,
		m.ShortHostID(), a.u.uid.ExportToDB(), chid.Short().Int64(),
	).Scan(&raw))
	var h rem.RTPushHandle
	copy(h[:], raw)
	return h
}

func requireNotFound(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.ErrorAs(t, err, &core.RowNotFoundError{})
}

// The recipient resolves their own handle; every other handle is the same
// not-found, and one message's rows never share a handle.
func TestResolvePushRecipientOnly(t *testing.T) {
	sc, ch := setupEditScene(t)
	s1 := sc.sendSeq(t, sc.cleo, ch, "seeds are in")

	seen := map[rem.RTPushHandle]bool{}
	for _, a := range []*privActor{sc.alice, sc.bob, sc.dara, sc.eddie} {
		seen[sc.pushHandle(t, ch, a, "msg", s1)] = true
	}
	require.Len(t, seen, 4, "each recipient's row has its own handle")

	mine := sc.pushHandle(t, ch, sc.alice, "msg", s1)
	ev, err := sc.alice.minder.ResolvePush(sc.alice.m, mine)
	require.NoError(t, err)
	require.Equal(t, ch, ev.ChannelID)
	require.Equal(t, s1, ev.Seq)

	_, errOther := sc.alice.minder.ResolvePush(sc.alice.m, sc.pushHandle(t, ch, sc.dara, "msg", s1))
	requireNotFound(t, errOther)

	var unknown rem.RTPushHandle
	unknown[0] = 0x5f
	_, errUnknown := sc.alice.minder.ResolvePush(sc.alice.m, unknown)
	requireNotFound(t, errUnknown)
	require.Equal(t, errUnknown.Error(), errOther.Error(),
		"someone else's handle reads exactly like one never issued")

	_, err = sc.alice.minder.ResolvePush(sc.alice.m, sc.systemRowHandle(t, ch, sc.alice))
	requireNotFound(t, err)
}

// An invitation wake is a row about no channel: it never resolves.
func TestResolvePushInvitationRow(t *testing.T) {
	sc := setupPrivScene(t, true)
	m := sc.tew.MetaContext()
	require.NoError(t, shared.QueueInvitationPush(m, sc.alice.u.uid, shared.InviteReplyPushMarker))

	db, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer db.Release()
	var raw []byte
	require.NoError(t, db.QueryRow(m.Ctx(),
		`SELECT handle FROM push_outbox
		 WHERE short_host_id=$1 AND uid=$2 AND channel_id=0 ORDER BY id DESC LIMIT 1`,
		m.ShortHostID(), sc.alice.u.uid.ExportToDB(),
	).Scan(&raw))
	var h rem.RTPushHandle
	copy(h[:], raw)
	_, err = sc.alice.minder.ResolvePush(sc.alice.m, h)
	requireNotFound(t, err)
}

// A read push resolves to the seq the member read through.
func TestResolvePushReadRow(t *testing.T) {
	sc, ch := setupEditScene(t)
	sc.registerToken(t, sc.alice)
	sc.sendSeq(t, sc.cleo, ch, "one")
	s2 := sc.sendSeq(t, sc.cleo, ch, "two")
	sc.deliver(t, ch, sc.alice)
	sc.markRead(t, sc.alice, ch, s2)

	ev, err := sc.alice.minder.ResolvePush(sc.alice.m, sc.pushHandle(t, ch, sc.alice, "read", s2))
	require.NoError(t, err)
	require.Equal(t, ch, ev.ChannelID)
	require.Equal(t, s2, ev.Seq)
}

// A member removed from a private channel since the push learns nothing more
// about it from the push's handle.
func TestResolvePushRevokedPrivate(t *testing.T) {
	sc := setupPrivScene(t, false)
	sc.grant(t, sc.alice, sc.cleo, false)
	s1 := sc.send(t, sc.alice, "for the two of us")
	sc.deliver(t, sc.chid, sc.cleo)
	h := sc.pushHandle(t, sc.chid, sc.cleo, "msg", s1)

	ev, err := sc.cleo.minder.ResolvePush(sc.cleo.m, h)
	require.NoError(t, err)
	require.Equal(t, sc.chid, ev.ChannelID)

	sc.revoke(t, sc.alice, sc.cleo)
	require.Equal(t, 1, sc.rtdbCount(t,
		`SELECT count(*) FROM push_outbox WHERE short_host_id=$1 AND handle=$2`,
		sc.tew.MetaContext().ShortHostID(), h[:]), "the row outlives the revoke")
	_, err = sc.cleo.minder.ResolvePush(sc.cleo.m, h)
	requireNotFound(t, err)
}
