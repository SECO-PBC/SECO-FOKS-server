// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-snowpack-rpc/rpc"
	"github.com/keybase/clockwork"
	"go.uber.org/zap"
)

type RpcClientMetaContexter interface {
	WithLogTag(string) RpcClientMetaContexter
	Background() RpcClientMetaContexter
	Infow(msg string, keysAndValues ...interface{})
	Warnw(msg string, keysAndValues ...interface{})
	RPCLogOptions() (rpc.LogOptions, error)
	Ctx() context.Context
	Log() *zap.Logger
	CnameResolver() CNameResolver
	NetworkConditioner() NetworkConditioner
}

type getXpRes struct {
	xp  rpc.Transporter
	err error
}

type refcount struct {
	time time.Time
	i    int
}

type connectionMgr struct {
	tlsConfig      *tls.Config
	remote         proto.TCPAddr
	clientCertHook func(context.Context) (*tls.Certificate, error)
	xp             rpc.Transporter
	eofCh          <-chan struct{}
	getXpCh        <-chan (chan<- getXpRes)
	refcountCh     <-chan refcount
	resetCh        <-chan (chan<- struct{})
	opts           *RpcClientOpts

	rcMu sync.Mutex
	rc   *refcount
}

func (c *connectionMgr) serve(m RpcClientMetaContexter) {
	m = m.Background().WithLogTag("connmgr")
	m.Infow("starting", "remote", c.remote)
	go c.xpLoop(m)
	go c.refcountLoop(m)
}

func (c *connectionMgr) setRefcount(m RpcClientMetaContexter, rc refcount) {
	c.rcMu.Lock()
	defer c.rcMu.Unlock()

	if c.rc == nil || !rc.time.Before(c.rc.time) {
		c.rc = &rc
		if c.opts.testRefcountUpdateCh != nil {
			c.opts.testRefcountUpdateCh <- rc.i
		}
	}
}

func (c *connectionMgr) refcountLoop(m RpcClientMetaContexter) {
	for {
		select {
		case <-c.eofCh:
			m.Infow("exiting refcount loop")
			if c.opts.testExitCh != nil {
				c.opts.testExitCh <- 1
			}
			return
		case rc := <-c.refcountCh:
			c.setRefcount(m, rc)
		}
	}
}

func (c *connectionMgr) checkIdle(m RpcClientMetaContexter) {
	c.rcMu.Lock()
	defer c.rcMu.Unlock()
	if c.rc == nil {
		return
	}
	now := c.opts.Clock.Now()
	if c.rc.i == 0 && now.Sub(c.rc.time) > c.opts.IdleTimeout {
		// xp is already nil when resetXp or getXp's dead-connection branch
		// dropped it and no re-dial succeeded since; the record still expires.
		if c.xp != nil {
			m.Infow("closing idle connection", "remote", c.remote)
			c.xp.Close()
			c.xp = nil
			liveConns.clear(c)
		}
		c.rc = nil
		if c.opts.testIdleDisconnectCh != nil {
			c.opts.testIdleDisconnectCh <- struct{}{}
		}
	}
}

func (c *connectionMgr) xpLoop(m RpcClientMetaContexter) {
	for {
		select {
		case <-c.eofCh:
			m.Infow("exiting xp loop")
			// Shutdown: close the connection too, or it stays open until the
			// server drops it.
			if c.xp != nil {
				c.xp.Close()
				c.xp = nil
			}
			liveConns.clear(c)
			if c.opts.testExitCh != nil {
				c.opts.testExitCh <- 0
			}
			return
		case <-c.opts.Clock.After(c.opts.PollInterval):
			c.checkIdle(m)
		case retCh := <-c.getXpCh:
			retCh <- c.getXp(m)
		case waitCh := <-c.resetCh:
			c.resetXp(m)
			waitCh <- struct{}{}
		}
	}
}

func (c *connectionMgr) resetXp(m RpcClientMetaContexter) {
	m.Infow("resetXp")
	if c.xp != nil {
		tmp := c.xp
		c.xp = nil
		liveConns.clear(c)
		tmp.Close()
	}
}

func (c *connectionMgr) getXp(m RpcClientMetaContexter) getXpRes {
	if c.xp != nil && c.xp.IsConnected() {
		return getXpRes{xp: c.xp}
	}

	if c.xp != nil {
		m.Infow("found dead connection")
		c.xp.Close()
		c.xp = nil
		liveConns.clear(c)
	}

	conn, err := c.connectLoop(m)
	if err != nil {
		return getXpRes{err: err}
	}
	err = conn.Handshake()
	if err != nil {
		return getXpRes{err: err}
	}
	opts, err := m.RPCLogOptions()
	if err != nil {
		return getXpRes{err: err}
	}

	lf := rpc.NewSimpleLogFactory(
		NewZapLogWrapper(m.Log()),
		opts,
	)
	wef := rem.RegMakeGenericErrorWrapper(ErrorToStatus)
	xp := rpc.NewTransport(m.Ctx(), conn, lf, nil, wef, RpcMaxSz)

	if c.opts != nil && c.opts.ConfigConnHook != nil {
		err = c.opts.ConfigConnHook(m.Ctx(), xp)
		if err != nil {
			m.Warnw("configConnHook", "err", err)
			return getXpRes{err: err}
		}
	}

	c.xp = xp
	liveConns.set(c, conn.NetConn())
	return getXpRes{xp: xp}
}

func (c *connectionMgr) makeTlsConfig(m RpcClientMetaContexter) (*tls.Config, error) {
	var cfg *tls.Config
	if c.tlsConfig != nil {
		cfg = c.tlsConfig.Clone()
	}
	if c.clientCertHook != nil {
		cert, err := c.clientCertHook(m.Ctx())
		if err != nil {
			m.Warnw("clientCertHook", "err", err)
			return nil, err
		}
		if cert != nil {
			cfg.Certificates = []tls.Certificate{*cert}
		}
	}
	if c.opts != nil && c.opts.ServerName != "" {
		cfg.ServerName = c.opts.ServerName
	}
	return cfg, nil
}

func resolve(r CNameResolver, addr proto.TCPAddr) (proto.TCPAddr, proto.Hostname, error) {
	var zed proto.TCPAddr
	var hn proto.Hostname
	if r == nil {
		return addr, hn, nil
	}
	host, port, err := addr.Split()
	if err != nil {
		return zed, hn, err
	}
	newHost := r.Resolve(host)
	if newHost == "" {
		return addr, hn, nil
	}

	ret := proto.NewTCPAddrPortOpt(newHost, port)
	return ret, host, nil
}

func (c *connectionMgr) tlsConfigureAndConnect(m RpcClientMetaContexter) (*tls.Conn, error) {
	cfg, err := c.makeTlsConfig(m)
	if err != nil {
		return nil, err
	}
	host, origHost, err := resolve(m.CnameResolver(), c.remote)
	if err != nil {
		return nil, err
	}
	if origHost != "" {
		cfg.ServerName = origHost.String()
	}

	var which string

	if c.opts != nil {
		which = c.opts.DebugName
	}
	m.Infow("connectMgr.dial",
		"host", host,
		"origHost", origHost,
		"remote", c.remote,
		"which", which)

	conn, err := tls.Dial("tcp", string(host), cfg)
	if err != nil {
		m.Warnw("connectMgr.dial", "host", host, "err", err)
		return nil, err
	}
	err = conn.Handshake()
	if err != nil {
		m.Warnw("connectMgr.handshake", "host", host, "err", err)
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *connectionMgr) runNetworkConditionerOnConnect(
	m RpcClientMetaContexter,
) error {
	if m.NetworkConditioner() == nil {
		return nil
	}
	err := m.NetworkConditioner().FailConnect(c.remote)
	if err == nil {
		return nil
	}
	m.Infow("connect", "remote", c.remote, "stage", "netcond", "err", err)
	return err
}

func (c *connectionMgr) connectLoop(m RpcClientMetaContexter) (*tls.Conn, error) {
	var conn *tls.Conn
	var err error
	wait := c.opts.MinConnectWait
	lim := c.opts.MaxConnectWait

	err = c.runNetworkConditionerOnConnect(m)
	if err != nil {
		return nil, err
	}

	for i := 0; i < c.opts.NumConnectAttempts; i++ {

		m.Infow("connect", "remote", c.remote, "try", i)
		conn, err = c.tlsConfigureAndConnect(m)
		if err == nil {
			m.Infow("connected")
			return conn, nil
		}
		m.Warnw("connect", "err", err, "try", i, "wait", wait, "errtype", fmt.Sprintf("%T", err))
		select {
		case <-c.eofCh:
			return nil, NewConnectError("connection closed while dialing", io.EOF)
		case <-c.opts.Clock.After(wait):
		}
		wait *= 2
		if wait > lim {
			wait = lim
		}
	}
	// A ConnectError, not io.EOF: this comes back from Connect, before Call2's
	// EOF mapping, and a bare EOF crosses the agent RPC as a plain error. Every
	// caller classifying failures by IsTransportError saw it as a refusal.
	return nil, NewConnectError("giving up dialing", io.EOF)
}

type RpcClient struct {
	sync.Mutex
	// refused: the optional methods this client's current connection
	// answered "method not found" (optional_method.go).
	refused       refusals
	tlsConfig     *tls.Config
	remote        proto.TCPAddr
	nOut          int
	killConnMgrCh chan<- struct{}
	getXpCh       chan<- (chan<- getXpRes)
	refcountCh    chan<- refcount
	resetCh       chan<- (chan<- struct{})
	opts          *RpcClientOpts
	cm            *connectionMgr
	dead          bool
	retiring      bool
	lastDone      time.Time // when nOut last dropped to zero
}

type RpcClientOpts struct {
	Timeout            time.Duration
	IdleTimeout        time.Duration
	PollInterval       time.Duration
	NumConnectAttempts int
	MaxConnectWait     time.Duration
	MinConnectWait     time.Duration
	ConfigConnHook     func(context.Context, rpc.Transporter) error

	DebugName  string
	ServerName string // if set, override TLS ServerName (for connecting to a pre-resolved IP)

	// For testing purposes
	Clock                clockwork.Clock
	testIdleDisconnectCh chan<- struct{}
	testRefcountUpdateCh chan<- int
	testExitCh           chan<- int
}

func NewRpcClientOpts() *RpcClientOpts {
	return &RpcClientOpts{
		Clock:              clockwork.NewRealClock(),
		Timeout:            300 * time.Second,
		IdleTimeout:        5 * time.Minute,
		PollInterval:       10 * time.Second,
		NumConnectAttempts: 20,
		MaxConnectWait:     30 * time.Second,
		MinConnectWait:     1 * time.Second,
	}
}

func (o *RpcClientOpts) WithName(s string) *RpcClientOpts {
	o.DebugName = s
	return o
}

func NewRpcClient(
	m RpcClientMetaContexter,
	addr proto.TCPAddr,
	rootCAs *x509.CertPool,
	clientCertHook func(context.Context) (*tls.Certificate, error),
	opts *RpcClientOpts,
) *RpcClient {
	if opts == nil {
		opts = NewRpcClientOpts()
	}

	var tlsConfig tls.Config
	if rootCAs != nil {
		tlsConfig.RootCAs = rootCAs
	}
	eofCh := make(chan struct{})
	getXpCh := make(chan (chan<- getXpRes), 100)
	refcountCh := make(chan refcount)
	resetCh := make(chan (chan<- struct{}))

	mgr := &connectionMgr{
		tlsConfig:      &tlsConfig,
		clientCertHook: clientCertHook,
		remote:         addr,
		eofCh:          eofCh,
		getXpCh:        getXpCh,
		resetCh:        resetCh,
		refcountCh:     refcountCh,
		opts:           opts,
	}

	go mgr.serve(m)

	res := &RpcClient{
		remote:        addr,
		tlsConfig:     &tlsConfig,
		killConnMgrCh: eofCh,
		getXpCh:       getXpCh,
		refcountCh:    refcountCh,
		resetCh:       resetCh,
		opts:          opts,
		cm:            mgr, // for testing
	}
	return res
}

// Shutdown stops c and closes its connection, failing any call still on it.
// Safe to call more than once, and after Retire.
func (c *RpcClient) Shutdown() {
	c.Lock()
	defer c.Unlock()
	c.shutdownLocked()
}

func (c *RpcClient) shutdownLocked() {
	if c.dead {
		return
	}
	c.dead = true
	close(c.killConnMgrCh)
}

// Retire shuts c down once it is idle: no call outstanding, and none ended
// within the last IdleTimeout, the same idleness after which its connection
// would be closed anyway (so a caller that fetched c just before it was
// replaced still gets to make its call). Checked every PollInterval. For a client replaced by a newer one
// while calls may be in flight on it; a call made after the shutdown fails
// fast, as on any shut-down client.
func (c *RpcClient) Retire() {
	c.Lock()
	if c.dead || c.retiring {
		c.Unlock()
		return
	}
	c.retiring = true
	if c.nOut == 0 {
		c.lastDone = c.now()
	}
	c.Unlock()
	go func() {
		for {
			<-c.opts.Clock.After(c.opts.PollInterval)
			if c.shutdownIfIdle() {
				return
			}
		}
	}()
}

func (c *RpcClient) shutdownIfIdle() bool {
	c.Lock()
	defer c.Unlock()
	if c.dead {
		return true
	}
	if c.nOut > 0 || c.now().Sub(c.lastDone) < c.opts.IdleTimeout {
		return false
	}
	c.shutdownLocked()
	return true
}

func (c *RpcClient) Reset() {
	waitCh := make(chan struct{})
	c.resetCh <- waitCh
	<-waitCh
}

func (c *RpcClient) now() time.Time {
	return c.opts.Clock.Now()
}

// acquire counts a call as outstanding, unless c is shut down. Checking and
// counting under one lock is what keeps Retire from shutting c down between
// a caller's check and its call. The refcount loop runs until Shutdown, which
// takes the same lock, so the send cannot block forever.
func (c *RpcClient) acquire() error {
	c.Lock()
	defer c.Unlock()
	if c.dead {
		return InternalError("attempt to use an RpcClient after Shutdown()")
	}
	c.nOut++
	c.refcountCh <- refcount{time: c.now(), i: c.nOut}
	return nil
}

// release ends a call acquire counted. After Shutdown the refcount loop is
// gone, so there is nothing to tell it.
func (c *RpcClient) release() {
	c.Lock()
	defer c.Unlock()
	c.nOut--
	if c.nOut == 0 {
		c.lastDone = c.now()
	}
	if c.dead {
		return
	}
	c.refcountCh <- refcount{time: c.now(), i: c.nOut}
}

func (c *RpcClient) isDead() bool {
	c.Lock()
	defer c.Unlock()
	return c.dead
}

func (c *RpcClient) Connect(ctx context.Context) (rpc.Transporter, error) {
	if c.isDead() {
		return nil, InternalError("attempt to use an RpcClient after Shutdown()")
	}
	retCh := make(chan getXpRes, 1)
	select {
	case c.getXpCh <- retCh:
	case <-ctx.Done():
		return nil, NewConnectError(
			"RpcClient.Connect failed at stage 1",
			ctx.Err(),
		)
	}
	select {
	case res := <-retCh:
		if res.err != nil {
			return nil, res.err
		}
		return res.xp, nil
	case <-ctx.Done():
		return nil, NewConnectError(
			"RpcClient.Connect failed at stage 2",
			ctx.Err(),
		)
	}
}

func (c *RpcClient) ConnectCli(ctx context.Context) (rpc.GenericClient, error) {
	xp, err := c.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return rpc.NewClient(xp, nil, nil), nil
}

func (c *RpcClient) Call(ctx context.Context, method rpc.Methoder, arg interface{}, res interface{}, timeout time.Duration) error {
	return NotImplementedError{}
}

func (c *RpcClient) CallCompressed(ctx context.Context, method rpc.Methoder, arg interface{}, res interface{}, cType rpc.CompressionType, timeout time.Duration) error {
	return NotImplementedError{}
}

func (c *RpcClient) Notify(ctx context.Context, method rpc.Methoder, arg interface{}, timeout time.Duration) error {
	return NotImplementedError{}
}

var _ rpc.GenericClient = (*RpcClient)(nil)

func (c *RpcClient) Call2(ctx context.Context, method rpc.Methoder, arg interface{}, res interface{}, timeout time.Duration, ew rpc.ErrorUnwrapper) error {

	if c.opts.Timeout > 0 {
		var canc func()
		ctx, canc = context.WithTimeout(ctx, c.opts.Timeout)
		defer canc()
	}

	name := method.String()

	// A reply fetched ahead for this exact call, by a batched call earlier in
	// the same operation, answers it without a round trip (see prefetch.go).
	if PrefetchScopeFromContext(ctx).serve(c, name, arg, res) {
		countPrefetchServed(ctx)
		return nil
	}

	// Counted as outstanding from before the connect, under the same lock
	// as the dead check (see acquire).
	if err := c.acquire(); err != nil {
		return err
	}
	defer c.release()
	connected := TimeStage(ctx, StageConnect)
	xp, err := c.Connect(ctx)
	connected()
	if err != nil {
		return err
	}
	// An optional method this connection's server said it doesn't have is
	// answered the same way here, without asking again: the caller falls
	// back to the older calls at no extra cost. Only for the connection the
	// refusal came over -- a re-dial may reach an upgraded server.
	optional := optionalMethodFromContext(ctx) == name
	if optional && c.refused.has(xp, name) {
		return rpc.NewMethodV2NotFoundError(0, 0, name)
	}
	gcli := rpc.NewClient(xp, nil, nil)

	// Every generated client funnels through here, so this is the one place
	// that sees all outbound traffic. Costs two wall-clock reads per call when
	// no collector is in scope, which is the common case; the Begin/End pair
	// is what lets a scope tell overlapping calls from sequential ones.
	st := RpcStatsFromContext(ctx)
	start := c.now()
	st.Begin(start)
	missing, err := applyRpcTestKnobs(ctx, name)
	switch {
	case err != nil:
	case missing:
		err = rpc.NewMethodV2NotFoundError(0, 0, name)
	default:
		err = gcli.Call2(ctx, method, arg, res, timeout, ew)
	}
	st.End(name, start, c.now(), err)
	if optional && IsMethodNotFound(err) {
		c.refused.note(xp, name)
	}

	if errors.Is(err, io.EOF) {
		return RPCEOFError{}
	}

	return err
}

func (c *RpcClient) Transport(ctx context.Context) (rpc.Transporter, error) {
	return c.Connect(ctx)
}

func MakeConfigConnHook(
	st proto.ServerType,
	hid proto.HostID,
	wcw WithContextWarner,
) func(context.Context, rpc.Transporter) error {

	if hid.IsZero() {
		return nil
	}

	type selector interface {
		SelectVHost(context.Context, proto.HostID) error
	}

	var clienter func(cli *rpc.Client) selector

	switch st {
	case proto.ServerType_Reg:
		clienter = func(cli *rpc.Client) selector {
			return NewRegClient(cli, wcw)
		}
	case proto.ServerType_KVStore:
		clienter = func(cli *rpc.Client) selector {
			return NewKVStoreClient(cli, wcw)
		}
	case proto.ServerType_MerkleQuery:
		clienter = func(cli *rpc.Client) selector {
			return NewMerkleQueryClient(cli, wcw)
		}
	default:
		break
	}

	if clienter == nil {
		return nil
	}

	return func(ctx context.Context, xp rpc.Transporter) error {
		gcli := rpc.NewClient(xp, nil, nil)
		cli := clienter(gcli)
		return cli.SelectVHost(ctx, hid)
	}
}
