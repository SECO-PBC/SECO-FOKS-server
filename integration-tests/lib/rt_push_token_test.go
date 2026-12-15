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
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token, true))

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
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token2, true))
	// Opt out.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, token2, false))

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
	require.Error(t, minder.SetPushToken(mb, proto.RTPushPlatform(9), token, true))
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
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, true))

	// The rotation: register the new token, then the old app's retire call.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, newTok, true))
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, false))
	enabled, stored := readRow()
	require.True(t, enabled)
	require.Equal(t, newTok, stored)

	// An opt-out naming the registered token still disables it...
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, newTok, false))
	enabled, stored = readRow()
	require.False(t, enabled)
	require.Equal(t, newTok, stored)

	// ...and a later registration of any token re-enables the row.
	require.NoError(t, minder.SetPushToken(mb, proto.RTPushPlatform_Apns, oldTok, true))
	enabled, stored = readRow()
	require.True(t, enabled)
	require.Equal(t, oldTok, stored)
}
