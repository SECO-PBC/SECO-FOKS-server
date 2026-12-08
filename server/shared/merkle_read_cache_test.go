// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	"github.com/foks-proj/go-foks/lib/merkle"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func testPrefixedHash(b byte) *merkle.PrefixedHash {
	var h proto.MerkleNodeHash
	h[0] = b
	return &merkle.PrefixedHash{Typ: proto.MerkleNodeType_Node, Hash: &h}
}

func testNode() *merkle.Node {
	return &merkle.Node{
		Prefix: merkle.Segment{Bytes: []byte{0xa5}, BitStart: 3, BitCount: 2},
		Left:   testPrefixedHash(1),
		Right:  testPrefixedHash(2),
	}
}

func testLeaf() proto.MerkleLeaf {
	return proto.MerkleLeaf{Key: proto.MerkleTreeRFOutput{7}, Value: proto.StdHash{8}}
}

// fakeMerkleDB answers the node and leaf SELECTs from memory and counts
// them. A leaf it doesn't hold is pgx.ErrNoRows, as in Postgres.
type fakeMerkleDB struct {
	mu      sync.Mutex
	selects int
	leaf    *proto.MerkleLeaf
}

type fakeRow struct{ scan func(dest ...any) error }

func (r fakeRow) Scan(dest ...any) error { return r.scan(dest...) }

func (f *fakeMerkleDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selects++
	switch {
	case strings.Contains(sql, "FROM merkle_nodes"):
		n := testNode()
		return fakeRow{func(d ...any) error {
			*d[0].(*int) = n.Prefix.BitStart
			*d[1].(*int) = n.Prefix.BitCount
			*d[2].(*[]byte) = n.Prefix.Bytes
			*d[3].(*[]byte) = n.Left.Bytes()
			*d[4].(*[]byte) = n.Right.Bytes()
			return nil
		}}
	case strings.Contains(sql, "FROM merkle_leaves"):
		l := f.leaf
		return fakeRow{func(d ...any) error {
			if l == nil {
				return pgx.ErrNoRows
			}
			*d[0].(*[]byte) = append([]byte(nil), l.Key[:]...)
			*d[1].(*[]byte) = append([]byte(nil), l.Value[:]...)
			return nil
		}}
	}
	return fakeRow{func(...any) error { return errors.New("unexpected query: " + sql) }}
}

func (f *fakeMerkleDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (f *fakeMerkleDB) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.selects
}

// cacheReads returns foks.merkle.node_cache.requests by kind and result.
func cacheReads(t *testing.T, h *telemetryHarness) map[[2]string]int64 {
	ret := map[[2]string]int64{}
	m := findMetric(h.collect(t), "foks.merkle.node_cache.requests")
	if m == nil {
		return ret
	}
	for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
		kind, _ := p.Attributes.Value("merkle.cache.kind")
		res, _ := p.Attributes.Value("result")
		ret[[2]string{kind.AsString(), res.AsString()}] = p.Value
	}
	return ret
}

// The Reader that RunRead and NewReader build is the one these tests use,
// so a Reader made without the cache would fail them.
func TestMerkleReaderCachesNodes(t *testing.T) {
	h := newTelemetryHarness(t, false)
	m := NewMetaContext(context.Background(), h.g)
	db := &fakeMerkleDB{}
	r := &Reader{db: db, g: h.g}
	key := testPrefixedHash(9)

	n1, err := r.SelectNode(m, key)
	require.NoError(t, err)
	require.Equal(t, testNode(), n1)
	n1.Prefix.Bytes[0] = 0 // a caller scribbling on its copy...
	n1.Left.Hash[0] = 0
	n2, err := r.SelectNode(m, key)
	require.NoError(t, err)
	require.Equal(t, 1, db.count(), "second read is a hit")
	require.Equal(t, testNode(), n2, "...doesn't reach the cache")
	n2.Right.Hash[0] = 0
	n3, err := r.SelectNode(m, key)
	require.NoError(t, err)
	require.Equal(t, testNode(), n3, "nor does scribbling on a hit")
	require.Equal(t, 1, db.count())

	require.Equal(t, map[[2]string]int64{{"node", "miss"}: 1, {"node", "hit"}: 2}, cacheReads(t, h))
	nodes, leaves := h.g.MerkleReadCache().Len()
	require.Equal(t, 1, nodes)
	require.Equal(t, 0, leaves)
	h.assertPrivate(t)
}

func TestMerkleReaderWithoutCacheReadsDB(t *testing.T) {
	h := newTelemetryHarness(t, false)
	m := NewMetaContext(context.Background(), h.g)
	db := &fakeMerkleDB{}
	r := &Reader{db: db} // no GlobalContext: no cache
	for range 2 {
		_, err := r.SelectNode(m, testPrefixedHash(9))
		require.NoError(t, err)
	}
	require.Equal(t, 2, db.count())
	require.Nil(t, h.g.merkleReadCache.Load())
}

func TestMerkleReaderLeafNotFoundNotCached(t *testing.T) {
	h := newTelemetryHarness(t, false)
	m := NewMetaContext(context.Background(), h.g)
	db := &fakeMerkleDB{}
	r := &Reader{db: db, g: h.g}
	key := testPrefixedHash(9)

	_, err := r.SelectLeaf(m, key)
	require.ErrorIs(t, err, core.MerkleLeafNotFoundError{})

	// A leaf missing a moment ago may have been inserted since.
	want := testLeaf()
	db.mu.Lock()
	db.leaf = &want
	db.mu.Unlock()
	got, err := r.SelectLeaf(m, key)
	require.NoError(t, err)
	require.Equal(t, want, *got)
	got.Value[0] = 0
	got, err = r.SelectLeaf(m, key)
	require.NoError(t, err)
	require.Equal(t, want, *got)
	require.Equal(t, 2, db.count())

	require.Equal(t, map[[2]string]int64{{"leaf", "miss"}: 2, {"leaf", "hit"}: 1}, cacheReads(t, h))
}

// waitForWaiters blocks until n readers wait on the in-flight load of key.
func waitForWaiters[V any](t *testing.T, c *merkleCacheTable[V], key *proto.MerkleNodeHash, n int32) {
	require.Eventually(t, func() bool {
		c.mu.Lock()
		l := c.inflight[*key]
		c.mu.Unlock()
		return l != nil && l.waiting.Load() == n
	}, 5*time.Second, time.Millisecond)
}

// startBlockedLoad starts a read whose SELECT blocks until release is
// closed, then answers with node (or fails with err).
func startBlockedLoad(
	t *testing.T, h *telemetryHarness, c *MerkleReadCache, key *proto.MerkleNodeHash, err error,
) (release chan struct{}, result chan error) {
	entered := make(chan struct{})
	release, result = make(chan struct{}), make(chan error, 1)
	go func() {
		_, e := c.nodes.get(context.Background(), h.t, key, func() (*merkle.Node, error) {
			close(entered)
			<-release
			if err != nil {
				return nil, err
			}
			return testNode(), nil
		})
		result <- e
	}()
	<-entered
	return release, result
}

// Reads of a hash nobody has cached, arriving while its SELECT runs, wait
// for that SELECT rather than running their own.
func TestMerkleCacheCoalescesMisses(t *testing.T) {
	h := newTelemetryHarness(t, false)
	c := newMerkleReadCache(8, 8)
	key := testPrefixedHash(9).Hash
	release, leader := startBlockedLoad(t, h, c, key, nil)

	const followers = 8
	results := make(chan *merkle.Node, followers)
	for range followers {
		go func() {
			n, err := c.nodes.get(context.Background(), h.t, key, func() (*merkle.Node, error) {
				t.Error("a follower ran its own SELECT")
				return nil, errors.New("unexpected")
			})
			assert.NoError(t, err)
			results <- n
		}()
	}
	waitForWaiters(t, c.nodes, key, followers)
	close(release)
	require.NoError(t, <-leader)

	var got []*merkle.Node
	for range followers {
		n := <-results
		require.Equal(t, testNode(), n)
		for _, o := range got {
			require.NotSame(t, &o.Prefix.Bytes[0], &n.Prefix.Bytes[0], "callers share no memory")
		}
		got = append(got, n)
	}
	require.Equal(t, map[[2]string]int64{{"node", "miss"}: 1, {"node", "coalesced"}: followers}, cacheReads(t, h))
	h.assertPrivate(t)
}

// A failed SELECT that others waited on is not their answer: each runs its
// own, since the failure may have been the first reader's (its context or
// connection).
func TestMerkleCacheWaiterRetriesFailedLoad(t *testing.T) {
	h := newTelemetryHarness(t, false)
	c := newMerkleReadCache(8, 8)
	key := testPrefixedHash(9).Hash
	boom := errors.New("first reader's connection died")
	release, leader := startBlockedLoad(t, h, c, key, boom)

	var ownLoads atomic.Int32
	done := make(chan error, 1)
	go func() {
		n, err := c.nodes.get(context.Background(), h.t, key, func() (*merkle.Node, error) {
			ownLoads.Add(1)
			return testNode(), nil
		})
		if err == nil && !reflect.DeepEqual(n, testNode()) {
			err = errors.New("wrong node")
		}
		done <- err
	}()
	waitForWaiters(t, c.nodes, key, 1)
	close(release)
	require.ErrorIs(t, <-leader, boom)
	require.NoError(t, <-done)
	require.EqualValues(t, 1, ownLoads.Load())
	nodes, _ := c.Len()
	require.Equal(t, 1, nodes, "the waiter's own read is cached")
}

// A waiter whose context ends stops waiting, without running a SELECT.
func TestMerkleCacheWaiterHonorsContext(t *testing.T) {
	h := newTelemetryHarness(t, false)
	c := newMerkleReadCache(8, 8)
	key := testPrefixedHash(9).Hash
	release, leader := startBlockedLoad(t, h, c, key, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.nodes.get(ctx, h.t, key, func() (*merkle.Node, error) {
			t.Error("a cancelled waiter ran a SELECT")
			return nil, errors.New("unexpected")
		})
		done <- err
	}()
	waitForWaiters(t, c.nodes, key, 1)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled) // while the SELECT still runs
	close(release)
	require.NoError(t, <-leader)
}

// A load that panics still lets its waiters go, and they run their own.
func TestMerkleCacheLoadPanicFreesWaiters(t *testing.T) {
	h := newTelemetryHarness(t, false)
	c := newMerkleReadCache(8, 8)
	key := testPrefixedHash(9).Hash

	entered, release := make(chan struct{}), make(chan struct{})
	go func() {
		defer func() { _ = recover() }()
		_, _ = c.nodes.get(context.Background(), h.t, key, func() (*merkle.Node, error) {
			close(entered)
			<-release
			panic("load blew up")
		})
	}()
	<-entered
	done := make(chan error, 1)
	go func() {
		_, err := c.nodes.get(context.Background(), h.t, key, func() (*merkle.Node, error) { return testNode(), nil })
		done <- err
	}()
	waitForWaiters(t, c.nodes, key, 1)
	close(release)
	require.NoError(t, <-done)
}

// A full table drops its least recently used entry for a new one, and
// counts it; re-adding a cached hash drops nothing.
func TestMerkleCacheCountsEvictions(t *testing.T) {
	h := newTelemetryHarness(t, false)
	c := newMerkleReadCache(2, 2)
	load := func() (*merkle.Node, error) { return testNode(), nil }
	for _, i := range []byte{1, 2, 1, 3} {
		_, err := c.nodes.get(context.Background(), h.t, testPrefixedHash(i).Hash, load)
		require.NoError(t, err)
	}
	c.nodes.entries.Add(*testPrefixedHash(3).Hash, *testNode())
	nodes, leaves := c.Evictions()
	require.EqualValues(t, 1, nodes)
	require.EqualValues(t, 0, leaves)
	n, _ := c.Len()
	require.Equal(t, 2, n)
}

// cloneNode names each field by hand. If lib/merkle adds one, this fails,
// rather than cache hits silently returning nodes without it.
func TestCloneNodeCoversEveryField(t *testing.T) {
	fields := func(v any) []string {
		var ret []string
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			ret = append(ret, typ.Field(i).Name)
		}
		return ret
	}
	require.Equal(t, []string{"Prefix", "Left", "Right"}, fields(merkle.Node{}))
	require.Equal(t, []string{"Bytes", "BitStart", "BitCount"}, fields(merkle.Segment{}))
	require.Equal(t, []string{"Typ", "Hash"}, fields(merkle.PrefixedHash{}))

	n := *testNode()
	c := cloneNode(n)
	require.Equal(t, n, c)
	require.NotSame(t, &n.Prefix.Bytes[0], &c.Prefix.Bytes[0])
	require.NotSame(t, n.Left, c.Left)
	require.NotSame(t, n.Left.Hash, c.Left.Hash)
	require.NotSame(t, n.Right.Hash, c.Right.Hash)
	require.Equal(t, merkle.Node{}, cloneNode(merkle.Node{}))
}

func TestMerkleReadCacheObservables(t *testing.T) {
	h := newTelemetryHarness(t, false)
	require.NoError(t, registerMerkleCacheObservables(h.g, h.t))
	require.Nil(t, findMetric(h.collect(t), "foks.merkle.node_cache.entries"),
		"no cache made, nothing reported")

	// RunRead's other reads (roots, bookkeeping) don't make the cache.
	r := &Reader{db: &fakeMerkleDB{}, g: h.g}
	require.Nil(t, h.g.merkleReadCache.Load())

	m := NewMetaContext(context.Background(), h.g)
	_, err := r.SelectNode(m, testPrefixedHash(1))
	require.NoError(t, err)

	g := findMetric(h.collect(t), "foks.merkle.node_cache.entries")
	require.NotNil(t, g)
	got := map[string]int64{}
	for _, p := range g.Data.(metricdata.Gauge[int64]).DataPoints {
		v, _ := p.Attributes.Value("merkle.cache.kind")
		got[v.AsString()] = p.Value
	}
	require.Equal(t, map[string]int64{"node": 1, "leaf": 0}, got)

	ev := findMetric(h.collect(t), "foks.merkle.node_cache.evictions")
	require.NotNil(t, ev)
	sum := ev.Data.(metricdata.Sum[int64])
	require.True(t, sum.IsMonotonic)
	require.Equal(t, metricdata.CumulativeTemporality, sum.Temporality)
	evs := map[string]int64{}
	for _, p := range sum.DataPoints {
		v, _ := p.Attributes.Value("merkle.cache.kind")
		evs[v.AsString()] = p.Value
	}
	require.Equal(t, map[string]int64{"node": 0, "leaf": 0}, evs)
	require.Same(t, h.g.MerkleReadCache(), h.g.MerkleReadCache())
	h.assertPrivate(t)
}
