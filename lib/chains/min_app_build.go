// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package chains

import (
	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
)

// FetchMinAppBuild asks addr's probe service for the oldest app build it
// still works with (fork-only, for the SECO app's update screen). It always
// dials, never reading the cached probe: the server's answer can change
// while a probe stays cached, and a probe does not carry it. A server too
// old to have the method answers 0, which means no minimum.
func (d *DiscoveryMgr) FetchMinAppBuild(m MetaContext, addr proto.TCPAddr) (uint64, error) {
	if addr.IsZero() {
		return 0, core.MissingHostError{}
	}
	host, err := addr.Portify(d.di.DefProbePort())
	if err != nil {
		return 0, err
	}
	rootCAs, _, err := d.di.ProbeRootCAs(m)
	if err != nil {
		return 0, err
	}
	opts := core.NewRpcClientOpts()
	opts.Timeout = 0 // the caller's context bounds the call
	gcli, err := d.di.MakeRpcClient(m, host, rootCAs, nil, opts)
	if err != nil {
		return 0, err
	}
	defer gcli.Shutdown()
	return minAppBuildAnswer(core.NewProbeClient(gcli, m).MinAppBuild(m.Ctx()))
}

// minAppBuildAnswer maps a server without the method to "no minimum".
func minAppBuildAnswer(n uint64, err error) (uint64, error) {
	if core.IsMethodNotFound(err) {
		return 0, nil
	}
	return n, err
}
