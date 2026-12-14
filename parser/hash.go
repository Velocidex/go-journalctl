package parser

import (
	"encoding/binary"
	"math/bits"
)

// The hash functions systemd uses for the journal hash tables. A file
// with the KEYED_HASH incompatible flag uses SipHash-2-4 keyed with its
// file ID; older files use Jenkins' lookup3 hashlittle2.
//
// Both are single-call ports, which is why they look different from
// the C source. siphash24.c is a streaming API: with the one
// compress() call that siphash24() makes, the padding carry-over
// never runs, and rounding end down to a block boundary plus the tail
// switch reduce to whole 8-byte blocks, then the rest zero padded.
// round() is sipround(). hashlittle2() has aligned and unaligned read
// paths with masked tails. This keeps only the byte-wise logic and
// zero-pads the tail, which gives the same values.

// systemd's jenkins_hash64(): hashlittle2() with both seeds zero,
// returning (c << 32) | b.
//
// Ported from lookup3.c, by Bob Jenkins, May 2006, Public Domain
// (SPDX: LicenseRef-lookup3-public-domain in systemd).
// https://github.com/systemd/systemd/blob/v259-stable/src/libsystemd/sd-journal/lookup3.h#L14
// https://github.com/systemd/systemd/blob/v259-stable/src/libsystemd/sd-journal/lookup3.c#L470
func jenkins_hash64(data []byte) uint64 {
	a := 0xdeadbeef + uint32(len(data))
	b, c := a, a

	k := data
	for len(k) > 12 {
		a += binary.LittleEndian.Uint32(k[0:])
		b += binary.LittleEndian.Uint32(k[4:])
		c += binary.LittleEndian.Uint32(k[8:])

		a -= c
		a ^= bits.RotateLeft32(c, 4)
		c += b
		b -= a
		b ^= bits.RotateLeft32(a, 6)
		a += c
		c -= b
		c ^= bits.RotateLeft32(b, 8)
		b += a
		a -= c
		a ^= bits.RotateLeft32(c, 16)
		c += b
		b -= a
		b ^= bits.RotateLeft32(a, 19)
		a += c
		c -= b
		c ^= bits.RotateLeft32(b, 4)
		b += a

		k = k[12:]
	}

	if len(k) == 0 {
		return uint64(c)<<32 | uint64(b)
	}

	// The last 1-12 bytes, zero padded.
	var tail [12]byte
	copy(tail[:], k)
	a += binary.LittleEndian.Uint32(tail[0:])
	b += binary.LittleEndian.Uint32(tail[4:])
	c += binary.LittleEndian.Uint32(tail[8:])

	c ^= b
	c -= bits.RotateLeft32(b, 14)
	a ^= c
	a -= bits.RotateLeft32(c, 11)
	b ^= a
	b -= bits.RotateLeft32(a, 25)
	c ^= b
	c -= bits.RotateLeft32(b, 16)
	a ^= c
	a -= bits.RotateLeft32(c, 4)
	b ^= a
	b -= bits.RotateLeft32(a, 14)
	c ^= b
	c -= bits.RotateLeft32(b, 24)

	return uint64(c)<<32 | uint64(b)
}

// SipHash-2-4 with a 16-byte key.
//
// Ported from the SipHash reference C implementation, written in 2012
// by Jean-Philippe Aumasson and Daniel J. Bernstein, as included in
// systemd. Dedicated to the public domain under CC0-1.0
// (https://creativecommons.org/publicdomain/zero/1.0/).
// https://github.com/systemd/systemd/blob/v259-stable/src/basic/siphash24.c#L195
func siphash24(data []byte, key []byte) uint64 {
	k0 := binary.LittleEndian.Uint64(key[0:])
	k1 := binary.LittleEndian.Uint64(key[8:])

	v0 := k0 ^ 0x736f6d6570736575
	v1 := k1 ^ 0x646f72616e646f6d
	v2 := k0 ^ 0x6c7967656e657261
	v3 := k1 ^ 0x7465646279746573

	round := func() {
		v0 += v1
		v1 = bits.RotateLeft64(v1, 13)
		v1 ^= v0
		v0 = bits.RotateLeft64(v0, 32)
		v2 += v3
		v3 = bits.RotateLeft64(v3, 16)
		v3 ^= v2
		v0 += v3
		v3 = bits.RotateLeft64(v3, 21)
		v3 ^= v0
		v2 += v1
		v1 = bits.RotateLeft64(v1, 17)
		v1 ^= v2
		v2 = bits.RotateLeft64(v2, 32)
	}

	length := len(data)
	for len(data) >= 8 {
		m := binary.LittleEndian.Uint64(data)
		v3 ^= m
		round()
		round()
		v0 ^= m
		data = data[8:]
	}

	var tail [8]byte
	copy(tail[:], data)
	m := binary.LittleEndian.Uint64(tail[:]) | uint64(length)<<56
	v3 ^= m
	round()
	round()
	v0 ^= m

	v2 ^= 0xff
	round()
	round()
	round()
	round()

	return v0 ^ v1 ^ v2 ^ v3
}
