// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package kv

import "golang.org/x/crypto/nacl/secretbox"

const SmallFileSize = 2048
const SmallFileOverhead = 8
const BigFileMaxSize = 1024 * 1024 * 1024 // 1GB
const MaxInputFileChunkSize = 4 * 1024 * 1024
const MaxEncryptedChunkSize = MaxInputFileChunkSize + 5 + secretbox.Overhead // 5 = msgpack overhead
const FilePadding = 512
const MinPaddedChunkSize = 0x20 + 2
const MinPaddedInputSize = 0x20
const MinEncryptedChunkSize = MinPaddedChunkSize + secretbox.Overhead
const MaxPathLength = 256

// MaxVersionVectorDirs and MaxVersionVectorDirents bound a
// proto.PathVersionVector, which the server checks with one query per entry
// (server/kv-store/vv.go). The client (libkv makeVersionVector) sends the
// dirs and dirents it read from cache since its last server round trip; one
// walk takes at most MaxPathLength steps, symlink hops included, and each
// step touches one dir and at most two dirents (the active and, mid key
// rotation, the encrypting dir version). No libkv operation walks more than
// twice per cache-check (mv: source and destination), so a real client
// stays under 2*MaxPathLength dirs and 4*MaxPathLength dirents; the limits
// leave 2x headroom on top. The server rejects anything larger.
const MaxVersionVectorDirs = 4 * MaxPathLength    // 1024
const MaxVersionVectorDirents = 8 * MaxPathLength // 2048, summed over all dirs

type PadSpec struct {
	AtOrAbove int
	Overhead  int
}

var PadSpecs = []PadSpec{
	{0x0, 2},
	{0x100, 3},
	{0x10000, 5},
}
