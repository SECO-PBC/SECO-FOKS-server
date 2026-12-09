package realtime

// Push handles (fork-only; push-event-handle in SECO-FOKS). Every
// push_outbox row carries 16 random bytes (p12). The relay sends a message
// wake's and a read push's handle instead of anything that names a channel
// or a message, and the recipient's device asks here which channel and seq
// the row is about.

import (
	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/jackc/pgx/v5"
)

// ResolvePush returns the channel and seq of the caller's own message or
// read push row that carries the handle, once the caller passes
// authorizeChannel(accessRead) on that channel. Every refusal is the same
// RowNotFoundError, so a caller learns nothing about a handle that is not
// theirs: whether it exists, whose it is, or what it is about.
func ResolvePush(m shared.MetaContext, handle rem.RTPushHandle) (rem.RTPushEvent, error) {
	var zed rem.RTPushEvent
	rtdb, err := m.Db(shared.DbTypeRealTime)
	if err != nil {
		return zed, err
	}
	defer rtdb.Release()
	userdb, err := m.Db(shared.DbTypeUsers)
	if err != nil {
		return zed, err
	}
	defer userdb.Release()

	chid, seq, err := ownPushRow(m, rtdb, handle)
	if err != nil {
		return zed, err
	}
	// A member who lost access since the push (left the team, removed from
	// a private channel) gets the same not-found as for any other handle.
	_, err = authorizeChannel(m, rtdb, userdb, chid, accessRead, false)
	if err != nil {
		if core.IsPermissionError(err) {
			return zed, core.RowNotFoundError{}
		}
		return zed, err
	}
	full, err := pushChannelID(m, rtdb, chid)
	if err != nil {
		return zed, err
	}
	return rem.RTPushEvent{ChannelID: full, Seq: proto.RTMsgSeq(seq)}, nil
}

// ownPushRow is the short channel id and seq of the caller's message or read
// row with this handle. Summary and invitation rows ('system') name no
// message, so they never resolve. Any status: a device may resolve its push
// before the relay marks the row done.
func ownPushRow(m shared.MetaContext, rtdb shared.Querier, handle rem.RTPushHandle) (int64, int64, error) {
	var chid, seq int64
	err := rtdb.QueryRow(
		m.Ctx(),
		`SELECT channel_id, seq FROM push_outbox
		 WHERE short_host_id=$1 AND handle=$2 AND uid=$3
		   AND kind IN ('msg', 'read') AND seq IS NOT NULL`,
		m.ShortHostID(),
		handle[:],
		m.UID().ExportToDB(),
	).Scan(&chid, &seq)
	if err == pgx.ErrNoRows {
		return 0, 0, core.RowNotFoundError{}
	}
	if err != nil {
		return 0, 0, err
	}
	return chid, seq, nil
}

// pushChannelID is the full id of a channel ResolvePush already authorized.
func pushChannelID(m shared.MetaContext, rtdb shared.Querier, chid int64) (proto.RTChannelID, error) {
	var raw []byte
	err := rtdb.QueryRow(
		m.Ctx(),
		`SELECT channel_id_full FROM channels WHERE short_host_id=$1 AND channel_id=$2`,
		m.ShortHostID(),
		chid,
	).Scan(&raw)
	if err != nil {
		return proto.RTChannelID{}, err
	}
	var full proto.RTChannelID
	if len(raw) != len(full) {
		return full, core.BadServerDataError("bad channel_id_full length")
	}
	copy(full[:], raw)
	return full, nil
}
