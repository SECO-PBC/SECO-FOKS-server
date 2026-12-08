// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/foks-proj/go-foks/lib/merkle"
	proto "github.com/foks-proj/go-foks/proto/lib"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Fork-only. A lookup walks the merkle tree from the root, one SELECT per
// level per key: about 11 per key on staging's tree, ~20 per lookup, so a
// cold User.sync of 11 teams ran some 900 queries, and concurrent lookups
// slowed each one 3-4x (trace of 2026-12-08). merkle_nodes and
// merkle_leaves are content-addressed: a row's primary key is the hash of
// its contents, rows are only ever inserted, never updated or deleted. A
// row read by hash is therefore the same forever, and caching it can't
// serve stale data; the upper levels of the tree are shared by every key.
//
// Only reads outside a transaction use the cache (Reader, the lookup path).
// The builder's write transactions (Tx) read the database directly.
//
// Roots are not cached: the current root changes every epoch.

const (
	// Staging's whole tree, every version of it, was 14k nodes and 1.5k
	// leaves (2026-12-08). An entry costs a few hundred bytes.
	merkleNodeCacheSize = 1 << 16
	merkleLeafCacheSize = 1 << 16
)

// Values of the merkle.cache.kind metric label.
const (
	merkleCacheKindNode = "node"
	merkleCacheKindLeaf = "leaf"
)

// merkleCacheResult is how one read by hash was answered. Its values are
// the closed set of the metric's result label.
type merkleCacheResult int

const (
	// merkleCacheMiss: not cached; this read ran the SELECT.
	merkleCacheMiss merkleCacheResult = iota
	// merkleCacheHit: answered from memory.
	merkleCacheHit
	// merkleCacheCoalesced: not cached, but another read of the same hash
	// was already running its SELECT, and this one waited for that.
	merkleCacheCoalesced
	numMerkleCacheResults
)

func (r merkleCacheResult) tag() string {
	switch r {
	case merkleCacheHit:
		return "hit"
	case merkleCacheCoalesced:
		return "coalesced"
	default:
		return "miss"
	}
}

// merkleCacheReadOpts are the label sets of foks.merkle.node_cache.requests
// for one kind, built once: the counter is bumped on every tree read.
type merkleCacheReadOpts [numMerkleCacheResults]metric.AddOption

func newMerkleCacheReadOpts(kind string) merkleCacheReadOpts {
	var ret merkleCacheReadOpts
	for r := range numMerkleCacheResults {
		ret[r] = metric.WithAttributeSet(attribute.NewSet(
			attribute.String("merkle.cache.kind", kind),
			attribute.String("result", r.tag()),
		))
	}
	return ret
}

var (
	merkleNodeReadOpts = newMerkleCacheReadOpts(merkleCacheKindNode)
	merkleLeafReadOpts = newMerkleCacheReadOpts(merkleCacheKindLeaf)
)

func (t *Telemetry) merkleCacheRead(ctx context.Context, opts *merkleCacheReadOpts, r merkleCacheResult) {
	t.inst.merkleCacheRequests.Add(ctx, 1, opts[r])
}

// merkleCacheTable is one table's cache: entries by hash, plus the SELECTs
// in flight, so that reads of a hash nobody has cached yet run one SELECT
// between them. That matters after each epoch, when every lookup misses on
// the same new root and upper nodes at once.
type merkleCacheTable[V any] struct {
	entries *lru.Cache[proto.MerkleNodeHash, V]
	opts    *merkleCacheReadOpts
	// clone copies a value so that no two callers, or a caller and the
	// cache, share memory.
	clone func(V) V

	// mu guards inflight, and orders it against entries: a load adds its
	// value to entries before leaving inflight, so a reader holding mu sees
	// the hash in one or the other.
	mu       sync.Mutex
	inflight map[proto.MerkleNodeHash]*merkleLoad[V]

	// evictions counts entries the LRU dropped to make room. Nothing else
	// removes entries, so a nonzero rate means the table is full and
	// lookups are re-reading nodes they once had.
	evictions atomic.Int64
}

// errMerkleLoadAborted is a load's answer if it never finished (load
// panicked); its waiters then run their own.
var errMerkleLoadAborted = errors.New("merkle cache: load did not finish")

// merkleLoad is one SELECT that other readers of the same hash wait for.
// The reader that started it runs it on its own connection and context,
// and waits for it: it can't hand the query to another goroutine, since
// RunRead releases that connection when the reader returns.
type merkleLoad[V any] struct {
	done    chan struct{} // closed when v and err are set
	v       V
	err     error
	waiting atomic.Int32 // readers waiting on done, for tests
}

func newMerkleCacheTable[V any](size int, opts *merkleCacheReadOpts, clone func(V) V) *merkleCacheTable[V] {
	c := &merkleCacheTable[V]{
		opts:     opts,
		clone:    clone,
		inflight: map[proto.MerkleNodeHash]*merkleLoad[V]{},
	}
	e, err := lru.NewWithEvict(size, func(proto.MerkleNodeHash, V) { c.evictions.Add(1) })
	if err != nil {
		panic(err) // only for a size <= 0, a programming error
	}
	c.entries = e
	return c
}

// get returns the value with hash h, from the cache or from load, which
// reads it from the database. Errors are not cached: a leaf that isn't
// there yet may be inserted later.
func (c *merkleCacheTable[V]) get(
	ctx context.Context,
	tel *Telemetry,
	h *proto.MerkleNodeHash,
	load func() (*V, error),
) (*V, error) {
	hit := func(v V) *V {
		tel.merkleCacheRead(ctx, c.opts, merkleCacheHit)
		ret := c.clone(v)
		return &ret
	}
	if v, ok := c.entries.Get(*h); ok {
		return hit(v), nil
	}

	c.mu.Lock()
	if v, ok := c.entries.Get(*h); ok { // a load finished since we looked
		c.mu.Unlock()
		return hit(v), nil
	}
	if l, ok := c.inflight[*h]; ok {
		c.mu.Unlock()
		tel.merkleCacheRead(ctx, c.opts, merkleCacheCoalesced)
		return c.wait(ctx, h, l, load)
	}
	l := &merkleLoad[V]{done: make(chan struct{}), err: errMerkleLoadAborted}
	c.inflight[*h] = l
	c.mu.Unlock()

	tel.merkleCacheRead(ctx, c.opts, merkleCacheMiss)
	defer func() {
		// Even if load panics, so that no waiter is stuck.
		c.mu.Lock()
		delete(c.inflight, *h)
		c.mu.Unlock()
		close(l.done)
	}()
	v, err := load()
	if err != nil {
		l.err = err
		return nil, err
	}
	l.v, l.err = c.clone(*v), nil
	c.entries.Add(*h, c.clone(*v)) // before the deferred delete from inflight
	return v, nil
}

// wait takes the answer of another reader's SELECT. If this reader's
// context ends first, it stops waiting. If that SELECT failed, maybe only
// because its reader went away (its context, its connection), this reader
// runs its own.
func (c *merkleCacheTable[V]) wait(
	ctx context.Context,
	h *proto.MerkleNodeHash,
	l *merkleLoad[V],
	load func() (*V, error),
) (*V, error) {
	l.waiting.Add(1)
	select {
	case <-l.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if l.err != nil {
		v, err := load()
		if err != nil {
			return nil, err
		}
		c.entries.Add(*h, c.clone(*v))
		return v, nil
	}
	ret := c.clone(l.v)
	return &ret, nil
}

// MerkleReadCache holds tree nodes and leaves read by hash. It hands out
// and keeps copies, so no caller can change what another reads.
type MerkleReadCache struct {
	nodes  *merkleCacheTable[merkle.Node]
	leaves *merkleCacheTable[proto.MerkleLeaf]
}

func newMerkleReadCache(nodes, leaves int) *MerkleReadCache {
	return &MerkleReadCache{
		nodes: newMerkleCacheTable(nodes, &merkleNodeReadOpts, cloneNode),
		// MerkleLeaf is fixed-size arrays: a value copy is a deep copy.
		leaves: newMerkleCacheTable(leaves, &merkleLeafReadOpts, func(l proto.MerkleLeaf) proto.MerkleLeaf { return l }),
	}
}

// Len is how many nodes and leaves are cached.
func (c *MerkleReadCache) Len() (nodes, leaves int) {
	return c.nodes.entries.Len(), c.leaves.entries.Len()
}

// Evictions is how many nodes and leaves the cache has dropped to make
// room, since it was made.
func (c *MerkleReadCache) Evictions() (nodes, leaves int64) {
	return c.nodes.evictions.Load(), c.leaves.evictions.Load()
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}

func clonePrefixedHash(h *merkle.PrefixedHash) *merkle.PrefixedHash {
	if h == nil {
		return nil
	}
	ret := merkle.PrefixedHash{Typ: h.Typ}
	if h.Hash != nil {
		hash := *h.Hash
		ret.Hash = &hash
	}
	return &ret
}

// cloneNode deep-copies a node. It names every field of merkle.Node,
// merkle.Segment and merkle.PrefixedHash; TestCloneNodeCoversEveryField
// fails if lib/merkle adds one, so a hit can't silently drop it.
func cloneNode(n merkle.Node) merkle.Node {
	return merkle.Node{
		Prefix: merkle.Segment{
			Bytes:    cloneBytes(n.Prefix.Bytes),
			BitStart: n.Prefix.BitStart,
			BitCount: n.Prefix.BitCount,
		},
		Left:  clonePrefixedHash(n.Left),
		Right: clonePrefixedHash(n.Right),
	}
}

// MerkleReadCache is this GlobalContext's cache, made on the first tree
// read by hash. Every merkle storage on the context shares it; that is safe
// because what it holds is keyed by content hash. A server process has one
// GlobalContext; the integration tests make one per forked environment.
func (g *GlobalContext) MerkleReadCache() *MerkleReadCache {
	if c := g.merkleReadCache.Load(); c != nil {
		return c
	}
	g.merkleReadCache.CompareAndSwap(nil, newMerkleReadCache(merkleNodeCacheSize, merkleLeafCacheSize))
	return g.merkleReadCache.Load()
}
