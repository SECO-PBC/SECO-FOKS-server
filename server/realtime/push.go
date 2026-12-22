package realtime

// Device push-token registration: store or refresh a token for the
// authenticated user, so a push server can find the devices to wake.

import (
	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/jackc/pgx/v5"
)

const (
	maxPushTokenLen = 256 // APNs tokens are 32 bytes; FCM ~140 chars
)

// SetPushToken upserts the caller's push token. The row is keyed by the
// AUTHENTICATED uid + the caller-supplied device verify-key EntityID (a
// namespacing hint, never trusted for anything beyond splitting a user's
// own rows -- but it must at least parse as a device key). enabled=false
// is the opt-out: the relay sends notifications only to enabled tokens.
// background (fork-only) says the device's app handles silent invite pushes,
// and lets the relay send it those, whatever enabled says.
//
// An opt-out changes the device's row only when it names the token the row
// holds. There is one row per device, so a disable for a token the device
// has since replaced would otherwise switch the new token off: SECO app
// builds up to 2.17.x register a rotated token and then "retire" the old
// one, which disabled every device whose APNs token changed. Such a disable
// is a no-op, not an error, because the app treats unregister as
// best-effort. A call that sets background is no such disable: it names the
// device's current token, so it always applies.
//
// A registration also clears both marks of the user's other rows holding the
// same token (see below), so one phone gets one push per message.
func SetPushToken(m shared.MetaContext, arg rem.RtSetPushTokenArg) error {
	platform, err := arg.Platform.ExportToDB()
	if err != nil {
		return core.BadArgsError("bad platform")
	}
	if len(arg.Token) == 0 || len(arg.Token) > maxPushTokenLen {
		return core.BadArgsError("bad token length")
	}
	// The EntityID's leading byte and length must say "device verify key";
	// anything else is a malformed registration, not a namespacing hint.
	if _, err := arg.DeviceKey.ToDeviceID(); err != nil {
		return core.BadArgsError("deviceKey must be a device verify-key EntityID")
	}
	rtdb, err := m.Db(shared.DbTypeRealTime)
	if err != nil {
		return err
	}
	defer rtdb.Release()
	uid := m.UID().ExportToDB()
	token := []byte(arg.Token)
	return shared.RetryTx2(m, rtdb, "realtime.SetPushToken",
		func(m shared.MetaContext, tx pgx.Tx) (func(shared.MetaContext), error) {
			_, err := tx.Exec(
				m.Ctx(),
				`INSERT INTO push_tokens
				   (short_host_id, uid, device_verify_key, platform, token, enabled, background, ctime, mtime)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
				 ON CONFLICT (short_host_id, uid, device_verify_key)
				 DO UPDATE SET platform=$4, token=$5, enabled=$6, background=$7, mtime=NOW()
				 WHERE $6 OR $7 OR push_tokens.token=$5`,
				m.ShortHostID(), uid, arg.DeviceKey.ExportToDB(), platform, token, arg.Enabled, arg.Background,
			)
			if err != nil || !(arg.Enabled || arg.Background) {
				return nil, err
			}
			// The same token under another of the user's device keys is this
			// phone's row from before a new device key (an account recovered
			// on the same phone). Left as it is, the relay would push
			// everything to the phone twice, and an opt-out would only reach
			// the new row. Another user's row with this token (a second profile
			// on the phone) is theirs and stays.
			_, err = tx.Exec(
				m.Ctx(),
				`UPDATE push_tokens SET enabled=false, background=false, mtime=NOW()
				 WHERE short_host_id=$1 AND uid=$2 AND token=$3
				   AND device_verify_key<>$4 AND (enabled OR background)`,
				m.ShortHostID(), uid, token, arg.DeviceKey.ExportToDB(),
			)
			return nil, err
		})
}
