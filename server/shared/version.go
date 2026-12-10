package shared

import (
	proto "github.com/foks-proj/go-foks/proto/lib"
)

func ClientVersionInfo(
	m MetaContext,
	_ proto.ClientVersionExt,
) (
	*proto.ServerClientVersionInfo,
	error,
) {
	cfg := m.G().Config()
	ccfg, err := cfg.ClientConfig(m.Ctx())
	if err != nil {
		return nil, err
	}
	if ccfg == nil {
		return nil, nil
	}
	vcfg := ccfg.ClientVersion()
	if vcfg == nil {
		return nil, nil
	}
	ret := proto.ServerClientVersionInfo{
		Min:    vcfg.MinVersion(),
		Newest: vcfg.NewestVersion(),
		Msg:    vcfg.Message(),
	}
	return &ret, nil
}

// MinAppBuild answers rem.Probe's minAppBuild: the oldest app build this
// server still works with, or 0 when the config sets none.
func MinAppBuild(m MetaContext) (uint64, error) {
	ccfg, err := m.G().Config().ClientConfig(m.Ctx())
	if err != nil {
		return 0, err
	}
	if ccfg == nil {
		return 0, nil
	}
	return ccfg.MinAppBuild(), nil
}
