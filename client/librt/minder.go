package librt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/foks-proj/go-foks/client/libclient"
	"github.com/foks-proj/go-foks/lib/chains"
	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/proto/lcl"
	"github.com/foks-proj/go-foks/proto/lib"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
)

type RTParty struct {
	sync.RWMutex
	plcn   *libclient.PLCNode
	caches *caches
	cs     libclient.CacheSettings
}

func (k *RTParty) TeamID() (*proto.TeamID, error) {
	tmp := k.PLCNode().FQParty().FQTeam()
	if tmp == nil {
		return nil, core.InternalError("nil teamID for RTParty in Stage 1a")
	}
	ret := tmp.Team
	return &ret, nil
}

func (k *RTParty) SetPLCNode(n *libclient.PLCNode) {
	k.Lock()
	defer k.Unlock()
	k.plcn = n
}

func (k *RTParty) PLCNode() *libclient.PLCNode {
	k.RLock()
	defer k.RUnlock()
	return k.plcn
}

var _ libclient.BaseMinderNoder = (*RTParty)(nil)

// localClient is the home server's client together with what it was built
// from: its RPC client (to retire it when replaced) and the identity of the
// certificate it presents.
type localClient struct {
	cli  rem.RealTimeClient
	gcli *core.RpcClient
	cert core.CertChainID
}

type Minder struct {
	sync.Mutex
	base *libclient.BaseMinder[RTParty, *RTParty]
	au   *libclient.UserContext
	app  *App // au's realtime App; never nil

	localCliMu sync.Mutex
	localCli   *localClient // nil until first use

	// One outbox drain per channel at a time (drainChannel).
	drainLocks core.Locktab[proto.RTChannelID]

	// Sends waiting on a drain to settle their message (awaitOutcome).
	outcomesMu sync.Mutex
	outcomes   map[proto.RTMsgID][]*outcomeWaiter

	// Always-on instrumentation counters; read via Metrics(). Useful for tests
	// and debugging (e.g. asserting a read was served entirely from cache).
	serverThreadReads atomic.Int64
	serverRecentReads atomic.Int64

	msgIDCache *LRU[proto.RTMsgID, proto.RTMsgSeq]

	// UID -> display-name resolutions are memoized in the GlobalContext-level
	// libclient.UsernameLoader (shared with, e.g., ad-hoc team explore/reindex,
	// which pre-warms it); see resolveSenderName.

	testHooks *MinderTestHooks
}

// MinderTestHooks lets tests perturb a Minder. A nil Minder.testHooks, or a nil
// individual hook, is a no-op. The intended use is to simulate a malicious or
// buggy server by rewriting its responses in place before the client decodes
// and verifies them.
type MinderTestHooks struct {
	// MutateReadRes, if set, rewrites each RtGetThread response.
	MutateReadRes func(*rem.RTThreadPage)
	// MutateRecentsRes, if set, rewrites each RtGetThreadRecents response.
	MutateRecentsRes func(*rem.RTMsgList)
	// SendRPC, if set, replaces the rtSend RPC for both the synchronous send
	// path and the outbox drain -- the hook point for simulating transport
	// failures, lost acks, and replays.
	SendRPC func(MetaContext, rem.RTSendArg) (*rem.RTSendRes, error)
	// MutateSendOutcome, if set, rewrites the outcome of each real rtSend RPC
	// after it completes -- e.g. discarding a genuine ack to simulate a lost
	// reply. Ignored when SendRPC replaces the RPC entirely.
	MutateSendOutcome func(*rem.RTSendRes, error) (*rem.RTSendRes, error)
	// ReadThroughRPC, if set, replaces the rtReadThrough RPC, for simulating
	// transport failures on the read-mark path.
	ReadThroughRPC func(MetaContext, rem.RTReadThroughArg) error
	// ReadsFail, if set, makes every thread-read RPC (rtGetThread,
	// rtGetThreadRecents) fail with this error without reaching the server,
	// for exercising the degraded (stale) read paths.
	ReadsFail error
	// ListFail, if set, makes the channel-list RPC fail with this error
	// without reaching the server, for exercising the stale channel-set
	// fallback that keeps resolution working offline.
	ListFail error
	// AfterOutboxSettle, if set, runs in a drain after it has settled an
	// outbox row (acked and removed it, or marked it Failed) and before it
	// hands the outcome to a Send waiting on it -- the window a concurrent
	// Send's own drain must wait out.
	AfterOutboxSettle func(proto.RTMsgID)
}

// SetTestHooks installs (or, with nil, clears) test hooks on the Minder.
func (d *Minder) SetTestHooks(h *MinderTestHooks) { d.testHooks = h }

func (d *Minder) hookReadRes(p *rem.RTThreadPage) {
	if d.testHooks != nil && d.testHooks.MutateReadRes != nil {
		d.testHooks.MutateReadRes(p)
	}
}

func (d *Minder) hookRecentsRes(l *rem.RTMsgList) {
	if d.testHooks != nil && d.testHooks.MutateRecentsRes != nil {
		d.testHooks.MutateRecentsRes(l)
	}
}

// MinderMetrics is a snapshot of a Minder's instrumentation counters.
type MinderMetrics struct {
	// ServerThreadReads counts RtGetThread RPCs issued (bookended ranges and/or
	// explicit seq fills). A read served entirely from the local cache does not
	// increment this.
	ServerThreadReads int64
	// ServerRecentReads counts RtGetThreadRecents RPCs issued.
	ServerRecentReads int64
}

// Metrics returns a snapshot of the Minder's instrumentation counters.
func (d *Minder) Metrics() MinderMetrics {
	return MinderMetrics{
		ServerThreadReads: d.serverThreadReads.Load(),
		ServerRecentReads: d.serverRecentReads.Load(),
	}
}

var defaultCacheSettings = libclient.CacheSettings{UseMem: true, UseDisk: true}

func NewMinder(au *libclient.UserContext) *Minder {
	return NewMinderWithCacheSettings(au, defaultCacheSettings)
}

func NewMinderWithCacheSettings(
	au *libclient.UserContext,
	cs libclient.CacheSettings,
) *Minder {
	if au == nil {
		panic("nil active user")
	}
	app, err := GetApp(au)
	if err != nil {
		// Only a different type registered under AppID: a programming error.
		panic(err)
	}
	return newMinder(app, au, cs)
}

// newMinder makes a Minder for au, whose realtime App is app.
func newMinder(
	app *App,
	au *libclient.UserContext,
	cs libclient.CacheSettings,
) *Minder {
	ret := &Minder{
		au:         au,
		app:        app,
		msgIDCache: NewLRU[proto.RTMsgID, proto.RTMsgSeq](10_000),
	}
	ret.base = libclient.NewBaseMinder(
		au,
		func(n *RTParty) {
			n.caches = newCaches(au.FQParty(), cs)
			n.cs = cs
		},
	)
	return ret
}

type MakeChannelTestHooks struct {
	PrePostDelayHook func()
	HitRaceHook      func(i int)
}

// MakeChannelOpts carries the fork-only knobs of channel creation, so adding
// one does not churn every MakeChannel call site (and does not conflict with
// upstream's signature on merge). The zero value is the plain upstream
// behaviour.
type MakeChannelOpts struct {
	// Private makes the channel visible only to users the server has an ACL
	// row for; see docs/rt-private-channel-acl.md. Only team admins may create
	// one, and the server enforces that -- so this is a request, not a
	// guarantee. Tier and name-key selection are unchanged: a private channel
	// is an ordinary channel of its tier that also demands an ACL row.
	Private bool

	// NoPush excludes the channel from the push_outbox fan-out on every
	// send: long-poll wakes still fire, but no phone is buzzed. For
	// machine-to-machine control channels (the app's `seco-` prefix).
	// Creation-time only; any member may set it (it only reduces noise).
	NoPush bool

	// AllowDuplicateName skips the team-wide name-collision check and the
	// refusal of the name "general", for a caller that identifies channels
	// by id and treats names as display text (see docs/rt-channel-mutation.md;
	// proposed upstream in #376). Never for the empty name, which stays unique
	// so that None-specifier lookups of the default channel resolve. Off by
	// default, because callers that create a channel on demand -- the app's
	// control channel, a DM team's nameless default channel -- rely on the
	// collision check to create it exactly once.
	AllowDuplicateName bool

	// StartMuted fans every member but the creator in with their push mute
	// set (follow-scoped-push): a new open channel pushes nobody until they
	// join it, which unmutes them (SetChannelMuted). Creation-time only.
	StartMuted bool
}

func (d *Minder) MakeChannel(
	m MetaContext,
	team lcl.ConfigTeam,
	appId proto.RTAppID,
	nm proto.RTChannelName,
	desc proto.RTChannelDesc,
	roles proto.RolePairOpt,
) (
	*proto.RTChannelID,
	error,
) {
	return d.MakeChannelWithTestHooks(m, team, appId, nm, desc, roles, nil)
}

func (d *Minder) MakeChannelWithTestHooks(
	m MetaContext,
	team lcl.ConfigTeam,
	appId proto.RTAppID,
	nm proto.RTChannelName,
	desc proto.RTChannelDesc,
	roles proto.RolePairOpt,
	test *MakeChannelTestHooks,
) (
	*proto.RTChannelID,
	error,
) {
	return d.MakeChannelWithOpts(m, team, appId, nm, desc, roles, MakeChannelOpts{}, test)
}

func (d *Minder) MakeChannelWithOpts(
	m MetaContext,
	team lcl.ConfigTeam,
	appId proto.RTAppID,
	nm proto.RTChannelName,
	desc proto.RTChannelDesc,
	roles proto.RolePairOpt,
	opts MakeChannelOpts,
	test *MakeChannelTestHooks,
) (
	*proto.RTChannelID,
	error,
) {
	if nm.Eq(proto.RTGeneralChannel) && !opts.AllowDuplicateName {
		return nil, core.RTGenericError("cannot make channel named #general")
	}
	// The default channel may never be created no-push, and this is the only
	// layer that can say so: channel names are PTK-encrypted, and the default
	// channel is resolved client-side (findChannel, on the empty name), so the
	// server sees an ordinary MakeChannel it has no way to distinguish. The
	// flag is creation-only with no flip path, so getting it wrong here kills
	// push for every conversational message in the team permanently --
	// recoverable only by editing the database. Both shipped creators of the
	// default channel pass an empty name (the app's #general self-heal and the
	// daemon's), which is exactly where a stray flag would come from.
	if nm.IsEmpty() && opts.NoPush {
		return nil, core.RTGenericError("cannot make the default channel no-push")
	}
	// Report any races we hit to the testing framework
	var onRace func(int)
	if test != nil {
		onRace = test.HitRaceHook
	}
	var ret *proto.RTChannelID
	err := d.retryOnRace(m, onRace, func() error {
		var err error
		ret, err = d.makeChannelOneAttempt(m, team, appId, nm, desc, roles, opts, test)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ret, nil
}

func assertTeam(team lcl.ConfigTeam) error {
	typ, err := team.GetT()
	if err != nil {
		return err
	}
	if typ == lcl.ConfigTeamType_None {
		return core.InternalError("team is required to make channel in Stage 1a")
	}
	return nil
}

func (d *Minder) makeChannelOneAttempt(
	m MetaContext,
	team lcl.ConfigTeam,
	appId proto.RTAppID,
	nm proto.RTChannelName,
	desc proto.RTChannelDesc,
	roles proto.RolePairOpt,
	opts MakeChannelOpts,
	test *MakeChannelTestHooks,
) (
	*proto.RTChannelID,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, err
	}
	// Private channels are exempt from team-wide name-collision detection: the
	// server cannot dedupe names it hides from the caller, the listing the map
	// was built from is itself filtered, and two private channels sharing a
	// name is legitimate anyway.
	//
	// AllowDuplicateName never covers the EMPTY name: None-specifier lookups
	// resolve a team's nameless default channel, and a second one would make
	// them ambiguous.
	checkNames := !opts.Private && (!opts.AllowDuplicateName || nm.IsEmpty())
	listFn := d.listAllChannelsForTeam
	if checkNames {
		listFn = d.listAllChannelsForNameCheck
	}
	chlst, err := listFn(m, rtp, appId)
	if err != nil {
		return nil, err
	}

	type chKey struct {
		name proto.RTChannelName
		tier proto.RTChannelTier
	}
	chMap := make(map[chKey]struct{})
	for _, chmd := range chlst.Channels {
		chMap[chKey{name: chmd.Name.Normalize(), tier: chmd.Tier}] = struct{}{}
	}

	// A note on roles, which are tricky. If no roles were specified, we use
	// the user's current dest role in the team as the default. If that is not
	// available (since the user isn't a direct member of the team), then we
	// default to DefaultRole.
	//
	// There is a rub. We'll encrypt the channel description with this role,
	// which can vary across all the roles. However, the name field will be encrypted
	// at one of two roles -- either the RTMin role, for readers; and at the Admin
	// role for everything admin and above. This way we don't wind up with
	// 10 different channels named "#general" per team, once for each Member viz level.
	// We'll have at most 2 channels named "#general", one for the plebs, and one
	// for the admins (and above).
	newChTier := proto.RTChannelTier_Bottom
	readRole := roles.Read

	if readRole == nil {
		readRole = rtp.PLCNode().DirectDstRole()
	}
	if readRole == nil {
		tmp := proto.DefaultRole
		readRole = &tmp
	}
	if readRole == nil {
		return nil, core.InternalError("could not determine role for channel creation")
	}

	isAdmin, err := readRole.IsAdminOrAbove()
	if err != nil {
		return nil, err
	}
	if isAdmin {
		newChTier = proto.RTChannelTier_Admin
	}
	nameRole := nameRoleForTier(newChTier)

	if checkNames {
		if _, found := chMap[chKey{
			name: nm.Normalize(),
			tier: newChTier,
		}]; found {
			return nil, core.RTChannelExistsError{}
		}
	}
	nameKeySeq, err := rtp.PLCNode().SKM().PrivateKeysForRole(m.Base(), nameRole)
	if err != nil {
		return nil, err
	}
	nameKeyCurr := nameKeySeq.Current()
	nameKeyMgr, err := NewKeyMgr(nameKeyCurr, appId)
	if err != nil {
		return nil, err
	}

	namePlain := proto.NewRTChannelNamePlaintextWithUtf8v1(nm)
	nameEnc, err := nameKeyMgr.SealIntoSecretBox(proto.RTKeyType_ChannelName, &namePlain)
	if err != nil {
		return nil, err
	}
	var update rem.RTChannelMetadata
	update.NameBox = *nameEnc

	if !desc.IsEmpty() {
		descRole := *readRole
		descKeySeq, err := rtp.PLCNode().SKM().PrivateKeysForRole(m.Base(), descRole)
		if err != nil {
			return nil, err
		}
		descKeyCurr := descKeySeq.Current()
		descKeyMgr, err := NewKeyMgr(descKeyCurr, appId)
		if err != nil {
			return nil, err
		}
		descPlain := proto.NewRTChannelDescPlaintextWithUtf8v1(desc)
		descEnc, err := descKeyMgr.SealIntoSecretBox(proto.RTKeyType_ChannelDesc, &descPlain)
		if err != nil {
			return nil, err
		}
		update.DescBox = descEnc
	}

	id, err := proto.NewRTChannelID()
	if err != nil {
		return nil, err
	}
	teamId, err := rtp.TeamID()
	if err != nil {
		return nil, err
	}

	wRole := roles.Write
	if wRole == nil {
		wRole = readRole
	}
	if wRole == nil {
		return nil, core.InternalError("nil write role unexpected")
	}

	update.Id = *id
	update.ParentTeam = *teamId
	update.AppID = appId
	update.Seqno = 1
	update.Roles = proto.RolePair{
		Read:  *readRole,
		Write: *wRole,
	}
	update.UpdatedAt = chlst.Vers + 1
	update.Tier = newChTier
	update.Private = opts.Private
	update.NoPush = opts.NoPush

	arg := rem.RtNewChannelArg{
		Md:         update,
		SetVers:    chlst.Vers + 1,
		StartMuted: opts.StartMuted,
	}

	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, err
	}

	// In test, allow us to force a race, so we can test that the retry mechanism works.
	if test != nil && test.PrePostDelayHook != nil {
		test.PrePostDelayHook()
	}

	err = cli.RtNewChannel(m.Ctx(), arg)
	if err != nil {
		return nil, err
	}

	return &update.Id, nil
}

func (k *Minder) clientLocal(
	m libclient.MetaContext,
	au *libclient.UserContext,
) (
	*chains.Probe,
	*rem.RealTimeClient,
	error,
) {
	// The certificate is read under localCliMu, so two callers racing a
	// certificate replacement cannot rebuild the client back onto the
	// replaced one.
	k.localCliMu.Lock()
	defer k.localCliMu.Unlock()

	cert, err := au.ClientCert(m)
	if err != nil {
		return nil, nil, err
	}
	pr := au.HomeServer()
	if pr == nil {
		return nil, nil, core.HomeError("no home server")
	}

	// A client made with an older certificate (the saved chain, replaced
	// after a CA change) is rebuilt; the old one is retired, shut down once
	// the calls still in flight on it are done.
	certID := core.ClientCertID(cert)
	if k.localCli != nil && k.localCli.cert == certID {
		return pr, &k.localCli.cli, nil
	}

	gcli, err := pr.RPCClient(m, proto.ServerType_RealTime, cert)
	if err != nil {
		return nil, nil, err
	}
	if k.localCli != nil {
		k.localCli.gcli.Retire()
	}
	k.localCli = &localClient{cli: core.NewRealTimeClient(gcli, m), gcli: gcli, cert: certID}
	return pr, &k.localCli.cli, nil
}

func (r *RTParty) keysAtRoleGen(
	m MetaContext,
	app proto.RTAppID,
	rg proto.RoleAndGen,
) (
	*KeyMgr,
	error,
) {
	seq, err := r.PLCNode().PrivateKeysForRoleAtGen(m.Base(), rg.Role, rg.Gen)
	if err != nil {
		return nil, err
	}
	// PrivateKeysForRole returns (nil, nil) when we hold no private keys for the
	// role, i.e. we aren't a member at or above the channel's role. Without those
	// keys we can decrypt neither the channel name/description nor its messages,
	// so this is a read-permission failure -- not an internal error or a panic on
	// the nil sequence below.
	if seq == nil {
		return nil, core.PermissionError("no read access to channel at this role")
	}
	key := seq.At(rg.Gen)
	if key == nil {
		return nil, core.KeyNotFoundError{Which: "SKM at role/gen in chat"}
	}
	mgr, err := NewKeyMgr(key, app)
	if err != nil {
		return nil, err
	}
	return mgr, nil
}

func (k *Minder) decryptChannelName(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	enc proto.RTBoxRG,
) (
	proto.RTChannelName,
	error,
) {
	var zed proto.RTChannelName
	kmgr, err := rtp.keysAtRoleGen(m, appID, enc.Rg)
	if err != nil {
		return zed, err
	}
	cnk, err := kmgr.ChannelNameKey()
	if err != nil {
		return zed, err
	}
	var tmp proto.RTChannelNamePlaintext
	err = core.OpenSecretBoxInto(&tmp, enc.Box, cnk)
	if err != nil {
		return zed, err
	}
	t, err := tmp.GetT()
	if err != nil {
		return zed, err
	}
	if t != proto.RTChannelNameType_Utf8v1 {
		return zed, core.VersionNotSupportedError("channel name type unknown")
	}
	return tmp.Utf8v1(), nil
}

func (k *Minder) decryptChannelDesc(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	enc *proto.RTBoxRG,
) (
	*proto.RTChannelDesc,
	error,
) {
	if enc == nil {
		return nil, nil
	}
	kmgr, err := rtp.keysAtRoleGen(m, appID, enc.Rg)
	if err != nil {
		return nil, err
	}
	cnk, err := kmgr.ChannelDescKey()
	if err != nil {
		return nil, err
	}
	var tmp proto.RTChannelDescPlaintext
	err = core.OpenSecretBoxInto(&tmp, enc.Box, cnk)
	if err != nil {
		return nil, err
	}
	t, err := tmp.GetT()
	if err != nil {
		return nil, err
	}
	if t != proto.RTChannelDescType_Utf8v1 {
		return nil, core.VersionNotSupportedError("channel name type unknown")
	}
	ret := tmp.Utf8v1()
	return &ret, nil
}

func (k *Minder) decryptChannelMetadata(
	m MetaContext,
	rtp *RTParty,
	chmdenc rem.RTChannelMetadata,
) (
	*lcl.RTChannelMetadataPlaintext,
	error,
) {
	var ret lcl.RTChannelMetadataPlaintext

	// The NAME is identity: without it the channel cannot be addressed, cannot
	// be told apart from another, and cannot take part in collision detection,
	// so a name that will not open fails the row.
	nm, err := k.decryptChannelName(m, rtp, chmdenc.AppID, chmdenc.NameBox)
	if err != nil {
		return nil, err
	}
	// The DESCRIPTION is decoration, and must not be able to cost the row.
	// Failing here would discard a perfectly good name -- and with it that
	// name's entry in the caller's collision map, which is what reserves it
	// against a new channel or an unarchive taking it. A row with no
	// description is a channel you can still see and still cannot duplicate;
	// no row at all is a name anyone can claim.
	desc, err := k.decryptChannelDesc(m, rtp, chmdenc.AppID, chmdenc.DescBox)
	if err != nil {
		m.Warnw("decryptChannelMetadata", "stage", "desc",
			"chid", chmdenc.Id, "err", err)
		desc = nil
	}

	ret.Name = nm
	ret.Desc = desc
	ret.Id = chmdenc.Id
	ret.ParentTeam = chmdenc.ParentTeam
	ret.AppID = chmdenc.AppID
	ret.Roles = chmdenc.Roles
	ret.Tier = chmdenc.Tier
	ret.UpdatedAt = chmdenc.UpdatedAt
	ret.Unreadable = chmdenc.Unreadable
	ret.NoPush = chmdenc.NoPush
	ret.Private = chmdenc.Private
	ret.Seqno = chmdenc.Seqno
	ret.Archived = chmdenc.Archived
	ret.Mtime = chmdenc.Mtime

	return &ret, nil
}

func (k *Minder) ListAllChannelsForTeam(
	m MetaContext,
	tm lcl.ConfigTeam,
	appID proto.RTAppID,
) (
	*lcl.RTChannelSetForTeam,
	error,
) {
	rtp, err := k.base.GetParty(m.Base(), tm)
	if err != nil {
		return nil, err
	}
	ret, err := k.listAllChannelsForTeam(m, rtp, appID)
	if err != nil {
		return nil, err
	}
	// Drop channels the server flagged as unreadable for us (role below the read
	// role). They're returned so name-collision detection in MakeChannel can see
	// them, but they have no decryptable content, so we hide them from the inbox.
	ret.Channels = slices.DeleteFunc(
		ret.Channels,
		func(c lcl.RTChannelMetadataPlaintext) bool {
			return c.Unreadable
		},
	)
	slices.SortFunc(
		ret.Channels,
		func(a lcl.RTChannelMetadataPlaintext, b lcl.RTChannelMetadataPlaintext) int {
			if a.Tier != b.Tier {
				if a.Tier == proto.RTChannelTier_Admin &&
					b.Tier == proto.RTChannelTier_Bottom {
					return -1
				}
				return 1
			}
			return strings.Compare(string(a.Name), string(b.Name))
		},
	)
	return ret, nil
}

// listAllChannelsForTeam lists the team's channels for display and for
// resolving a channel specifier. A row whose NAME this device cannot decrypt
// is skipped with a warning rather than failing the listing, so one bad row
// costs one channel, not every channel in the team; see
// listAllChannelsForTeamSkipping.
func (k *Minder) listAllChannelsForTeam(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
) (
	*lcl.RTChannelSetForTeam,
	error,
) {
	lst, _, err := k.listAllChannelsForTeamSkipping(m, rtp, appID)
	return lst, err
}

// listAllChannelsForNameCheck is listAllChannelsForTeam for a caller about to
// use the listing as the team's name registry: creating a channel, or renaming
// one, after checking the name is free. It fails instead of skipping a row,
// returning the error that row hit.
//
// The server cannot compare encrypted names, so this client-side check is the
// only thing preventing two channels of one tier from sharing a name. A
// skipped row is a name the check cannot see, and passing the check without
// it would create the duplicate the check exists to stop. Failing leaves the
// caller to retry once the device has the keys.
func (k *Minder) listAllChannelsForNameCheck(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
) (
	*lcl.RTChannelSetForTeam,
	error,
) {
	lst, skipErr, err := k.listAllChannelsForTeamSkipping(m, rtp, appID)
	if err != nil {
		return nil, err
	}
	if skipErr != nil {
		return nil, skipErr
	}
	return lst, nil
}

// listAllChannelsForTeamSkipping does the work for both listings above. It
// returns the decrypted rows, and separately the error from the first row it
// skipped (nil if none was).
func (k *Minder) listAllChannelsForTeamSkipping(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
) (
	*lcl.RTChannelSetForTeam,
	error,
	error,
) {

	chsid, err := DeriveRTChannelSetID(rtp.plcn.FQParty(), appID)
	if err != nil {
		return nil, nil, err
	}

	var lastKnownVersion proto.RTChannelSetVersion
	cached, _, err := rtp.caches.channelSets.Get(m.Base(), *chsid)
	if err != nil {
		return nil, nil, err
	}
	d := make(map[proto.RTChannelID]rem.RTChannelMetadata)
	if cached != nil {
		lastKnownVersion = cached.Vers
		for _, chdenc := range cached.Lst {
			d[chdenc.Id] = chdenc
		}
	}

	fqt := rtp.plcn.FQParty().FQTeam()
	if fqt == nil {
		return nil, nil, core.InternalError("teamID of chat party was inexpectedly nil")
	}

	// decryptAll decrypts every row it can and skips the rest, recording the
	// first skip's error in skipErr.
	//
	// Only a NAME that will not open makes a row skip; a bad description is
	// survivable and handled inside decryptChannelMetadata. Skip rather than
	// failing the whole listing, as renderInboxRow already does for the inbox.
	// Every box the server hands us should open -- it gates by tier and read
	// role, and an unreadable channel's name is still sealed at the tier's
	// name role -- so reaching here means something is wrong with that one
	// row: a generation this device cannot fetch, a corrupt box, or a name box
	// sealed with the wrong key derivation.
	//
	// The last of those is worth naming. RTBoxRG carries a role and a
	// generation and nothing about the box's PURPOSE, so the server cannot
	// tell a channel-description box from a channel-name box and will store
	// either as name_box if the role matches (checkNameBoxRole is the most it
	// can do). Failing the loop meant one such row made every channel in the
	// team unlistable for everyone; skipping costs only that row. Closing the
	// gap itself needs an authenticated purpose discriminator on the wire.
	//
	// A skipped row's name is missing from the result, so a caller that uses
	// the listing as the name registry must not ignore skipErr; see
	// listAllChannelsForNameCheck.
	var skipErr error
	decryptAll := func(rows []rem.RTChannelMetadata) []lcl.RTChannelMetadataPlaintext {
		var ret []lcl.RTChannelMetadataPlaintext
		for _, chmdenc := range rows {
			chmdpt, err := k.decryptChannelMetadata(m, rtp, chmdenc)
			if err != nil {
				m.Warnw("listAllChannelsForTeam", "stage", "decrypt",
					"chid", chmdenc.Id, "err", err)
				if skipErr == nil {
					skipErr = err
				}
				continue
			}
			ret = append(ret, *chmdpt)
		}
		return ret
	}

	// staleFromCache serves the last-known channel set when the server is
	// unreachable. Without this fallback, channel resolution -- the first step
	// of every send, read, and read-mark -- would fail before any offline
	// branch could run, making the whole offline mode unreachable in real
	// disconnected use (docs/rt_offline.md, D4/D7). An empty cache still
	// errors.
	staleFromCache := func(rpcErr error) (*lcl.RTChannelSetForTeam, error, error) {
		if !core.IsTransportError(rpcErr) || cached == nil {
			return nil, nil, rpcErr
		}
		var out lcl.RTChannelSetForTeam
		rows := make([]rem.RTChannelMetadata, 0, len(d))
		for _, v := range d {
			rows = append(rows, v)
		}
		out.Channels = decryptAll(rows)
		out.Vers = lastKnownVersion
		out.Team = fqt.Team
		out.AppID = appID
		return &out, skipErr, nil
	}

	if k.testHooks != nil && k.testHooks.ListFail != nil {
		return staleFromCache(k.testHooks.ListFail)
	}
	_, cli, err := k.clientLocal(m.Base(), k.au)
	if err != nil {
		return staleFromCache(err)
	}
	encList, err := cli.RtListAllChannelsForTeam(m.Ctx(),
		rem.RtListAllChannelsForTeamArg{
			Team:  fqt.Team,
			AppID: appID,
			Last:  lastKnownVersion,
		},
	)
	if err != nil {
		return staleFromCache(err)
	}

	// The server's delta carries only the rows the caller may still see. A
	// private channel the caller lost access to (revoked, or left) is simply
	// absent from it, never tombstoned, so merging would keep it cached
	// forever. When the set moved, re-list from scratch instead.
	if cached != nil && encList.Vers != lastKnownVersion {
		encList, err = cli.RtListAllChannelsForTeam(m.Ctx(),
			rem.RtListAllChannelsForTeamArg{
				Team:  fqt.Team,
				AppID: appID,
			},
		)
		if err != nil {
			return nil, nil, err
		}
		d = make(map[proto.RTChannelID]rem.RTChannelMetadata)
	}

	// Stomp the cached version with the new versions, in case
	// we changed metadata.
	for _, chmdenc := range encList.Lst {
		d[chmdenc.Id] = chmdenc
	}

	mdlist := make([]rem.RTChannelMetadata, len(d))
	i := 0
	for _, v := range d {
		mdlist[i] = v
		i++
	}

	var out lcl.RTChannelSetForTeam
	out.Channels = decryptAll(mdlist)
	out.Vers = encList.Vers
	out.Team = fqt.Team
	out.AppID = appID

	encList.Lst = mdlist

	err = rtp.caches.channelSets.Put(m.Base(), *chsid, encList, nil)
	if err != nil {
		return nil, nil, err
	}

	return &out, skipErr, nil
}

// ThreadMessage is a single decrypted message, as returned by GetThread.
type ThreadMessage struct {
	Seq                      proto.RTMsgSeq
	MsgID                    proto.RTMsgID  // this message's random id
	PrevID                   proto.RTMsgID  // id the sender chained off of (zero if none)
	PrevSeq                  proto.RTMsgSeq // seq the sender chained off of (0 if none)
	Typ                      proto.RTMsgType
	Sender                   *proto.PartyID
	SenderFurtherAttribution *proto.UID
	SentAtTime               proto.Time
	InsertTime               proto.Time
	Body                     []byte // decrypted plaintext (RTMsgType_Basic)
}

// resolveChannel finds a channel in `team` by name. A name can exist in more
// than one tier (e.g. an admin and a bottom "#general"); pass a non-nil tier
// to disambiguate. With tier==nil, an ambiguous name returns
// RTAmbiguousChannelError so the caller (or a UI) can retry with a tier.
func (d *Minder) resolveChannel(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	spc lcl.RTChannelSpecifier,
) (
	*lcl.RTChannelMetadataPlaintext,
	error,
) {
	lst, err := d.listAllChannelsForTeam(m, rtp, appID)
	if err != nil {
		return nil, err
	}
	return resolveChannelInList(lst, spc)
}

// resolveChannelInList is resolveChannel's second half, over a listing the
// caller already has. Split out so the channel mutations, which must list
// anyway to learn the channel's seqno, do not list a second time.
func resolveChannelInList(
	lst *lcl.RTChannelSetForTeam,
	spc lcl.RTChannelSpecifier,
) (
	*lcl.RTChannelMetadataPlaintext,
	error,
) {
	t, err := spc.GetT()
	if err != nil {
		return nil, err
	}

	var searchID *proto.RTChannelID
	var searchName proto.RTChannelName
	var searchTier proto.RTChannelTier

	switch t {
	case lcl.RTChannelSpecifierType_None:
		/* noop */
	case lcl.RTChannelSpecifierType_Name:
		searchName = spc.Name().Name
		searchTier = spc.Name().Tier
	case lcl.RTChannelSpecifierType_ID:
		tmp := spc.Id()
		searchID = &tmp
	default:
		return nil, core.InternalError("unexpected channel specifier type")
	}

	var found *lcl.RTChannelMetadataPlaintext
	for i := range lst.Channels {
		ch := &lst.Channels[i]

		// If specified by channel, then first match wins
		if searchID != nil {
			if searchID.Eq(ch.Id) {
				return ch, nil
			}
			continue
		}

		if !ch.Name.Eq(searchName) {
			continue
		}
		if searchTier != proto.RTChannelTier_None && ch.Tier != searchTier {
			continue
		}
		if found != nil {
			// Only reachable when tier==nil; a (name, tier) pair is unique.
			return nil, core.RTAmbiguousChannelError{Name: searchName}
		}
		found = ch
	}
	if found == nil {
		return nil, core.RTNotFoundError(
			fmt.Sprintf("channel '%s'", spc.String()),
		)
	}
	return found, nil
}

func cookNonce(noncer *proto.RTMsgNoncer) (*proto.DomainSeparatedNaclNonce, error) {
	if noncer.Team.Host.IsZero() {
		return nil, core.InternalError("non-zero team host is required to cook nonce")
	}
	if noncer.Sender != nil && noncer.Sender.Host.IsZero() {
		return nil, core.InternalError("non-zero sender host is required to cook nonce")
	}
	nonce, err := core.PrefixedHash(noncer)
	if err != nil {
		return nil, err
	}
	// convert to a 24-byte nacl nonce
	nn := nonce.DomainSeparatedNaclNonce()
	return nn, nil
}

// sealMessage encrypts the message body under the channel's read role at the
// current generation, so every reader of the channel can decrypt it.
func (d *Minder) sealMessage(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	readRole proto.Role,
	noncer *proto.RTMsgNoncer,
	body []byte,
	typ proto.RTMsgType,
	replyTo *proto.RTMsgID,
) (
	*proto.RTMsgBox,
	error,
) {

	nn, err := cookNonce(noncer)
	if err != nil {
		return nil, err
	}
	keySeq, err := rtp.PLCNode().SKM().PrivateKeysForRole(m.Base(), readRole)
	if err != nil {
		return nil, err
	}
	keyMgr, err := NewKeyMgr(keySeq.Current(), appID)
	if err != nil {
		return nil, err
	}
	// Build the body arm for the requested type. Reply /
	// Reactji / Edit ride the pegged arm the wire format already declares;
	// Delete has no arm yet and is expressed at the app layer as Edit with
	// an empty body until upstream adds one.
	var msgbody proto.RTMsgBody
	switch typ {
	case proto.RTMsgType_Basic:
		msgbody = proto.NewRTMsgBodyWithBasic(proto.RTMsgPlaintextBasic(body))
	case proto.RTMsgType_Reply, proto.RTMsgType_Reactji, proto.RTMsgType_Edit:
		// A pegged type without a target would seal a zero msg id, which
		// no fold can resolve — fail the send instead of sending garbage.
		// A non-nil zero id is the same garbage in a different wrapper.
		if replyTo == nil || replyTo.IsZero() {
			return nil, core.BadArgsError("pegged message type requires a replyTo target")
		}
		pegged := proto.RTMsgPlaintextPegged{
			Basic:   proto.RTMsgPlaintextBasic(body),
			ReplyTo: *replyTo,
		}
		switch typ {
		case proto.RTMsgType_Reply:
			msgbody = proto.NewRTMsgBodyWithReply(pegged)
		case proto.RTMsgType_Reactji:
			msgbody = proto.NewRTMsgBodyWithReactji(pegged)
		default:
			msgbody = proto.NewRTMsgBodyWithEdit(pegged)
		}
	default:
		return nil, core.VersionNotSupportedError("unsupported message type for send")
	}
	return keyMgr.SealMsgWithNonce(&msgbody, nn)
}

// ThreadReadResult is the outcome of a thread read. Stale means the server
// was needed and unreachable, so Msgs is the locally-cached subset (holes and
// truncated edges included) rather than fresh truth; TransportErr then holds
// the underlying failure so callers can distinguish offline from healthy but
// empty. An empty cache plus an unreachable server is still an error -- an
// empty result would be indistinguishable from a genuinely empty thread
// (docs/rt_offline.md, D4).
type ThreadReadResult struct {
	Msgs         []ThreadMessage
	Final        bool // bookended: nothing more in the paging direction; paged: at thread start
	Stale        bool
	TransportErr error
	// Chid is the resolved channel, so callers layering on the result (e.g.
	// the pending-message overlay) don't re-resolve -- resolution costs a
	// server round trip when the channel-set cache is stale.
	Chid proto.RTChannelID
	// Source is where the messages came from (fork-only,
	// docs/client-analytics.md). Set by the constructors below; zero is
	// never valid.
	Source lcl.RTThreadReadSource
}

// The only constructors of ThreadReadResult (TestThreadReadResultConstructors
// keeps it that way): each states where the messages came from, so a new
// return path can't leave Source at its zero value.

// cachedRead: everything came from the local cache; no server call.
func cachedRead(msgs []ThreadMessage, chid proto.RTChannelID) *ThreadReadResult {
	return &ThreadReadResult{Msgs: msgs, Chid: chid, Source: lcl.RTThreadReadSource_Cached}
}

// emptyRead: nothing to read (a window before seq 1); no server call.
func emptyRead() *ThreadReadResult {
	return &ThreadReadResult{Final: true, Source: lcl.RTThreadReadSource_Cached}
}

// serverRead: a read that called the server. Warm if the local cache
// supplied any of the returned messages, Cold if all came from the server.
func serverRead(
	msgs []ThreadMessage,
	cached []ThreadMessage,
	chid proto.RTChannelID,
	final bool,
) *ThreadReadResult {
	src := lcl.RTThreadReadSource_Cold
	if len(cached) > 0 {
		fromCache := make(map[proto.RTMsgSeq]bool, len(cached))
		for i := range cached {
			fromCache[cached[i].Seq] = true
		}
		for i := range msgs {
			if fromCache[msgs[i].Seq] {
				src = lcl.RTThreadReadSource_Warm
				break
			}
		}
	}
	return &ThreadReadResult{Msgs: msgs, Final: final, Chid: chid, Source: src}
}

// staleRead: a server call failed, so (part of) the page is served from the
// cache, flagged stale (docs/rt_offline.md, D4).
func staleRead(msgs []ThreadMessage, chid proto.RTChannelID, err error) *ThreadReadResult {
	return &ThreadReadResult{
		Msgs:         msgs,
		Stale:        true,
		TransportErr: err,
		Chid:         chid,
		Source:       lcl.RTThreadReadSource_Offline,
	}
}

// SendTestHooks lets tests perturb a send to exercise server-side validation.
type SendTestHooks struct {
	// EncryptRoleOverride encrypts the body at this role instead of the
	// channel's read role, to test the server's encryption-role check.
	EncryptRoleOverride *proto.Role
	// MsgIDOverride pins the message ID instead of drawing a random one, to
	// test the server's idempotent-replay path on duplicate msg_ids.
	MsgIDOverride *proto.RTMsgID
	// BeforeDrain, if set, runs after the message is queued behind earlier
	// rows and before the Send drains its channel.
	BeforeDrain func(proto.RTMsgID)
}

// Send encrypts and sends a basic message into the named channel of a team.
// tier disambiguates when a name exists in more than one tier; pass nil when
// the name is unique.
func (d *Minder) Send(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
) (
	*rem.RTSendRes,
	error,
) {
	return d.SendWithTestHooks(m, team, appID, channel, body, nil)
}

// SendSilent is Send for a message no phone should be woken for (fork-only,
// silent-system-notices): it is stored and delivered to online members as
// any send, but the server queues no push for it (rem.RTSendArg.NoPush). A
// send queued offline keeps the flag until the outbox drains it.
func (d *Minder) SendSilent(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
) (
	*rem.RTSendRes,
	error,
) {
	return d.sendTyped(m, team, appID, channel, body, proto.RTMsgType_Basic, nil, nil, sendPush{noPush: true})
}

// ReadThrough advances the caller's read pointer in a channel to seq, so
// their other devices learn the read state via the resulting inbox-version
// bump. The pointer is monotonic server-side: a stale or repeated mark is a
// silent no-op (and bumps nothing). If the server is unreachable the mark is
// persisted locally and replayed by the outbox drain (docs/rt_offline.md,
// D5); that path returns nil, since read-marks are fire-and-forget.
func (d *Minder) ReadThrough(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	seq proto.RTMsgSeq,
) error {
	return d.readThrough(m, team, appID, channel, seq, false, false)
}

// MarkRead is ReadThrough for a read the user made themselves (fork-only,
// cross-device-read-sync): it also advances the explicit read pointer, which
// page fetches never move, and settles the user's pushes in the channel. dm
// (fork-only, dm-read-receipts) says the caller's app knows the channel as a
// 1:1 DM, which marks the caller's own row for read receipts.
func (d *Minder) MarkRead(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	seq proto.RTMsgSeq,
	dm bool,
) error {
	return d.readThrough(m, team, appID, channel, seq, true, dm)
}

func (d *Minder) readThrough(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	seq proto.RTMsgSeq,
	explicit bool,
	dm bool,
) error {
	err := assertTeam(team)
	if err != nil {
		return err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return err
	}
	ch, err := d.resolveChannel(m, rtp, appID, channel)
	if err != nil {
		return err
	}
	return d.readThroughChid(m, ch.Id, seq, explicit, dm)
}

// readThroughChid is readThrough for a caller that already resolved the
// channel, so it is not listed again to find its id.
func (d *Minder) readThroughChid(
	m MetaContext,
	chid proto.RTChannelID,
	seq proto.RTMsgSeq,
	explicit bool,
	dm bool,
) error {
	return d.readThroughChidSplit(m, m, chid, seq, explicit, dm)
}

// readThroughChidSplit is readThroughChid with the server attempt under send
// and the local bookkeeping (queueing or clearing the pending mark) under
// local, so a send bounded by a short deadline still queues its mark once
// that deadline has passed.
func (d *Minder) readThroughChidSplit(
	send MetaContext,
	local MetaContext,
	chid proto.RTChannelID,
	seq proto.RTMsgSeq,
	explicit bool,
	dm bool,
) error {
	err := d.attemptReadThrough(send, chid, seq, explicit, dm)
	if err != nil {
		if core.IsTransportError(err) {
			return d.queuePendingMark(local, chid, seq, explicit, dm)
		}
		return err
	}
	return d.clearPendingMarks(local, map[pendingKey]proto.RTMsgSeq{{chid: chid, explicit: explicit}: seq})
}

// SetChannelMuted sets the caller's own push mute in a channel
// (follow-scoped-push): a muted member gets no push for its sends. Setting the
// value it already has is a no-op server-side; a change bumps the caller's
// inbox version, so the new flag reaches their other devices' inbox rows.
func (d *Minder) SetChannelMuted(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	muted bool,
) error {
	err := assertTeam(team)
	if err != nil {
		return err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return err
	}
	ch, err := d.resolveChannel(m, rtp, appID, channel)
	if err != nil {
		return err
	}
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtSetChannelMuted(m.Ctx(), rem.RtSetChannelMutedArg{
		ChannelID: ch.Id,
		Muted:     muted,
	})
}

// SetReadReceipts sets the caller's Read receipts switch for the app
// (fork-only, dm-read-receipts): off withholds read receipts both ways on
// every one of their DMs. The same value again is a no-op server-side.
func (d *Minder) SetReadReceipts(m MetaContext, appID proto.RTAppID, on bool) error {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtSetReadReceipts(m.Ctx(), rem.RtSetReadReceiptsArg{AppID: appID, On: on})
}

// ReadReceipts returns the caller's Read receipts switch for the app
// (fork-only, dm-read-receipts).
func (d *Minder) ReadReceipts(m MetaContext, appID proto.RTAppID) (bool, error) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return false, err
	}
	return cli.RtGetReadReceipts(m.Ctx(), appID)
}

// ResolvePush returns the channel and seq of the caller's own push that
// carries handle (fork-only, push-event-handle): the message a message wake
// is about, or the seq a read push read through. RowNotFound for any handle
// that is not the caller's, or whose channel they can no longer read.
func (d *Minder) ResolvePush(m MetaContext, handle rem.RTPushHandle) (*rem.RTPushEvent, error) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, err
	}
	ev, err := cli.RtResolvePush(m.Ctx(), handle)
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// GetInboxVersion returns the caller's current global inbox version for the
// app -- the head that GetChangedThreads pages toward.
func (d *Minder) GetInboxVersion(
	m MetaContext,
	appID proto.RTAppID,
) (
	proto.RTInboxVersion,
	error,
) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return 0, err
	}
	return cli.RtGetInboxVersion(m.Ctx(), rem.RTInboxKey{AppID: appID})
}

// GetChangedThreads fetches one page of the caller's inbox delta: channels
// whose per-user inbox version bumped past since, oldest bump first, plus the
// current head. Paginate by re-issuing with since = the highest inboxVersion
// received, until it reaches the head. max=0 uses the server's default page
// size.
func (d *Minder) GetChangedThreads(
	m MetaContext,
	appID proto.RTAppID,
	since proto.RTInboxVersion,
	max uint64,
) (
	*rem.RTInboxDelta,
	error,
) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, err
	}
	res, err := cli.RtGetChangedThreads(m.Ctx(), rem.RTGetChangedThreadsArg{
		AppID: appID,
		Since: since,
		Max:   max,
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// PollInbox long-polls the server: it blocks until the caller's inbox version
// advances past since, or the timeout (0 = server default) elapses, returning
// the current head with Bumped saying which happened. Re-issue on return,
// running a GetChangedThreads sync first when Bumped. A stand-in for real
// server push (Stage 2c).
func (d *Minder) PollInbox(
	m MetaContext,
	appID proto.RTAppID,
	since proto.RTInboxVersion,
	timeout time.Duration,
) (
	*proto.RTInboxPollRes,
	error,
) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, err
	}
	res, err := cli.RtPollInbox(m.Ctx(), rem.RTPollInboxArg{
		AppID:   appID,
		Since:   since,
		Timeout: proto.ExportDurationMilli(timeout),
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (d *Minder) cacheMsgID(
	q proto.RTMsgSeq,
	i proto.RTMsgID,
) error {
	existing := d.msgIDCache.Put(i, q)
	if existing != nil && *existing != q {
		return core.RTMsgOrderError(fmt.Sprintf("conflicting msgIDs for sequence %d", q))
	}
	return nil
}

// SendWithTestHooks is Send with optional test perturbations.
func (d *Minder) SendWithTestHooks(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
	test *SendTestHooks,
) (
	*rem.RTSendRes,
	error,
) {
	return d.sendTyped(m, team, appID, channel, body, proto.RTMsgType_Basic, nil, test, sendPush{})
}

// SendTyped sends a non-Basic message type: Reply / Reactji /
// Edit ride the pegged wire arm, with replyTo pointing at the target message.
func (d *Minder) SendTyped(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
	typ proto.RTMsgType,
	replyTo *proto.RTMsgID,
) (
	*rem.RTSendRes,
	error,
) {
	return d.sendTyped(m, team, appID, channel, body, typ, replyTo, nil, sendPush{})
}

// SendTypedSilent is SendTyped for a pegged message no phone should be woken
// for (fork-only): stored and delivered to online members as any send, but
// the server queues no push for it (rem.RTSendArg.NoPush). The app sends a
// withdrawn reaction this way, which would otherwise buzz the author's phone
// about nothing. A send queued offline keeps the flag until the outbox
// drains it.
func (d *Minder) SendTypedSilent(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
	typ proto.RTMsgType,
	replyTo *proto.RTMsgID,
) (
	*rem.RTSendRes,
	error,
) {
	return d.sendTyped(m, team, appID, channel, body, typ, replyTo, nil, sendPush{noPush: true})
}

// SendTypedPushTo is SendTyped pushing one member only (fork-only,
// reaction-push-to-author): the server writes a push row for pushTo alone,
// and only when they are a recipient anyway (rem.RTSendArg.PushTo). The app
// sends an added reaction this way, for the author of the message it reacts
// to. A send queued offline keeps the member until the outbox drains it.
func (d *Minder) SendTypedPushTo(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
	typ proto.RTMsgType,
	replyTo *proto.RTMsgID,
	pushTo proto.UID,
) (
	*rem.RTSendRes,
	error,
) {
	return d.sendTyped(m, team, appID, channel, body, typ, replyTo, nil, sendPush{pushTo: &pushTo})
}

// msgSenderScanDepth bounds MsgSender's walk back through the local DB when
// the message is not in the in-memory id cache (a fresh process: the cache
// fills only as messages are stored).
const msgSenderScanDepth = 1000

// MsgSender is the sender of a message this device already holds in the
// channel (fork-only, reaction-push-to-author), read from the cached row's
// clear metadata with no network call. Nil when the device does not hold it:
// not in the id cache and not among the channel's newest msgSenderScanDepth
// cached messages. Cached rows were verified when stored.
func (d *Minder) MsgSender(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	msgID proto.RTMsgID,
) (
	*proto.PartyID,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, err
	}
	ch, err := d.resolveChannel(m, rtp, appID, channel)
	if err != nil {
		return nil, err
	}
	var rows []proto.RTMsgCachedWithSeq
	if seq, ok := d.msgIDCache.Peek(msgID); ok {
		rows, err = dbGetMsgs(m, d.au, ch.Id, seq, seq)
	} else {
		rows, err = dbGetRecentMsgs(m, d.au, ch.Id, msgSenderScanDepth)
	}
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Cm.Md.Md.MsgID == msgID && r.Cm.Md.Sender != nil {
			p := r.Cm.Md.Sender.Party
			return &p, nil
		}
	}
	return nil, nil
}

// sendPush is who a send wakes (fork-only): everyone it reaches (the zero
// value), nobody (noPush, silent-system-notices), or one member
// (pushTo, reaction-push-to-author). rem.RTSendArg carries both.
type sendPush struct {
	noPush bool
	pushTo *proto.UID
}

func (d *Minder) sendTyped(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	body []byte,
	typ proto.RTMsgType,
	replyTo *proto.RTMsgID,
	test *SendTestHooks,
	push sendPush,
) (
	*rem.RTSendRes,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, err
	}
	ch, err := d.resolveChannel(m, rtp, appID, channel)
	if err != nil {
		return nil, err
	}
	encryptRole := ch.Roles.Read
	if test != nil && test.EncryptRoleOverride != nil {
		encryptRole = *test.EncryptRoleOverride
	}
	md := proto.RTMsgMetadata{
		SendTime: proto.ExportTime(m.G().Now()),
		Typ:      typ,
	}

	if test != nil && test.MsgIDOverride != nil {
		md.MsgID = *test.MsgIDOverride
	} else {
		err = core.RandomFill(md.MsgID[:])
		if err != nil {
			return nil, err
		}
	}

	lastMsg, err := dbGetLastMsg(m, d.au, ch.Id)
	if err != nil {
		return nil, err
	}
	var prevSeq proto.RTMsgSeq
	if lastMsg != nil {
		md.PrevSeq = lastMsg.Seq
		md.PrevID = lastMsg.Cm.Md.Md.MsgID
		prevSeq = md.PrevSeq
	}

	noncer := proto.RTMsgNoncer{
		Md:     md,
		Sender: core.Ptr(d.au.FQParty()),
		AppID:  appID,
		Team:   rtp.PLCNode().FQParty(),
		Chid:   ch.Id,
	}

	box, err := d.sealMessage(m, rtp, appID, encryptRole, &noncer, body, typ, replyTo)
	if err != nil {
		return nil, err
	}
	mw := proto.NewRTMsgWrapperWithEncrypted(*box)

	msgCached := proto.RTMsgCached{
		Md: noncer,
		Mw: mw,
	}

	// Queue durably before the first network attempt: from here the message
	// survives transport failures and crashes, and re-attempting is safe
	// because rtSend is idempotent on msgID (docs/rt_offline.md, D1/D2).
	// Registered before the message is queued, so a drain running beside
	// this Send that settles it hands the outcome over.
	waiter := d.awaitOutcome(md.MsgID)
	defer waiter.done()
	hasEarlier, err := d.enqueueOutbox(m, msgCached, push)
	if err != nil {
		return nil, err
	}

	if hasEarlier {
		if test != nil && test.BeforeDrain != nil {
			test.BeforeDrain(md.MsgID)
		}
		// No queue-jumping: earlier rows for this channel must reach the
		// server first, so flush the channel in FIFO order -- ours is last.
		// With connectivity up this typically delivers the whole channel,
		// including this message, within the same call.
		dres, derr := d.DrainChannel(m, ch.Id)
		if derr != nil {
			// The drain couldn't run (a local failure before any attempt),
			// but the message is durably queued; a raw error here would
			// invite a duplicate retype.
			m.Warnw("SendWithTestHooks", "stage", "drainChannel", "err", derr)
			return nil, core.RTMsgQueuedError{MsgID: md.MsgID}
		}
		if ack, ok := dres.Acked[md.MsgID]; ok {
			return ack, nil
		}
		if ferr, ok := dres.FailedErrs[md.MsgID]; ok {
			// The server (or a deterministic finalize check) rejected THIS
			// message during the flush: surface it exactly as the direct
			// path would, rather than claiming it is queued.
			_, _ = d.removeOutbox(m, md.MsgID)
			return nil, ferr
		}
		// Another drain of this channel settled it first. DrainChannel
		// waited for any drain of the channel under way, so its hand-off has
		// landed.
		if o, ok := waiter.take(); ok {
			return d.settledElsewhere(m, md.MsgID, o)
		}
		return nil, core.RTMsgQueuedError{MsgID: md.MsgID}
	}

	res, err := d.attemptSend(m, &msgCached, push)
	if err != nil {
		if core.IsTransportError(err) {
			// A drain beside this Send (another Send's flush, a reconnect)
			// may have delivered the row while this attempt failed; wait out
			// any drain of the channel under way, and take its outcome.
			if lk, lerr := d.drainLocks.AcquireCtx(m.Ctx(), ch.Id); lerr == nil {
				lk.Release()
				if o, ok := waiter.take(); ok {
					return d.settledElsewhere(m, md.MsgID, o)
				}
			}
			// The message sits durably in the outbox, to drain on reconnect.
			_ = d.setOutboxState(m, md.MsgID, lcl.RTOutboxState_Queued, err)
			return nil, core.RTMsgQueuedError{MsgID: md.MsgID}
		}
		// Semantic refusal on the synchronous path: the caller sees the error
		// directly, so keeping a failed row would just duplicate it.
		_, _ = d.removeOutbox(m, md.MsgID)
		return nil, err
	}

	// Thread-cache put, then outbox delete, strictly in that order: a crash
	// in between re-sends and converges via the replay path. finalizeAck also
	// runs the fresh-send ordering check against prevSeq (with replay
	// tolerance); on a deterministic failure the row steps aside as Failed so
	// later drains aren't blocked behind it.
	err = d.finalizeAck(m, msgCached, res, prevSeq)
	if err != nil {
		if !core.IsTransportError(err) {
			_ = d.setOutboxState(m, md.MsgID, lcl.RTOutboxState_Failed, err)
		}
		return nil, err
	}

	return res, nil
}

// settledElsewhere returns the outcome a drain beside a Send handed it. A
// refusal reaches the caller directly, so the Failed row the drain left
// would only duplicate it.
func (d *Minder) settledElsewhere(
	m MetaContext,
	msgID proto.RTMsgID,
	o sendOutcome,
) (
	*rem.RTSendRes,
	error,
) {
	ack, err := o.result()
	if err != nil {
		_, _ = d.removeOutbox(m, msgID)
		return nil, err
	}
	return ack, nil
}

func fillFQParty(hostId lib.HostID, p *proto.PartyID) *proto.FQParty {
	if p == nil {
		return nil
	}
	return &proto.FQParty{
		Party: *p,
		Host:  hostId,
	}
}

func (d *Minder) openMessageWithRTMsg(
	m MetaContext,
	irr *initReqResult,
	msg rem.RTMsg,
) (
	[]byte,
	*proto.RTMsgCached,
	error,
) {
	return d.openMessage(m,
		irr.rtp,
		irr.appID,
		msg.Md,
		msg.Mw,
		fillFQParty(irr.hostId, msg.Sender),
		msg.InsertTime,
		irr.ch.Id,
	)
}

// openMessage decrypts a message body fetched from the server, using the key at
// the role+gen stamped on the box.
func (d *Minder) openMessage(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	md proto.RTMsgMetadata,
	mw proto.RTMsgWrapper,
	sender *proto.FQParty,
	serverInsertTime proto.Time,
	ch proto.RTChannelID,
) (
	[]byte,
	*proto.RTMsgCached,
	error,
) {
	if sender != nil && !sender.Host.Eq(d.au.HostID()) {
		return nil, nil, core.HostMismatchError{}
	}
	noncer := proto.RTMsgNoncer{
		Md:    md,
		AppID: appID,
		Team:  rtp.PLCNode().FQParty(),
		Chid:  ch,
	}
	noncer.Sender = sender
	nn, err := cookNonce(&noncer)
	if err != nil {
		return nil, nil, err
	}
	typ, err := mw.GetT()
	if err != nil {
		return nil, nil, err
	}
	if typ != proto.MsgBodyType_Encrypted {
		return nil, nil, core.VersionNotSupportedError("only encrypted message bodies are supported")
	}
	box := mw.Encrypted()

	kmgr, err := rtp.keysAtRoleGen(m, appID, box.Rg)
	if err != nil {
		return nil, nil, err
	}
	var body proto.RTMsgBody
	err = kmgr.OpenMsgWithNonce(&body, box.Ctext, nn)
	if err != nil {
		return nil, nil, err
	}
	pt, err := body.GetT()
	if err != nil {
		return nil, nil, err
	}
	// The server stores md.Typ as unvalidated plaintext, and consumers
	// (folds) branch on it — a sender could claim one type while sealing
	// another arm, desyncing Typ from Body for every reader. Reject the
	// mismatch here, where the decrypted truth is first known.
	if pt != md.Typ {
		return nil, nil, core.ValidationError(
			fmt.Sprintf("message type mismatch: metadata says %d, body is %d", md.Typ, pt))
	}
	cm := proto.RTMsgCached{
		Md:  noncer,
		Mw:  mw,
		Sit: serverInsertTime,
	}
	// Accept the pegged arm (Reply/Reactji/Edit) alongside
	// Basic. The pegged replyTo is not yet surfaced through ThreadMessage —
	// the app carries the target in its body envelope for now.
	switch pt {
	case proto.RTMsgType_Basic:
		basic := body.Basic()
		return basic.Bytes(), &cm, nil
	case proto.RTMsgType_Reply:
		pg := body.Reply()
		return pg.Basic.Bytes(), &cm, nil
	case proto.RTMsgType_Reactji:
		pg := body.Reactji()
		return pg.Basic.Bytes(), &cm, nil
	case proto.RTMsgType_Edit:
		pg := body.Edit()
		return pg.Basic.Bytes(), &cm, nil
	default:
		return nil, nil, core.VersionNotSupportedError(
			fmt.Sprintf("unsupported message type %d", pt))
	}
}

func merge(
	left []ThreadMessage,
	right []ThreadMessage,
	inc int, // -1 for descending, 1 for ascending
) []ThreadMessage {
	ret := make([]ThreadMessage, len(left)+len(right))
	var i, l, r int
	for l < len(left) || r < len(right) {
		if l == len(left) {
			ret[i] = right[r]
			r++
		} else if r == len(right) {
			ret[i] = left[l]
			l++
		} else {
			leftLess := (left[l].Seq < right[r].Seq)
			if (leftLess && inc > 0) || (!leftLess && inc < 0) {
				ret[i] = left[l]
				l++
			} else {
				ret[i] = right[r]
				r++
			}
		}
		i++
	}
	return ret

}

// findHoles returns the seqs missing from v, where v is a run of messages that
// must be strictly monotonic (sorted, no duplicates) in either direction. A run
// that isn't strictly monotonic is rejected as bad server data.
func findHoles(
	v []ThreadMessage,
) (
	[]proto.RTMsgSeq,
	error,
) {
	if len(v) <= 1 {
		return nil, nil
	}

	signMatch := func(a, b int) bool {
		return (a < 0) == (b < 0)
	}

	start := int(v[0].Seq)
	end := int(core.Last(v).Seq)
	inc := 1
	if end < start {
		inc = -1
	}

	// Validate the run is strictly monotonic in `inc`'s direction (and that
	// every seq is valid) up front, so the hole walk below can trust it. This
	// catches duplicates (delta 0) and out-of-order seqs.
	for i, msg := range v {
		if !msg.Seq.IsValid() {
			return nil, core.BadServerDataError("msg with invalid seqno")
		}
		if i == 0 {
			continue
		}
		d := msg.Seq.Int() - v[i-1].Seq.Int()
		if d == 0 || !signMatch(inc, d) {
			return nil, core.BadServerDataError("non-monotonic thread msg sequence")
		}
	}

	// Walk start..end inclusive; any index not present in v is a hole. v is
	// monotonic, so a single forward cursor tracks the next present seq.
	var ret []proto.RTMsgSeq
	var ptr int
	for i := start; i != end; i += inc {
		if v[ptr].Seq.Int() == i {
			ptr++
		} else {
			ret = append(ret, proto.RTMsgSeq(i))
		}
	}
	return ret, nil
}

type initReqResult struct {
	hostId lib.HostID
	rtp    *RTParty
	ch     *lcl.RTChannelMetadataPlaintext
	cli    *rem.RealTimeClient
	appID  proto.RTAppID
	// resolvedBy is how ch was actually found: resolveIDWithoutListing only
	// when the caller asked for it AND the specifier named an id.
	resolvedBy channelResolution
}

// channelResolution says how initReq finds the channel a read names.
type channelResolution int

const (
	// resolveByListing lists the team's channels and finds the one named,
	// failing if it is not there. Required for any read that may be served
	// from the local cache alone: the listing is then the only check that
	// the caller can still see the channel.
	resolveByListing channelResolution = iota
	// resolveIDWithoutListing takes a channel named by id as given, for a
	// read whose server reply is the visibility check: the server refuses a
	// channel the caller cannot see, so the listing would only add a round
	// trip. Such a read must call confirmVisibleForCachedRead before serving
	// anything from the local cache without a server reply.
	resolveIDWithoutListing
)

// confirmVisibleForCachedRead is the check a read resolved without the
// listing owes before it serves the local cache alone (the server being
// unreachable): the channel must still be in the caller's listing -- the
// last-known one, offline -- exactly as if initReq had listed it. A channel
// the caller has lost access to drops out of that listing, while its cached
// messages stay on disk.
func (d *Minder) confirmVisibleForCachedRead(
	m MetaContext,
	irr *initReqResult,
	channel lcl.RTChannelSpecifier,
) error {
	if irr.resolvedBy == resolveByListing {
		return nil
	}
	_, err := d.resolveChannel(m, irr.rtp, irr.appID, channel)
	return err
}

func (d *Minder) initReq(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	how channelResolution,
) (
	*initReqResult,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, err
	}
	var ch *lcl.RTChannelMetadataPlaintext
	resolvedBy := resolveByListing
	if t, terr := channel.GetT(); how == resolveIDWithoutListing && terr == nil && t == lcl.RTChannelSpecifierType_ID {
		ch = &lcl.RTChannelMetadataPlaintext{Id: channel.Id()}
		resolvedBy = resolveIDWithoutListing
	} else {
		ch, err = d.resolveChannel(m, rtp, appID, channel)
		if err != nil {
			return nil, err
		}
	}
	pr, cli, err := d.clientLocal(m.Base(), d.au)
	hostId := pr.Chain().HostID()
	if err != nil {
		return nil, err
	}
	return &initReqResult{
		hostId:     hostId,
		rtp:        rtp,
		ch:         ch,
		cli:        cli,
		appID:      appID,
		resolvedBy: resolvedBy,
	}, nil
}

// ResolveSenderNames maps each distinct user-sender UID in msgs to its display
// name. Resolutions are memoized (see libclient.UsernameLoader) since each cache
// miss is a full user-chain load; in closed viewership mode the load is mediated
// through the shared team, presenting the team's view bearer token -- read
// fresh from rtp's shared PLCNode per sender (see resolveSenderName), so a
// mid-loop token refresh benefits every later sender. Best-effort: a sender
// that can't be loaded is omitted from the result rather than failing.
func (d *Minder) ResolveSenderNames(
	m MetaContext,
	team lcl.ConfigTeam,
	rtp *RTParty,
	msgs []ThreadMessage,
) (
	map[proto.UID]proto.NameUtf8,
	error,
) {
	ret := make(map[proto.UID]proto.NameUtf8)
	tried := make(map[proto.UID]bool) // failures too, so each sender loads once
	for i := range msgs {
		sender := msgs[i].Sender
		if sender == nil || !sender.IsUser() {
			continue
		}
		uid, err := sender.UID()
		if err != nil {
			return nil, err
		}
		if tried[uid] {
			continue
		}
		tried[uid] = true
		nm, err := d.resolveSenderName(m, team, rtp, uid)
		if err != nil {
			continue
		}
		ret[uid] = nm
	}
	return ret, nil
}

// resolveSenderName returns the display name for a single sender UID, via the
// UsernameLoader: cache tiers first, then a single-flighted user-chain load.
// Returns an error if the user can't be loaded. The active user is named from
// their own UserInfo with no load at all, so the viewer's own messages keep
// their name offline even with a cold cache. Ad-hoc teams live on
// open-viewership hosts and are loaded via LoadModeForAdHoc
// (open-vhost-or-as-local-user), which resolves symmetrically for any
// co-member; named teams use the team-mediated (AsLocalTeam) load via the VO
// bearer token.
//
// The token is read from rtp's PLCNode at call time, not taken as a parameter:
// a cached token can go stale inside the team-cache freshness window (e.g. the
// caller's own role in the team just changed), and the recovery below refreshes
// the shared node in place -- so one refresh heals every subsequent resolve
// against the same team, rather than each sender re-tripping on a stale
// snapshot.
func (d *Minder) resolveSenderName(
	m MetaContext,
	team lcl.ConfigTeam,
	rtp *RTParty,
	uid proto.UID,
) (
	proto.NameUtf8,
	error,
) {
	// Senders are always on the active user's host (see decryptAndVerifyMsg's
	// HostMismatchError check), so a UID match is the active user.
	if info := d.au.UserInfo(); uid.Eq(info.Fqu.Uid) {
		return info.Username.NameUtf8, nil
	}
	// The loader is keyed by FQUser, on the active user's host as above.
	fqu := proto.FQUser{Uid: uid, HostID: d.au.HostID()}
	loadMode := libclient.LoadModeOthers
	if typ, err := team.GetT(); err == nil && typ == lcl.ConfigTeamType_AdHoc {
		loadMode = libclient.LoadModeForAdHoc
	}
	load := func(tok *rem.TeamVOBearerToken) (proto.NameUtf8, error) {
		nm, _, err := m.G().UsernameLoader().Load(m.Base(), fqu,
			libclient.LoadUserArg{
				Uid:               uid,
				LoadMode:          loadMode,
				TeamVOBearerToken: tok,
			})
		return nm, err
	}
	tok := rtp.PLCNode().ViewTok()
	nm, err := load(tok)
	if err == nil {
		return nm, nil
	}
	var staleErr core.TeamBearerTokenStaleError
	if !errors.As(err, &staleErr) {
		m.Warnw("resolveSenderName", "stage", "nonStale", "uid", uid, "err", err)
		return "", err
	}
	// The loader passes a stale-token error through, unlike other failures,
	// so the refresh below can run; if the refresh or the retry fails, fall
	// back to an expired cached name as the loader would have.
	recoveryFailed := func(stage string, err error) (proto.NameUtf8, error) {
		m.Warnw("resolveSenderName", "stage", stage, "uid", uid, "err", err)
		if nm, ok := m.G().UsernameLoader().GetStale(m.Base(), fqu); ok {
			return nm, nil
		}
		return "", err
	}
	// Stale token. If a concurrent resolve already refreshed the team, the
	// shared node holds a new token -- just use it. Otherwise force one
	// refresh; it lands in the node, so later resolves fast-path. ViewTok
	// returns a fresh copy per call, so compare by value (nil = no token).
	if fresh := rtp.PLCNode().ViewTok(); !fresh.Eq(tok) {
		tok = fresh
	} else {
		rtp, err := d.base.GetPartyForceRefresh(m.Base(), team)
		if err != nil {
			return recoveryFailed("staleRefresh", err)
		}
		tok = rtp.PLCNode().ViewTok()
	}
	nm, err = load(tok)
	if err != nil {
		return recoveryFailed("staleRetry", err)
	}
	return nm, nil
}

// if inc > 1, sort ascending
// if inc < 1, sort descending
func sortMsgs(v []ThreadMessage, inc int) error {
	if inc == 0 {
		return core.InternalError("bad sort direction")
	}
	slices.SortFunc(v,
		func(a, b ThreadMessage) int {
			return (a.Seq.Int() - b.Seq.Int()) * inc
		},
	)
	return nil
}

type msgSession struct {
	idMap map[proto.RTMsgID]proto.RTMsgSeq
}

func newMsgSession() *msgSession {
	return &msgSession{
		idMap: make(map[proto.RTMsgID]proto.RTMsgSeq),
	}
}

// GetThreadBookened fetches and decrypts a page of messages from the named channel.
// tier disambiguates when a name exists in more than one tier; pass nil when
// the name is unique.
//
// The limits are given by inclusive bookends. The direction is infered from the
// ordering of the bookends.
//
// Here is the overall algorithm:
//   - fecth from local DB
//   - fetch from server after the max (or min) message, and plug in any holes
//   - check that prev pointers align with server sequencing.
//   - cache any newly downloaded messages
func (d *Minder) GetThreadBookended(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	start proto.RTMsgSeq,
	end proto.RTMsgSeq,
) (
	*ThreadReadResult,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}

	sess := newMsgSession()

	// Direction is implied by the ordering of the bookends; the request is
	// authoritative. Cached rows come back in this same order (DBRange.Get
	// orders by start vs end), so cached[0] is the `start` side throughout.
	// Bookends are inclusive, so start==end is a well-defined single-message
	// request; direction is moot there, and ascending (the default) is fine.
	inc := 1
	if end < start {
		inc = -1
	}

	irr, err := d.initReq(m, team, appID, channel, resolveByListing)
	if err != nil {
		return nil, err
	}

	cachedMsgsEnc, err := dbGetMsgs(
		m, d.au,
		irr.ch.Id,
		start,
		end,
	)
	if err != nil {
		return nil, err
	}

	cached, err := d.decodeMsgs(
		m,
		irr.rtp,
		appID,
		irr.ch.Id,
		cachedMsgsEnc,
	)
	if err != nil {
		return nil, err
	}
	holes, err := findHoles(cached)
	if err != nil {
		return nil, err
	}

	var bookends []rem.RTThreadRangeBookends
	if len(cached) > 0 {

		cachedStart := cached[0].Seq
		cachedEnd := core.Last(cached).Seq

		// We had everything in cache! Cached messages were validated when they
		// were first ingested, so by the trust model we don't re-verify here.
		if len(holes) == 0 && start == cachedStart && end == cachedEnd {
			return cachedRead(cached, irr.ch.Id), nil
		}

		if start != cachedStart {
			bookends = append(bookends,
				rem.RTThreadRangeBookends{
					Start: start,
					End:   proto.RTMsgSeq(int(cachedStart) - inc),
				},
			)
		}
		if cachedEnd != end {
			bookends = append(bookends,
				rem.RTThreadRangeBookends{
					Start: proto.RTMsgSeq(int(cachedEnd) + inc),
					End:   end,
				},
			)
		}
	} else {
		bookends = []rem.RTThreadRangeBookends{{Start: start, End: end}}
		cached = []ThreadMessage{}
	}

	d.serverThreadReads.Add(1)
	var page rem.RTThreadPage
	if d.testHooks != nil && d.testHooks.ReadsFail != nil {
		err = d.testHooks.ReadsFail
	} else {
		page, err = irr.cli.RtGetThread(m.Ctx(), rem.RTThreadQuery{
			ChannelID: irr.ch.Id,
			Bookends:  bookends,
			Seqs:      holes,
		})
	}
	if err != nil {
		// Degraded read (docs/rt_offline.md, D4): the server is unreachable
		// but the cache has part of the range -- serve it, flagged stale,
		// holes and truncated edges included. An empty cache still errors.
		if core.IsTransportError(err) && len(cached) > 0 {
			return staleRead(cached, irr.ch.Id, err), nil
		}
		return nil, err
	}
	d.hookReadRes(&page)

	err = sess.loadFromServer(extractAllSeqIDPairsFromRTThreadPage(&page))
	if err != nil {
		return nil, err
	}

	ret := cached
	for _, r := range page.RangeMsgs {
		tmp, err := d.decodeAndCacheServerMsgs(m, sess, irr, r.Lst)
		if err != nil {
			return nil, err
		}
		ret = merge(ret, tmp, inc)
	}

	tmp, err := d.decodeAndCacheServerMsgs(m, sess, irr, page.SeqMsgs)
	if err != nil {
		return nil, err
	}

	// we have to sort these messages as they come back randomly from the server.
	// since we are going to merge them just below
	err = sortMsgs(tmp, inc)
	if err != nil {
		return nil, err
	}

	ret = merge(ret, tmp, inc)

	// "final" means there's nothing more in the paging direction: we failed to
	// reach the far (`end`) edge, so the thread ran out before it. After the sort
	// Last(ret) is always the `end` side (smallest seq when descending, largest
	// when ascending). A short read at the `start` side instead just means
	// `start` overshot the live head, which isn't final. Empty => nothing in
	// range, so final.
	isFinal := len(ret) == 0 ||
		(inc > 0 && core.Last(ret).Seq < end) ||
		(inc < 0 && core.Last(ret).Seq > end)

	return serverRead(ret, cached, irr.ch.Id, isFinal), nil
}

// GetThreadPage fetches up to num messages, newest-first, ending just before the
// cursor `before` (exclusive). With before==0 it returns the most recent page
// (the live head). It also reports atBeginning: true when the page reaches seq 1,
// i.e. there are no older messages to page back to. To walk backwards through a
// thread, pass the oldest seq of the previous page as the next `before`.
func (d *Minder) GetThreadPage(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	before proto.RTMsgSeq,
	num uint,
) (
	*ThreadReadResult,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	if num == 0 {
		num = 128
	}

	// before==0: start from the live head.
	if before == 0 {
		res, err := d.GetThreadRecentMsgs(m, team, appID, channel, num)
		if err != nil {
			return nil, err
		}
		res.Final = len(res.Msgs) == 0 || core.Last(res.Msgs).Seq <= 1
		return res, nil
	}

	// Page backwards, newest-first, over the inclusive seq window [lo, hi].
	// `before` is exclusive, so the window's top is hi = before-1. Bookends are
	// inclusive, so [lo, hi] holds exactly hi-lo+1 messages; with seqs contiguous
	// from 1 we size it to `num` (lo = hi-num+1, clamped at 1) and know we're at
	// the beginning once the window reaches seq 1.
	hi := int(before) - 1
	if hi < 1 {
		return emptyRead(), nil
	}
	lo := hi - int(num) + 1
	if lo < 1 {
		lo = 1
	}
	atBeginning := lo <= 1

	// Inclusive bookends: start=hi (newest), end=lo (oldest) ⇒ descending page.
	// hi==lo (a single trailing message) is fine -- bookends are inclusive.
	res, err := d.GetThreadBookended(m, team, appID, channel,
		proto.RTMsgSeq(hi), proto.RTMsgSeq(lo))
	if err != nil {
		return nil, err
	}
	// A stale page can't claim completeness from window math alone: the
	// window may reach seq 1 while the cached subset doesn't (D4).
	res.Final = atBeginning && !res.Stale
	return res, nil
}

// GetThreadView fetches a page (see GetThreadPage) and returns it as a decrypted,
// app-layer RTThreadView: message bodies plus sender display names resolved from
// their UIDs. Name resolution is team-mediated (closed viewership only lets
// co-members load each other through the shared team) and best-effort -- a sender
// that can't be loaded simply has a nil name rather than failing the read.
//
// Marking read is asynchronous for the head page (before == 0): the view
// returns as soon as the page is built and verified, and its read mark goes
// out afterwards (markLater), bounded by laterMarkTimeout and queued for the
// outbox drain if the server doesn't take it. So when GetThreadView returns,
// the read pointer may not have moved yet; WaitLaterMarks waits until it has
// (or the mark is queued). Older pages (before != 0) are marked before the
// view returns, as before.
func (d *Minder) GetThreadView(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	before proto.RTMsgSeq,
	num uint,
) (
	*lcl.RTThreadView,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	// One operation: loads of my own chain are shared across its steps, and
	// replies a batch fetched ahead answer its calls (docs/rtt-budget.md).
	m = NewMetaContext(libclient.WithReadOperationScopes(m.Base()))

	page, err := d.GetThreadPage(m, team, appID, channel, before, num)
	if err != nil {
		return nil, err
	}
	msgs := page.Msgs
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, err
	}
	names, err := d.ResolveSenderNames(m, team, rtp, msgs)
	if err != nil {
		return nil, err
	}

	ret := lcl.RTThreadView{AtBeginning: page.Final, Stale: page.Stale, ReadSource: page.Source}
	for i := range msgs {
		ret.Msgs = append(ret.Msgs, threadMessageToView(&msgs[i], names))
	}

	// Overlay the viewer's own undelivered outbox messages for this channel
	// (seq 0), so a sender sees their pending messages in the thread
	// (docs/rt_offline.md, D4). Head page only -- deeper history pages are
	// not "where they will eventually land". The channel comes from the read
	// result rather than a second resolution (which costs an RPC and fails
	// exactly when offline). Best-effort, like name resolution; anything
	// already delivered into the page (the finalize race window) is deduped.
	if before == 0 && page.Chid != (proto.RTChannelID{}) {
		pend, perr := d.pendingMsgViews(m, rtp, appID, page.Chid)
		if perr != nil {
			m.Warnw("GetThreadView", "stage", "pending", "err", perr)
		} else {
			delivered := make(map[proto.RTMsgID]bool, len(msgs))
			for i := range msgs {
				delivered[msgs[i].MsgID] = true
			}
			for _, pv := range pend {
				if !delivered[pv.Msg.MsgID] {
					ret.Pending = append(ret.Pending, pv)
				}
			}
		}
	}

	// Viewing a page implies reading it: advance the read pointer to the
	// newest message shown, so unread counts (and the viewer's other devices)
	// catch up on the next inbox sync. The pointer is monotonic server-side --
	// stale marks no-op -- so paging back through history never regresses it.
	// Best-effort: the read itself already succeeded.
	if len(msgs) > 0 {
		maxSeq := msgs[0].Seq
		for i := range msgs[1:] {
			maxSeq = max(maxSeq, msgs[i+1].Seq)
		}
		// The page names the channel it resolved; no second listing. The
		// head page's mark goes out only now that the page is built and
		// verified, and without holding up the view (markLater).
		switch {
		case before == 0 && page.Chid != (proto.RTChannelID{}):
			d.markLater(m, page.Chid, maxSeq)
			err = nil
		case page.Chid != (proto.RTChannelID{}):
			err = d.readThroughChid(m, page.Chid, maxSeq, false, false)
		default:
			err = d.ReadThrough(m, team, appID, channel, maxSeq)
		}
		if err != nil {
			m.Warnw("GetThreadView", "stage", "readThrough", "err", err)
		}
	}
	return &ret, nil
}

// laterMarkTimeout bounds the server attempt of a mark sent after its view
// returned (markLater). A mark that can't get through in that time is queued
// for the outbox drain like any mark the server didn't take; it must not
// hold a connection attempt open for the whole default call timeout.
const laterMarkTimeout = 20 * time.Second

// markLater marks chid read through seq once the view that built, verified
// and showed the page through seq has returned, so the mark costs the view no
// round trip and is never sent for a page that failed. Before the view
// returns, it raises the channel's local read floor, so the user's inbox shows
// the read at once (readFloors). The send runs on a fresh context
// (libclient.DetachFromOperation) carrying only the view's log tags: not
// cancelled with the view, not in its RPC stats, and outside its load-me and
// prefetch scopes. It is bounded by laterMarkTimeout; a mark the server
// didn't take (unreachable, or out of time) is queued for the outbox drain,
// as any mark is. A mark the server rejected retracts its floor.
func (d *Minder) markLater(m MetaContext, chid proto.RTChannelID, seq proto.RTMsgSeq) {
	local := NewMetaContext(libclient.DetachFromOperation(m.Base()))
	d.app.readFloors.raise(chid, seq)
	done := d.app.laterMarks.start()
	go func() {
		defer done()
		send, cancel := local.Base().WithContextTimeout(laterMarkTimeout)
		defer cancel()
		err := d.attemptReadThrough(NewMetaContext(send), chid, seq, false, false)
		switch {
		case err == nil:
			err = d.clearPendingMarks(local,
				map[pendingKey]proto.RTMsgSeq{{chid: chid, explicit: false}: seq})
		case core.IsTransportError(err):
			err = d.queuePendingMark(local, chid, seq, false, false)
		default:
			d.app.readFloors.retract(chid, seq)
		}
		if err != nil {
			local.Warnw("GetThreadView", "stage", "markLater", "err", err)
		}
	}()
}

// WaitLaterMarks waits until every mark markLater started has been sent or
// queued: GetThreadView returns before its head page's read pointer moves on
// the server, so a caller (a test) that needs the server to have the moved
// pointer waits here first. The local inbox needs no wait (readFloors).
func (d *Minder) WaitLaterMarks() {
	_ = d.app.laterMarks.wait(context.Background())
}

// threadMessageToView converts a decrypted ThreadMessage to the app-layer
// RTMsgView, attaching the sender's display name from names if resolved.
func threadMessageToView(
	msg *ThreadMessage,
	names map[proto.UID]proto.NameUtf8,
) lcl.RTMsgView {
	ret := lcl.RTMsgView{
		Seq:        msg.Seq,
		MsgID:      msg.MsgID,
		PrevID:     msg.PrevID,
		PrevSeq:    msg.PrevSeq,
		Typ:        msg.Typ,
		Sender:     msg.Sender,
		SentAtTime: msg.SentAtTime,
		InsertTime: msg.InsertTime,
		Body:       msg.Body,
	}
	if msg.Sender != nil && msg.Sender.IsUser() {
		if uid, err := msg.Sender.UID(); err == nil {
			if nm, ok := names[uid]; ok {
				ret.SenderName = &nm
			}
		}
	}
	return ret
}

// partyResult carries a team load run alongside a server read.
type partyResult struct {
	rtp *RTParty
	err error
}

// Get the num most recent messages that we don't already have.
func (d *Minder) GetThreadRecentMsgs(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	num uint,
) (
	*ThreadReadResult,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	if num == 0 {
		num = 128
	}
	inc := -1

	// The head page asks the server, which refuses a channel the caller cannot
	// see; an id needs no listing to be found. The one answer served without
	// the server (the degraded read below) checks the listing first. And the
	// request needs
	// nothing from the team -- only the channel id and how far the local cache
	// goes -- so for a channel named by id, load the team (which may itself
	// take round trips after a restart) alongside the read rather than before
	// it. The team's keys are needed only to open the messages, below.
	var irr *initReqResult
	var partyC chan partyResult
	if t, terr := channel.GetT(); terr == nil && t == lcl.RTChannelSpecifierType_ID {
		partyC = make(chan partyResult, 1)
		go func() {
			rtp, err := d.base.GetParty(m.Base(), team)
			partyC <- partyResult{rtp: rtp, err: err}
		}()
		pr, cli, err := d.clientLocal(m.Base(), d.au)
		if err != nil {
			<-partyC
			return nil, err
		}
		irr = &initReqResult{
			hostId: pr.Chain().HostID(),
			ch:     &lcl.RTChannelMetadataPlaintext{Id: channel.Id()},
			cli:    cli,
			appID:  appID,
			// Not listed: the degraded read must confirm visibility before
			// serving the cache (confirmVisibleForCachedRead).
			resolvedBy: resolveIDWithoutListing,
		}
	} else {
		irr, err = d.initReq(m, team, appID, channel, resolveIDWithoutListing)
		if err != nil {
			return nil, err
		}
	}
	// waitParty joins the team load started above, if any.
	waitParty := func() error {
		if partyC == nil {
			return nil
		}
		res := <-partyC
		partyC = nil
		if res.err != nil {
			return res.err
		}
		irr.rtp = res.rtp
		return nil
	}

	sess := newMsgSession()

	cachedMsgsEnc, err := dbGetRecentMsgs(
		m,
		d.au,
		irr.ch.Id,
		num,
	)
	if err != nil {
		_ = waitParty()
		return nil, err
	}
	// Cached rows carry their seq in the clear, and opening them is one to
	// one, so the newest cached seq is known before the team is.
	var stopAt proto.RTMsgSeq
	if len(cachedMsgsEnc) > 0 {
		stopAt = cachedMsgsEnc[0].Seq
	}
	d.serverRecentReads.Add(1)
	var fresh rem.RTMsgList
	if d.testHooks != nil && d.testHooks.ReadsFail != nil {
		err = d.testHooks.ReadsFail
	} else {
		fresh, err = irr.cli.RtGetThreadRecents(
			m.Ctx(),
			rem.RtGetThreadRecentsArg{
				Ch:     irr.ch.Id,
				StopAt: stopAt,
				Lim:    uint64(num),
			},
		)
	}
	if perr := waitParty(); perr != nil {
		return nil, perr
	}
	cached, cerr := d.decodeMsgs(
		m,
		irr.rtp,
		appID,
		irr.ch.Id,
		cachedMsgsEnc,
	)
	if cerr != nil {
		return nil, cerr
	}
	if err != nil {
		// Degraded read (docs/rt_offline.md, D4): serve the cached tail,
		// flagged stale. An empty cache still errors, and so does a channel
		// no longer in the caller's listing.
		if core.IsTransportError(err) && len(cached) > 0 {
			if verr := d.confirmVisibleForCachedRead(m, irr, channel); verr != nil {
				return nil, verr
			}
			end := min(int(num), len(cached))
			return staleRead(cached[0:end], irr.ch.Id, err), nil
		}
		return nil, err
	}
	return d.finishRecents(m, sess, irr, appID, num, inc, fresh, cached)
}

// finishRecents opens a recents reply, merges it with the cached tail and
// fills any holes, as the head page has always done.
func (d *Minder) finishRecents(
	m MetaContext,
	sess *msgSession,
	irr *initReqResult,
	appID proto.RTAppID,
	num uint,
	inc int,
	fresh rem.RTMsgList,
	cached []ThreadMessage,
) (
	*ThreadReadResult,
	error,
) {
	var err error
	d.hookRecentsRes(&fresh)
	err = sess.loadFromServer(extractAllSeqIDPairsFromMsgList(fresh.Lst))
	if err != nil {
		return nil, err
	}
	freshPlain, err := d.decodeAndCacheServerMsgs(
		m,
		sess,
		irr,
		fresh.Lst)
	if err != nil {
		return nil, err
	}

	// All of the fresh messages fill up the window, so can just return here.
	if len(freshPlain) >= int(num) {
		return serverRead(freshPlain, cached, irr.ch.Id, false), nil
	}

	// in order, but with holes
	combined := append(freshPlain, cached...)
	holes, err := findHoles(combined)
	if err != nil {
		return nil, err
	}
	if len(holes) == 0 {
		end := min(int(num), len(combined))
		return serverRead(combined[0:end], cached, irr.ch.Id, false), nil
	}

	d.serverThreadReads.Add(1)
	var fillers rem.RTThreadPage
	if d.testHooks != nil && d.testHooks.ReadsFail != nil {
		err = d.testHooks.ReadsFail
	} else {
		fillers, err = irr.cli.RtGetThread(
			m.Ctx(),
			rem.RTThreadQuery{
				ChannelID: irr.ch.Id,
				Seqs:      holes,
			},
		)
	}
	if err != nil {
		// Degraded fill: what we have, ordered but holey, flagged stale.
		if core.IsTransportError(err) {
			end := min(int(num), len(combined))
			return staleRead(combined[0:end], irr.ch.Id, err), nil
		}
		return nil, err
	}
	d.hookReadRes(&fillers)
	// Same session as the recents fetch above (additive, no reset), so the
	// fillers are cross-checked against the recents page: equivocation between
	// the two batches and prev pointers from a filler into a recents message are
	// both caught here.
	err = sess.loadFromServer(extractAllSeqIDPairsFromRTThreadPage(&fillers))
	if err != nil {
		return nil, err
	}

	fillerPlain, err := d.decodeAndCacheServerMsgs(m, sess, irr, fillers.SeqMsgs)
	if err != nil {
		return nil, err
	}
	// we have to sort these messages as they come back randomly from the server.
	// since we are going to merge them just below
	err = sortMsgs(fillerPlain, inc)
	if err != nil {
		return nil, err
	}
	ret := merge(combined, fillerPlain, inc)
	// Trim to the requested window, matching the no-holes path above.
	end := min(int(num), len(ret))
	return serverRead(ret[0:end], cached, irr.ch.Id, false), nil
}

func (d *Minder) decodeMsgs(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	chid proto.RTChannelID,
	msgs []lib.RTMsgCachedWithSeq,
) (
	[]ThreadMessage,
	error,
) {
	out := make([]ThreadMessage, 0, len(msgs))
	for _, msg := range msgs {
		body, cm, err := d.openMessage(m, rtp, appID,
			msg.Cm.Md.Md, msg.Cm.Mw, msg.Cm.Md.Sender, msg.Cm.Sit, chid)
		if err != nil {
			return nil, err
		}
		var snd *proto.PartyID
		if cm.Md.Sender != nil {
			snd = &cm.Md.Sender.Party
		}
		out = append(out, ThreadMessage{
			Seq:                      msg.Seq,
			MsgID:                    cm.Md.Md.MsgID,
			PrevID:                   cm.Md.Md.PrevID,
			PrevSeq:                  cm.Md.Md.PrevSeq,
			Typ:                      cm.Md.Md.Typ,
			Sender:                   snd,
			SenderFurtherAttribution: cm.Md.Md.FurtherUserAttribution,
			SentAtTime:               cm.Md.Md.SendTime,
			InsertTime:               cm.Sit,
			Body:                     body,
		})
	}
	return out, nil
}

func (d *Minder) validateMetadata(
	m MetaContext,
	sess *msgSession,
	chid proto.RTChannelID,
	q proto.RTMsgSeq,
	prevSeq proto.RTMsgSeq,
	prevID proto.RTMsgID,
) error {
	if !prevSeq.IsValid() {
		return nil
	}
	if q <= prevSeq {
		return core.RTMsgOrderError(
			fmt.Sprintf("server returned msg @%d <= prev @%d", q, prevSeq),
		)
	}
	if prevID.IsZero() {
		return core.RTMsgOrderError("need a prevID if prev sequence is specified")
	}
	found, ok := sess.idMap[prevID]
	if ok && found != prevSeq {
		s, err := prevID.RTID().StringErr()
		if err != nil {
			s = "msg error: " + err.Error()
		}
		return core.RTMsgOrderError(
			fmt.Sprintf("disagreement for id=%s; %d != %d", s, found, prevSeq),
		)
	}
	err := d.validateMsgSeqToIDMapping(m, chid, prevSeq, prevID)
	if err != nil {
		return err
	}
	return nil
}

func (d *Minder) decodeAndVerifyMsg(
	m MetaContext,
	sess *msgSession,
	irr *initReqResult,
	msg rem.RTMsg,
) (
	*ThreadMessage,
	*proto.RTMsgCached,
	error,
) {
	body, cm, err := d.openMessageWithRTMsg(m, irr, msg)
	if err != nil {
		return nil, nil, err
	}
	err = d.validateMetadata(m, sess, irr.ch.Id, msg.Seq, msg.Md.PrevSeq, msg.Md.PrevID)
	if err != nil {
		return nil, nil, err
	}
	ret := ThreadMessage{
		Seq:                      msg.Seq,
		MsgID:                    msg.Md.MsgID,
		PrevID:                   msg.Md.PrevID,
		PrevSeq:                  msg.Md.PrevSeq,
		Typ:                      msg.Md.Typ,
		Sender:                   msg.Sender,
		SenderFurtherAttribution: msg.Md.FurtherUserAttribution,
		SentAtTime:               msg.Md.SendTime,
		InsertTime:               msg.InsertTime,
		Body:                     body,
	}
	return &ret, cm, nil
}

// decodeAndCacheServerMsgs decrypts each server message into a ThreadMessage for the
// caller and writes the decrypted bodies into the local cache. Shared by
// GetThread (paged range) and GetMsgs (arbitrary set of seqs). hostId
// is the host ID of the server that sent the messages, plumbed through
// from the client host chain.
func (d *Minder) decodeAndCacheServerMsgs(
	m MetaContext,
	sess *msgSession,
	irr *initReqResult,
	msgs []rem.RTMsg,
) (
	[]ThreadMessage,
	error,
) {
	out := make([]ThreadMessage, 0, len(msgs))
	cachePuts := make([]proto.RTMsgCachedWithSeq, 0, len(msgs))
	for _, msg := range msgs {
		tm, cm, err := d.decodeAndVerifyMsg(m, sess, irr, msg)
		if err != nil {
			return nil, err
		}
		out = append(out, *tm)
		cachePuts = append(cachePuts, proto.RTMsgCachedWithSeq{
			Cm:  *cm,
			Seq: msg.Seq,
		})
	}
	err := d.dbPutMsgs(m, cachePuts)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetMsgs fetches and decrypts an arbitrary set of messages from the named
// channel by seq. Used to fill holes between locally-cached messages and a
// paged GetThread fetch. Only messages that exist server-side are returned
// (each carries its own Seq); requested seqs with no message are omitted, so
// the result may be shorter than `seqs` and in unspecified order. tier
// disambiguates when a name exists in more than one tier; pass nil when the
// name is unique.
func (d *Minder) GetMsgs(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	seqs []proto.RTMsgSeq,
) (
	[]ThreadMessage,
	error,
) {
	err := assertTeam(team)
	if err != nil {
		return nil, err
	}
	irr, err := d.initReq(m, team, appID, channel, resolveByListing)
	if err != nil {
		return nil, err
	}
	sess := newMsgSession()
	page, err := irr.cli.RtGetThread(m.Ctx(), rem.RTThreadQuery{
		ChannelID: irr.ch.Id,
		Seqs:      seqs,
	})
	if err != nil {
		return nil, err
	}
	d.hookReadRes(&page)
	err = sess.loadFromServer(extractAllSeqIDPairsFromRTThreadPage(&page))
	if err != nil {
		return nil, err
	}
	return d.decodeAndCacheServerMsgs(m, sess, irr, page.SeqMsgs)
}

func (d *Minder) dbPutMsgs(
	m MetaContext,
	v []proto.RTMsgCachedWithSeq,
) error {
	for _, x := range v {
		err := d.cacheMsgID(x.Seq, x.Cm.Md.Md.MsgID)
		if err != nil {
			return err
		}
	}
	return dbPutMsgs(m, d.au, v)
}

func (d *Minder) validateMsgSeqToIDMapping(
	m MetaContext,
	chid proto.RTChannelID,
	q proto.RTMsgSeq,
	i proto.RTMsgID,
) error {
	tmp, ok := d.msgIDCache.Get(i)

	if ok {
		if tmp == q {
			return nil
		}
		s, err := i.RTID().StringErr()
		if err != nil {
			s = "msg encode error: " + err.Error()
		}
		return core.RTMsgOrderError(
			fmt.Sprintf(
				"bad mapping: expected %s -> %d but got %d",
				s, i, tmp,
			))
	}

	msgs, err := dbGetMsgs(m, d.au, chid, q, q)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		// We don't have the prev message anywhere we can consult (this page, the
		// id-cache, or the local DB), so we can't check that prevID maps to
		// prevSeq -- accept it. Known gap: the message is then cached as
		// "validated", and per the trust model (cached == already-validated) we
		// never recheck it, even if we later learn the prev's seq->id mapping and
		// could retroactively catch a lie.
		// TODO(chat): revisit prev pointers when their target later becomes known.
		return nil
	}
	if len(msgs) != 1 {
		return core.RTMsgOrderError(fmt.Sprintf("too many rows for seq=%d", q))
	}
	msg := msgs[0]
	if !msg.Cm.Md.Md.MsgID.Eq(i) {
		return core.RTMsgOrderError(fmt.Sprintf("msg ID clash for seq=%d", q))
	}
	return nil
}

type seqIDPair struct {
	id  proto.RTMsgID
	seq proto.RTMsgSeq
}

func (s *msgSession) loadFromServer(v []seqIDPair) error {
	for _, x := range v {
		existing, ok := s.idMap[x.id]
		if ok && existing != x.seq {
			s, err := x.id.RTID().StringErr()
			if err != nil {
				s = "id error: " + err.Error()
			}
			return core.RTMsgOrderError(
				fmt.Sprintf("conflicting sequence numbers for msg ID %s", s),
			)
		}
		s.idMap[x.id] = x.seq
	}
	return nil
}

func extractAllSeqIDPairsFromMsgList(l []rem.RTMsg) []seqIDPair {
	ret := make([]seqIDPair, 0, len(l))
	for _, m := range l {
		ret = append(ret, seqIDPair{seq: m.Seq, id: m.Md.MsgID})
	}
	return ret

}

func extractAllSeqIDPairsFromRTThreadPage(p *rem.RTThreadPage) []seqIDPair {
	var ret []seqIDPair
	for _, r := range p.RangeMsgs {
		tmp := extractAllSeqIDPairsFromMsgList(r.Lst)
		ret = append(ret, tmp...)
	}
	tmp := extractAllSeqIDPairsFromMsgList(p.SeqMsgs)
	ret = append(ret, tmp...)
	return ret
}

// SetPushToken registers or refreshes this device's push token with the
// user's home realtime server, so a push server can wake this device for
// new messages. enabled=false is the opt-out; the row is kept so the
// server can distinguish "opted out" from "never registered". background
// (fork-only) says this device's app handles silent invite pushes, which it
// then gets with enabled=false too.
//
// The device verify-key id namespaces this user's rows across their
// devices. It is a hint only — the row is always scoped to the
// authenticated uid, never to a caller-supplied identity.
func (d *Minder) SetPushToken(
	m MetaContext,
	platform proto.RTPushPlatform,
	token proto.RTPushToken,
	enabled bool,
	background bool,
) error {
	// UserContext.Devkey lazy-loads (a passphrase-backed user may not have
	// the key materialized yet); the raw PrivKeys getter would return a
	// spurious KeyNotFoundError in that state.
	dk, err := d.au.Devkey(m.Ctx())
	if err != nil {
		return err
	}
	eid, err := dk.EntityID()
	if err != nil {
		return err
	}
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtSetPushToken(m.Ctx(), rem.RtSetPushTokenArg{
		Platform:   platform,
		Token:      token,
		DeviceKey:  eid,
		Enabled:    enabled,
		Background: background,
	})
}

// GrantChannelMember adds uid to a private channel's ACL and fans them in.
// Caller must be a channel owner or a team admin. Fork-only; see
// docs/rt-private-channel-acl.md.
func (d *Minder) GrantChannelMember(
	m MetaContext,
	chid proto.RTChannelID,
	uid proto.UID,
	owner bool,
) error {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtChannelGrant(m.Ctx(), rem.RtChannelGrantArg{
		ChannelID: chid,
		Uid:       uid,
		Owner:     owner,
	})
}

// RevokeChannelMember removes uid from a private channel's ACL and drops their
// delivery row. It does NOT rekey the team, so a revoked member who kept their
// keys can still read ciphertext they already hold.
func (d *Minder) RevokeChannelMember(
	m MetaContext,
	chid proto.RTChannelID,
	uid proto.UID,
) error {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtChannelRevoke(m.Ctx(), rem.RtChannelRevokeArg{
		ChannelID: chid,
		Uid:       uid,
	})
}

// resolveChannelID resolves a channel specifier to its id, for the ACL
// operations below: they address the channel by id on the wire, but agent
// callers hold only a name. Resolution goes through the caller's own channel
// listing, so a private channel resolves only for its members (and never
// for a team admin outside it -- librt hides unreadable rows).
func (d *Minder) resolveChannelID(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
) (
	proto.RTChannelID,
	error,
) {
	var zed proto.RTChannelID
	err := assertTeam(team)
	if err != nil {
		return zed, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return zed, err
	}
	ch, err := d.resolveChannel(m, rtp, appID, channel)
	if err != nil {
		return zed, err
	}
	return ch.Id, nil
}

// GrantChannelMemberIn is GrantChannelMember addressing the channel by
// specifier rather than id.
func (d *Minder) GrantChannelMemberIn(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	uid proto.UID,
	owner bool,
) error {
	chid, err := d.resolveChannelID(m, team, appID, channel)
	if err != nil {
		return err
	}
	return d.GrantChannelMember(m, chid, uid, owner)
}

// RevokeChannelMemberIn is RevokeChannelMember addressing the channel by
// specifier rather than id.
func (d *Minder) RevokeChannelMemberIn(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
	uid proto.UID,
) error {
	chid, err := d.resolveChannelID(m, team, appID, channel)
	if err != nil {
		return err
	}
	return d.RevokeChannelMember(m, chid, uid)
}

// ChannelMembersIn is ChannelMembers addressing the channel by specifier
// rather than id.
func (d *Minder) ChannelMembersIn(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	channel lcl.RTChannelSpecifier,
) (
	[]rem.RTChannelAclEntry,
	error,
) {
	chid, err := d.resolveChannelID(m, team, appID, channel)
	if err != nil {
		return nil, err
	}
	return d.ChannelMembers(m, chid)
}

// ChannelMembers lists a private channel's ACL, including who granted each
// member -- the audit trail that makes an admin's self-grant visible to the
// channel rather than invisible. Readable by any channel member.
func (d *Minder) ChannelMembers(
	m MetaContext,
	chid proto.RTChannelID,
) (
	[]rem.RTChannelAclEntry,
	error,
) {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, err
	}
	return cli.RtChannelMembers(m.Ctx(), chid)
}

// Fork-only delegated push release (server/realtime/pushhold.go).

// pushHoldTeam resolves a team config to the TeamID the hold RPCs take.
func (d *Minder) pushHoldTeam(m MetaContext, team lcl.ConfigTeam) (proto.TeamID, error) {
	var zed proto.TeamID
	if err := assertTeam(team); err != nil {
		return zed, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return zed, err
	}
	fqt := rtp.plcn.FQParty().FQTeam()
	if fqt == nil {
		return zed, core.InternalError("teamID of chat party was unexpectedly nil")
	}
	return fqt.Team, nil
}

// SetPushHold places (or takes over) the team's push hold with the caller as
// holder. Team admin only.
func (d *Minder) SetPushHold(m MetaContext, team lcl.ConfigTeam, appID proto.RTAppID) error {
	tid, err := d.pushHoldTeam(m, team)
	if err != nil {
		return err
	}
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtSetPushHold(m.Ctx(), rem.RtSetPushHoldArg{Team: tid, AppID: appID})
}

// ClearPushHold removes the team's push hold, releasing every push it held.
// Team admin only.
func (d *Minder) ClearPushHold(m MetaContext, team lcl.ConfigTeam, appID proto.RTAppID) error {
	tid, err := d.pushHoldTeam(m, team)
	if err != nil {
		return err
	}
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtClearPushHold(m.Ctx(), rem.RtClearPushHoldArg{Team: tid, AppID: appID})
}

// ReleasePushes decides a channel's held pushes up to throughSeq. Holder only.
func (d *Minder) ReleasePushes(
	m MetaContext,
	chid proto.RTChannelID,
	throughSeq proto.RTMsgSeq,
	keep []proto.UID,
	drop []rem.RTPushDrop,
) error {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtReleasePushes(m.Ctx(), rem.RtReleasePushesArg{
		ChannelID:  chid,
		ThroughSeq: throughSeq,
		Keep:       keep,
		Drop:       drop,
	})
}

// NotifyMembers queues one content-free push per entry whose member can read
// the channel. Holder only.
func (d *Minder) NotifyMembers(
	m MetaContext,
	chid proto.RTChannelID,
	entries []rem.RTPushNotify,
) error {
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return err
	}
	return cli.RtNotifyMembers(m.Ctx(), rem.RtNotifyMembersArg{
		ChannelID: chid,
		Entries:   entries,
	})
}

// nameRoleForTier gives the role a channel's name box is sealed at.
//
// It is a property of the channel's TIER, never of the caller's own role: a
// bottom-tier channel's name is readable by every member so that all of them
// can detect a name collision, and an admin-tier channel's name only by admins.
// Sealing a rename at the caller's role instead would either hand an
// admin-tier channel's name to ordinary members, or lock members out of a name
// they could read a moment earlier.
//
// Both channel creation and rename derive the role here rather than inline, so
// the two can never disagree. The server rejects a box sealed at any other
// role (checkNameBoxRole), so a client that gets this wrong fails loudly
// instead of persisting an unreadable or over-shared name.
func nameRoleForTier(tier proto.RTChannelTier) proto.Role {
	if tier == proto.RTChannelTier_Admin {
		return proto.AdminRole
	}
	return proto.MinRTRole
}

// keyMgrForRole builds a sealing key manager for one role, turning the "this
// caller holds no key at that role" case into an error rather than a panic.
//
// PrivateKeysForRole returns (nil, nil) when the caller has no keys for the
// role -- not an error, just an absence -- and calling Current() on that nil
// sequence panics. It is reachable: the server deliberately lets a team admin
// manage a channel whose read role sits above their own, so editing such a
// channel's description asks for a key the admin does not hold.
func keyMgrForRole(
	m MetaContext,
	rtp *RTParty,
	appID proto.RTAppID,
	role proto.Role,
	what string,
) (
	*KeyMgr,
	error,
) {
	seq, err := rtp.PLCNode().SKM().PrivateKeysForRole(m.Base(), role)
	if err != nil {
		return nil, err
	}
	if seq == nil {
		return nil, core.KeyNotFoundError{Which: what}
	}
	cur := seq.Current()
	if cur == nil {
		return nil, core.KeyNotFoundError{Which: what}
	}
	return NewKeyMgr(cur, appID)
}

// ChannelUpdate is what UpdateChannel changes. A nil field is left as it is.
type ChannelUpdate struct {
	// Name is the channel's new name. It may not be empty.
	Name *proto.RTChannelName
	// Desc is the channel's new description. A pointer to the empty
	// description clears it.
	Desc *proto.RTChannelDesc
	// AllowDuplicateName is as on MakeChannelOpts: it skips the name-collision
	// check and the refusal of "general". The empty name stays refused.
	AllowDuplicateName bool
}

// UpdateChannel renames a channel and/or sets or clears its description.
// Admin-only, enforced by the server.
//
// Retries a lost metadata CAS the same way MakeChannel does: another device
// mutating the same channel bumps its seqno, and the next attempt re-reads it.
func (d *Minder) UpdateChannel(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	spec lcl.RTChannelSpecifier,
	upd ChannelUpdate,
) error {
	if upd.Name == nil && upd.Desc == nil {
		return core.BadArgsError("channel update changes nothing")
	}
	// The default channel carries the EMPTY name, and "general" is its
	// reserved alias (MakeChannel refuses both). Renaming onto either would
	// produce a second default channel -- and at a different tier the
	// collision check would not even catch it, since names are compared
	// per-tier. A caller that identifies channels by id (AllowDuplicateName)
	// treats "general" as an ordinary name; the empty name stays refused,
	// because None-specifier lookups resolve it.
	//
	// Renaming the nameless default channel itself (FROM the empty name)
	// stays allowed in the fork, unlike upstream #376: the app's one-time
	// #general migration renames it to "general" (with AllowDuplicateName).
	// See the Local row in SECO-UPSTREAM.md.
	if nm := upd.Name; nm != nil &&
		(nm.IsEmpty() || (nm.Eq(proto.RTGeneralChannel) && !upd.AllowDuplicateName)) {
		return core.RTGenericError("cannot rename a channel to the default channel's name")
	}
	return d.retryOnRace(m, nil, func() error {
		return d.updateChannelOneAttempt(m, team, appID, spec, upd)
	})
}

// SetChannelArchived archives or unarchives a channel. Admin-only, enforced by
// the server.
//
// Unarchiving needs no name-collision check: an archived channel keeps its
// place in the team's channel list precisely so that nothing can take its name
// while it is away.
func (d *Minder) SetChannelArchived(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	spec lcl.RTChannelSpecifier,
	archived bool,
) error {
	return d.retryOnRace(m, nil, func() error {
		_, ch, _, cli, err := d.loadChannelForMutation(m, team, appID, spec, false)
		if err != nil {
			return err
		}
		// The default channel is never archived. The client can recognise it by
		// name, which the server cannot. Private channels are excluded for the
		// same reason the server excludes them: a private channel may also
		// carry an empty name, and it is never the team's default one, so
		// testing the name alone would wrongly refuse to archive it.
		if archived && !ch.Private && ch.Name.IsEmpty() {
			return core.RTGenericError("cannot archive a team's default channel")
		}
		return cli.RtSetChannelArchived(m.Ctx(), rem.RtSetChannelArchivedArg{
			Chid:     ch.Id,
			Seqno:    ch.Seqno,
			Archived: archived,
		})
	})
}

// retryOnRace runs f, retrying with backoff while it loses a metadata CAS
// (RTRaceError). Shared by channel creation and the channel mutations. onRace,
// if non-nil, is called with the attempt number before each retry; tests use
// it to observe races.
func (d *Minder) retryOnRace(
	m MetaContext,
	onRace func(int),
	f func() error,
) error {
	sleepDur := time.Millisecond
	numTries := 5
	for i := range numTries {
		err := f()
		if err == nil {
			return nil
		}
		var raceErr core.RTRaceError
		if !errors.As(err, &raceErr) || i == numTries-1 {
			return err
		}
		if onRace != nil {
			onRace(i)
		}
		m.Warnw("race condition on channel metadata update", "iter", i, "sleep", sleepDur)
		time.Sleep(sleepDur)
		sleepDur *= 2
	}
	return core.RTRaceError{Which: "channels"}
}

// loadChannelForMutation resolves the channel a mutation addresses and returns
// it together with the party and the server client. The resolved metadata
// carries the seqno the mutation CASes on, read fresh on every attempt so a
// retry sees the winner's bump.
func (d *Minder) loadChannelForMutation(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	spec lcl.RTChannelSpecifier,
	checkNames bool,
) (
	*RTParty,
	*lcl.RTChannelMetadataPlaintext,
	*lcl.RTChannelSetForTeam,
	*rem.RealTimeClient,
	error,
) {
	if err := assertTeam(team); err != nil {
		return nil, nil, nil, nil, err
	}
	rtp, err := d.base.GetParty(m.Base(), team)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	// One listing per attempt, reused for both jobs it has to do: resolving
	// the channel (and its current seqno, which the mutation CASes on) and, for
	// a rename, checking the new name against the team. Re-listing for the
	// second would double the network cost of every retry. Pass checkNames
	// when the listing will be used for that check; see
	// listAllChannelsForNameCheck.
	listFn := d.listAllChannelsForTeam
	if checkNames {
		listFn = d.listAllChannelsForNameCheck
	}
	lst, err := listFn(m, rtp, appID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ch, err := resolveChannelInList(lst, spec)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	_, cli, err := d.clientLocal(m.Base(), d.au)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return rtp, ch, lst, cli, nil
}

func (d *Minder) updateChannelOneAttempt(
	m MetaContext,
	team lcl.ConfigTeam,
	appID proto.RTAppID,
	spec lcl.RTChannelSpecifier,
	upd ChannelUpdate,
) error {
	// Only a rename checks names, so only a rename needs the strict listing.
	// That includes a private channel, which is exempt from the check below
	// but is only known to be private once the listing has resolved it; a
	// rename of one fails, retryably, in a team where some row will not
	// decrypt.
	checkNames := upd.Name != nil && !upd.AllowDuplicateName
	rtp, ch, lst, cli, err := d.loadChannelForMutation(m, team, appID, spec, checkNames)
	if err != nil {
		return err
	}

	arg := rem.RtUpdateChannelArg{
		Chid:  ch.Id,
		Seqno: ch.Seqno,
		Desc:  rem.NewRTChannelDescUpdateDefault(rem.RTChannelDescUpdateType_Keep),
	}

	if upd.Name != nil {
		nm := *upd.Name

		// Name-collision check, against the same list the create path uses.
		// A private channel is exempt for the same reason it is at create:
		// the server cannot dedupe names it hides, so the list this is built
		// from is itself partial. Archived channels are NOT exempt -- their
		// names stay reserved, which is what makes unarchiving safe.
		if checkNames && !ch.Private {
			for _, other := range lst.Channels {
				if other.Id.Eq(ch.Id) {
					continue // renaming a channel to its own name is a no-op, not a clash
				}
				if other.Tier == ch.Tier && other.Name.Normalize().Eq(nm.Normalize()) {
					return core.RTChannelExistsError{}
				}
			}
		}

		// The name is sealed at the channel's tier role -- a property of the
		// CHANNEL, not of whoever is editing it. The server rejects a box at
		// any other role.
		nameKeyMgr, err := keyMgrForRole(m, rtp, appID, nameRoleForTier(ch.Tier), "channel name")
		if err != nil {
			return err
		}
		namePlain := proto.NewRTChannelNamePlaintextWithUtf8v1(nm)
		nameEnc, err := nameKeyMgr.SealIntoSecretBox(proto.RTKeyType_ChannelName, &namePlain)
		if err != nil {
			return err
		}
		arg.NameBox = nameEnc
	}

	if upd.Desc != nil {
		if upd.Desc.IsEmpty() {
			arg.Desc = rem.NewRTChannelDescUpdateDefault(rem.RTChannelDescUpdateType_Clear)
		} else {
			// Sealed at the channel's read role, as at creation.
			descKeyMgr, err := keyMgrForRole(m, rtp, appID, ch.Roles.Read, "channel description")
			if err != nil {
				return err
			}
			descPlain := proto.NewRTChannelDescPlaintextWithUtf8v1(*upd.Desc)
			descEnc, err := descKeyMgr.SealIntoSecretBox(proto.RTKeyType_ChannelDesc, &descPlain)
			if err != nil {
				return err
			}
			arg.Desc = rem.NewRTChannelDescUpdateWithSet(*descEnc)
		}
	}

	return cli.RtUpdateChannel(m.Ctx(), arg)
}
