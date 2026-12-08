// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package cli

import (
	"testing"

	"github.com/foks-proj/go-foks/client/libclient"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/stretchr/testify/require"
)

// A default host whose probe fails must not stop signup: the user can still
// pick another host. If they take the default anyway, the error they get is
// the probe's, not "no public zone found".
func TestSignupDefaultHostFails(t *testing.T) {
	// Not covered: a default host that fails on transport. With no timeout
	// (simple-UI signup sets none) the probe keeps reconnecting.

	// A FOKS server, but not a probe server: the probe RPC fails outright,
	// so the agent has no probe to report a host from.
	notProbe := proto.TCPAddr(globalTestEnv.BeaconSrv().ListenerAddr().String())

	for _, tc := range []struct {
		name string
		addr proto.TCPAddr
	}{
		{"not-a-probe-server", notProbe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newTestAgentWithOpts(t, agentOpts{hostsProbe: tc.addr})
			x.runAgent(t)
			defer x.stop(t)

			ui := newMockSignupUI().withDeviceKey().withDeviceName("device A.1")
			err := x.runCmdErrWithUIs(libclient.UIs{Signup: ui}, "--simple-ui", "signup")
			require.Error(t, err)
			require.Contains(t, err.Error(), "default host "+string(tc.addr))
			require.NotContains(t, err.Error(), "no public zone")

			ui = newMockSignupUI().withDeviceKey().withDeviceName("device A.1").
				withServer(vHost(t, 0).Addr)
			x.runCmdWithUIs(t, libclient.UIs{Signup: ui}, "--simple-ui", "signup")
		})
	}
}
