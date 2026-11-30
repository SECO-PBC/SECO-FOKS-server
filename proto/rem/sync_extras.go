// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package rem

// MaxSyncCalls is the most calls one User.sync batch may carry. The server
// refuses a longer batch; a client with more to ask splits it into batches of
// at most this many, sent at once (docs/rtt-budget.md). The planner's
// largest batch is an exploration's: 3 calls plus 2 per team I'm directly
// in, so 128 covers 62 teams in one batch, and the server holds no more
// than 128 calls' state for one answer.
const MaxSyncCalls = 128

// MaxSyncReplyBytes bounds the encoded replies in one User.sync answer. The
// server keeps replies as they complete while they fit, stops starting calls
// once the budget is spent, and refuses the rest as too big; the client then
// makes those on its own. Well under the transport's
// frame limit (core.RpcMaxSz; TestSyncReplyBudgetFitsFrame), so a batch's
// answer always fits in one frame.
const MaxSyncReplyBytes = 4 << 20

// SyncLoadGenericChainArgFrom is the batched form of a loadGenericChain
// call. The two structs carry the same fields, so these are plain type
// conversions: a field added to one and not the other stops them compiling.
func SyncLoadGenericChainArgFrom(a LoadGenericChainArg) SyncLoadGenericChainArg {
	return SyncLoadGenericChainArg(a)
}

// Import is the loadGenericChain call a batched one stands in for.
func (a SyncLoadGenericChainArg) Import() LoadGenericChainArg {
	return LoadGenericChainArg(a)
}
