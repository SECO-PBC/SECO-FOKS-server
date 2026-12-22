package realtime

import (
	"testing"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/keybase/go-codec/codec"
	"github.com/stretchr/testify/require"
)

// rtSetPushTokenArgBeforeBackground is rem.RtSetPushTokenArg's wire shape
// before the fork-only background field (silent-invite-push).
type rtSetPushTokenArgBeforeBackground struct {
	_struct   struct{} `codec:",toarray"` //lint:ignore U1000 msgpack internal field
	Platform  *proto.RTPushPlatformInternal__
	Token     *proto.RTPushTokenInternal__
	DeviceKey *proto.EntityIDInternal__
	Enabled   *bool
}

// An older server drops background (a phone with notifications off then stays
// unreachable, as before), and a registration from an older client decodes
// here with Background false.
func TestRtSetPushTokenArgBackgroundIsCompatible(t *testing.T) {
	arg := rem.RtSetPushTokenArg{
		Platform:   proto.RTPushPlatform_Apns,
		Token:      proto.RTPushToken{0xaa, 0xbb},
		Enabled:    true,
		Background: true,
	}
	b, err := core.EncodeToBytes(&arg)
	require.NoError(t, err)

	var old rtSetPushTokenArgBeforeBackground
	require.NoError(t, codec.NewDecoderBytes(b, core.Codec()).Decode(&old))
	require.NotNil(t, old.Enabled)
	require.True(t, *old.Enabled)

	var oldBytes []byte
	require.NoError(t, codec.NewEncoderBytes(&oldBytes, core.Codec()).Encode(&old))
	var back rem.RtSetPushTokenArg
	require.NoError(t, core.DecodeFromBytes(&back, oldBytes))
	require.False(t, back.Background)
	require.True(t, back.Enabled)
	require.Equal(t, arg.Token, back.Token)

	var round rem.RtSetPushTokenArg
	require.NoError(t, core.DecodeFromBytes(&round, b))
	require.True(t, round.Background)
}
