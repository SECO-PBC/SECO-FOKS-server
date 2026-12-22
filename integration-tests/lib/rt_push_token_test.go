// rtSetPushToken registers/refreshes the authenticated user's device
// push token, and
// enabled=false is the opt-out. Rows are scoped to the authenticated uid
// regardless of the caller-supplied device-key namespacing hint.
package lib

import (
	"testing"

	"github.com/foks-proj/go-foks/client/librt"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/stretchr/testify/require"
)

func TestRTSetPushToken(t *testing.T) {
	tew := testEnvBeta(t)
	bluey := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)

	mb := librt.NewMetaContext(tew.NewClientMetaContextWithEracer(t, bluey))
	minder := librt.NewMinder(mb.G().ActiveUser())

	token := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token, true, false))

	m := tew.MetaContext()
	rtdb, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer rtdb.Release()

	var enabled bool
	var stored []byte
	row := rtdb.QueryRow(m.Ctx(),
		`SELECT enabled, token FROM push_tokens WHERE uid=$1`,
		mb.G().ActiveUser().UID().ExportToDB())
	require.NoError(t, row.Scan(&enabled, &stored))
	require.True(t, enabled)
	require.Equal(t, token, stored)

	// Refresh with a new token value (same device → same row).
	token2 := []byte{0x11, 0x22}
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token2, true, false))
	// Opt out.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token2, false, false))

	var count int
	require.NoError(t, rtdb.QueryRow(m.Ctx(),
		`SELECT count(*) FROM push_tokens WHERE uid=$1`,
		mb.G().ActiveUser().UID().ExportToDB()).Scan(&count))
	require.Equal(t, 1, count)

	row = rtdb.QueryRow(m.Ctx(),
		`SELECT enabled, token FROM push_tokens WHERE uid=$1`,
		mb.G().ActiveUser().UID().ExportToDB())
	require.NoError(t, row.Scan(&enabled, &stored))
	require.False(t, enabled)
	require.Equal(t, token2, stored)

	// Bad platform is rejected.
	require.Error(t, minder.SetPushToken(mb, proto.RTPushPlatform(9), token, true, false))
}

// A disable naming a token other than the one the device's row holds leaves
// the row alone (push-token-rotation): SECO app builds up to 2.17.x register a
// rotated token and then unregister the old one, which used to land on the
// same row and switch the new token off.
func TestRTSetPushTokenStaleDisable(t *testing.T) {
	tew := testEnvBeta(t)
	bluey := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)

	mb := librt.NewMetaContext(tew.NewClientMetaContextWithEracer(t, bluey))
	minder := librt.NewMinder(mb.G().ActiveUser())

	m := tew.MetaContext()
	rtdb, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer rtdb.Release()
	uid := mb.G().ActiveUser().UID().ExportToDB()
	readRow := func() (bool, []byte) {
		var enabled bool
		var stored []byte
		require.NoError(t, rtdb.QueryRow(m.Ctx(),
			`SELECT enabled, token FROM push_tokens WHERE uid=$1`, uid).Scan(&enabled, &stored))
		return enabled, stored
	}

	oldTok := []byte{0x01, 0x02, 0x03}
	newTok := []byte{0x0a, 0x0b, 0x0c}
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, true, false))

	// The rotation: register the new token, then the old app's retire call.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, newTok, true, false))
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, false, false))
	enabled, stored := readRow()
	require.True(t, enabled)
	require.Equal(t, newTok, stored)

	// An opt-out naming the registered token still disables it...
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, newTok, false, false))
	enabled, stored = readRow()
	require.False(t, enabled)
	require.Equal(t, newTok, stored)

	// ...and a later registration of any token re-enables the row.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, true, false))
	enabled, stored = readRow()
	require.True(t, enabled)
	require.Equal(t, oldTok, stored)
}

// Registering a token disables the same user's other rows holding that token:
// after an account is recovered on the same phone, the new device key would
// otherwise add a second enabled row and the phone would get every push
// twice. Another user's row with the token (a second profile on the phone)
// stays enabled.
func TestRTSetPushTokenRetiresSameTokenOtherDevice(t *testing.T) {
	tew := testEnvBeta(t)
	bluey := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)

	mb := librt.NewMetaContext(tew.NewClientMetaContextWithEracer(t, bluey))
	minder := librt.NewMinder(mb.G().ActiveUser())

	m := tew.MetaContext()
	rtdb, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer rtdb.Release()
	uid := mb.G().ActiveUser().UID().ExportToDB()
	otherUID := append([]byte{}, uid...)
	otherUID[len(otherUID)-1] ^= 0xff

	tok := []byte{0x5a, 0x5b, 0x5c}
	elseTok := []byte{0x77}
	oldDevice := []byte{0xde, 0xad}
	insert := func(u, dk, tk []byte) {
		_, err := rtdb.Exec(m.Ctx(),
			`INSERT INTO push_tokens
			   (short_host_id, uid, device_verify_key, platform, token, enabled, ctime, mtime)
			 VALUES ($1, $2, $3, 'apns', $4, true, NOW(), NOW())`,
			m.ShortHostID(), u, dk, tk)
		require.NoError(t, err)
	}
	insert(uid, oldDevice, tok)              // this phone, before recovery
	insert(uid, []byte{0xbe, 0xef}, elseTok) // another of the user's phones
	insert(otherUID, oldDevice, tok)         // another profile on this phone

	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, tok, true, false))

	enabledOf := func(u, dk []byte) bool {
		var enabled bool
		require.NoError(t, rtdb.QueryRow(m.Ctx(),
			`SELECT enabled FROM push_tokens WHERE uid=$1 AND device_verify_key=$2`,
			u, dk).Scan(&enabled))
		return enabled
	}
	require.False(t, enabledOf(uid, oldDevice))
	require.True(t, enabledOf(uid, []byte{0xbe, 0xef}))
	require.True(t, enabledOf(otherUID, oldDevice))

	var enabledRows int
	require.NoError(t, rtdb.QueryRow(m.Ctx(),
		`SELECT count(*) FROM push_tokens WHERE uid=$1 AND token=$2 AND enabled`,
		uid, tok).Scan(&enabledRows))
	require.Equal(t, 1, enabledRows)
}

// A phone with notifications off registers with background only
// (silent-invite-push): it gets a row, and that row follows the token, which
// a plain disable never does. An older build's disable still switches nothing
// off that it doesn't name.
func TestRTSetPushTokenBackground(t *testing.T) {
	tew := testEnvBeta(t)
	bluey := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)

	mb := librt.NewMetaContext(tew.NewClientMetaContextWithEracer(t, bluey))
	minder := librt.NewMinder(mb.G().ActiveUser())

	m := tew.MetaContext()
	rtdb, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer rtdb.Release()
	uid := mb.G().ActiveUser().UID().ExportToDB()

	type row struct {
		enabled, background bool
		token               string
	}
	set := func(token string, enabled, background bool) {
		require.NoError(t, minder.SetPushToken(
			mb, proto.RTPushPlatform_Apns, proto.RTPushToken(token), enabled, background))
	}
	requireRow := func(want row) {
		t.Helper()
		var got row
		var token []byte
		require.NoError(t, rtdb.QueryRow(m.Ctx(),
			`SELECT enabled, background, token FROM push_tokens WHERE uid=$1`, uid).
			Scan(&got.enabled, &got.background, &token))
		got.token = string(token)
		require.Equal(t, want, got)
	}

	// Never opted in: the first registration creates the row.
	set("one", false, true)
	requireRow(row{false, true, "one"})
	// Apple gave the phone another token.
	set("two", false, true)
	requireRow(row{false, true, "two"})
	// Notifications on, then off again after another token change.
	set("two", true, true)
	requireRow(row{true, true, "two"})
	set("three", false, true)
	requireRow(row{false, true, "three"})

	// A build from before the mark: its late disable of an old token changes
	// nothing, and naming the row's token clears both marks.
	set("two", false, false)
	requireRow(row{false, true, "three"})
	set("three", false, false)
	requireRow(row{false, false, "three"})
}

// The user's row from before a new device key (an account recovered on this
// phone) loses both marks, so the phone is woken once. Another user's row
// with the token keeps them.
func TestRTSetPushTokenBackgroundRetiresSameToken(t *testing.T) {
	tew := testEnvBeta(t)
	bluey := tew.NewTestUser(t)
	tew.DirectDoubleMerklePokeInTest(t)

	mb := librt.NewMetaContext(tew.NewClientMetaContextWithEracer(t, bluey))
	minder := librt.NewMinder(mb.G().ActiveUser())

	m := tew.MetaContext()
	rtdb, err := m.Db(shared.DbTypeRealTime)
	require.NoError(t, err)
	defer rtdb.Release()
	uid := mb.G().ActiveUser().UID().ExportToDB()
	otherUID := append([]byte{}, uid...)
	otherUID[len(otherUID)-1] ^= 0xff

	tok := []byte{0x6a, 0x6b, 0x6c}
	silentKey, loudKey := []byte{0x01}, []byte{0x02}
	insert := func(u, dk []byte, enabled bool) {
		_, err := rtdb.Exec(m.Ctx(),
			`INSERT INTO push_tokens
			   (short_host_id, uid, device_verify_key, platform, token, enabled, background, ctime, mtime)
			 VALUES ($1, $2, $3, 'apns', $4, $5, true, NOW(), NOW())`,
			m.ShortHostID(), u, dk, tok, enabled)
		require.NoError(t, err)
	}
	insert(uid, silentKey, false)
	insert(uid, loudKey, true)
	insert(otherUID, silentKey, true)

	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, tok, false, true))

	marks := func(u, dk []byte) (enabled, background bool) {
		require.NoError(t, rtdb.QueryRow(m.Ctx(),
			`SELECT enabled, background FROM push_tokens WHERE uid=$1 AND device_verify_key=$2`,
			u, dk).Scan(&enabled, &background))
		return enabled, background
	}
	for _, dk := range [][]byte{silentKey, loudKey} {
		enabled, background := marks(uid, dk)
		require.False(t, enabled)
		require.False(t, background)
	}
	enabled, background := marks(otherUID, silentKey)
	require.True(t, enabled)
	require.True(t, background)

	var woken int
	require.NoError(t, rtdb.QueryRow(m.Ctx(),
		`SELECT count(*) FROM push_tokens WHERE uid=$1 AND token=$2 AND (enabled OR background)`,
		uid, tok).Scan(&woken))
	require.Equal(t, 1, woken)
}
