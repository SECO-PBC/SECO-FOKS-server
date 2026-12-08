// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package shared

import (
	"context"

	"github.com/foks-proj/go-foks/lib/merkle"
	proto "github.com/foks-proj/go-foks/proto/lib"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/singleflight"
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
	flight  singleflight.Group
	opts    *merkleCacheReadOpts
	// clone copies a value so that no two callers, or a caller and the
	// cache, share memory.
	clone func(V) V
}

func newMerkleCacheTable[V any](size int, opts *merkleCacheReadOpts, clone func(V) V) *merkleCacheTable[V] {
	e, err := lru.New[proto.MerkleNodeHash, V](size)
	if err != nil {
		panic(err) // only for a size <= 0, a programming error
	}
	return &merkleCacheTable[V]{entries: e, opts: opts, clone: clone}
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
	if v, ok := c.entries.Get(*h); ok {
		tel.merkleCacheRead(ctx, c.opts, merkleCacheHit)
		ret := c.clone(v)
		return &ret, nil
	}
	loadAndKeep := func() (*V, error) {
		v, err := load()
		if err != nil {
			return nil, err
		}
		c.entries.Add(*h, c.clone(*v))
		return v, nil
	}
	ran := false
	res, err, _ := c.flight.Do(string(h[:]), func() (any, error) {
		ran = true
		v, err := loadAndKeep()
		if err != nil {
			return nil, err
		}
		return *v, nil
	})
	switch {
	case ran:
		tel.merkleCacheRead(ctx, c.opts, merkleCacheMiss)
	case err != nil:
		// The SELECT we waited for failed, maybe only because its caller
		// went away (its context, its connection). Ours may be fine.
		tel.merkleCacheRead(ctx, c.opts, merkleCacheMiss)
		return loadAndKeep()
	default:
		tel.merkleCacheRead(ctx, c.opts, merkleCacheCoalesced)
	}
	if err != nil {
		return nil, err
	}
	ret := c.clone(res.(V))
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
