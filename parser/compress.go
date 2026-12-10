package parser

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/ulikunitz/xz"
)

// Compression flag bits in ObjectHeader.flags(); see OBJECT_COMPRESSED_* in
// https://github.com/systemd/systemd/blob/main/src/libsystemd/sd-journal/journal-def.h
const (
	objectCompressedXZ   = 0x01
	objectCompressedLZ4  = 0x02
	objectCompressedZSTD = 0x04
)

func (self *JournalFile) getZSTDDecoder() (res *zstd.Decoder, err error) {
	self.mu.Lock()
	defer self.mu.Unlock()

	if self.zstd_decoder != nil {
		return self.zstd_decoder, nil
	}

	self.zstd_decoder, err = zstd.NewReader(
		nil, zstd.WithDecoderConcurrency(0))
	return self.zstd_decoder, err
}

// ZSTD: payload is a raw ZSTD frame (starts with magic 0xFD2FB528)
func decompressZSTD(ctx *JournalFile, compressed []byte) ([]byte, error) {
	if len(compressed) < 4 {
		return nil, fmt.Errorf("zstd: payload too short (%d bytes)", len(compressed))
	}
	dec, err := ctx.getZSTDDecoder()
	if err != nil {
		return nil, fmt.Errorf("zstd: failed to init decoder: %w", err)
	}
	out, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("zstd: failed to decompress: %w", err)
	}
	return out, nil
}

// LZ4 (older journals): payload is a raw LZ4 block prefixed by a
// little-endian uint64 giving the original (decompressed) size.
func decompressLZ4(compressed []byte) ([]byte, error) {
	if len(compressed) < 8 {
		return nil, fmt.Errorf("lz4: payload too short (%d bytes)", len(compressed))
	}
	orig_size := binary.LittleEndian.Uint64(compressed[:8])

	// An LZ4 block decompresses to at most 255 times its size.
	if orig_size > 255*uint64(len(compressed)-8) {
		return nil, fmt.Errorf("lz4: original size %d is too large", orig_size)
	}
	dst := make([]byte, orig_size)
	n, err := lz4.UncompressBlock(compressed[8:], dst)
	if err != nil {
		return nil, fmt.Errorf("lz4: failed to decompress: %w", err)
	}
	return dst[:n], nil
}

// XZ (oldest journals, systemd < 216): payload is a raw XZ stream.
func decompressXZ(compressed []byte) ([]byte, error) {
	r, err := xz.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("xz: failed to init reader: %w", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("xz: failed to decompress: %w", err)
	}
	return out, nil
}

// decompressPayload decompresses a DATA object payload if the object flags
// indicate compression, then returns the raw bytes.
func decompressPayload(
	ctx *JournalFile, flags byte, compressed []byte) ([]byte, error) {
	switch {
	case flags&objectCompressedXZ != 0:
		return decompressXZ(compressed)
	case flags&objectCompressedZSTD != 0:
		return decompressZSTD(ctx, compressed)
	case flags&objectCompressedLZ4 != 0:
		return decompressLZ4(compressed)
	default:
		return nil, fmt.Errorf("unknown compression flags: 0x%02x", flags)
	}
}
