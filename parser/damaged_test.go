package parser

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"testing"

	"github.com/pierrec/lz4/v4"
	ntfs_parser "www.velocidex.com/golang/go-ntfs/parser"
)

// GetLogs reads the file in a goroutine of its own, so the caller cannot catch a panic there: a
// damaged file would end the whole program. The tests read through a paged reader, as the command
// line tool does: it panics on a negative offset, where a bytes.Reader returns an error.
func TestGetLogsSurvivesADamagedFile(t *testing.T) {
	le := binary.LittleEndian

	tests := map[string]func(journal []byte){
		"a DATA object of an entry that claims to be larger than the file": func(journal []byte) {
			le.PutUint64(journal[xzData+8:], math.MaxInt64-7)
			le.PutUint32(journal[entry+16+48+4:], xzData)
		},
		"an LZ4 DATA object that claims a size of -1": func(journal []byte) {
			journal[xzData+1] = objectCompressedLZ4
			le.PutUint64(journal[xzData+16+56:], math.MaxUint64)
			le.PutUint32(journal[entry+16+48+4:], xzData)
		},
	}

	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			journal := compactJournalWithXZDataAfterEntry()
			damage(journal)

			rows := readLogs(t, pagedReader(t, journal))

			if len(rows) != 1 {
				t.Fatalf("got %d entries, want 1", len(rows))
			}
			if got, _ := eventData(rows[0]).GetString("MESSAGE"); got != "hello" {
				t.Errorf("got MESSAGE %q, want hello", got)
			}
		})
	}
}

func TestOpenFileRefusesAHeaderSizeThatCannotBe(t *testing.T) {
	journal := compactJournalWithXZDataAfterEntry()
	binary.LittleEndian.PutUint64(journal[88:], math.MaxUint64-7) // -8

	_, err := OpenFile(pagedReader(t, journal))

	if err == nil {
		t.Error("got no error for a header_size of -8")
	}
}

// The size that an LZ4 payload may claim is bound by what a block can decompress to. Nothing
// compresses better than a run of one byte, and that still has to pass.
func TestDecompressLZ4TakesTheMostRepetitivePayload(t *testing.T) {
	payload := make([]byte, 1<<20)

	block := make([]byte, lz4.CompressBlockBound(len(payload)))
	n, err := lz4.CompressBlock(payload, block, nil)
	if err != nil {
		t.Fatal(err)
	}
	compressed := binary.LittleEndian.AppendUint64(nil, uint64(len(payload)))
	compressed = append(compressed, block[:n]...)

	got, err := decompressLZ4(compressed)

	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("got %d bytes back from a block of %d, want the payload of %d", len(got), n, len(payload))
	}
}

func pagedReader(t *testing.T, journal []byte) io.ReaderAt {
	t.Helper()

	reader, err := ntfs_parser.NewPagedReader(bytes.NewReader(journal), 1024, 100)
	if err != nil {
		t.Fatal(err)
	}
	return reader
}
