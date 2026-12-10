package parser

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"testing"
)

// testdata/regular.journal.gz was written by systemd-journal-remote (systemd 257) with
// SYSTEMD_JOURNAL_COMPACT=0: its entry arrays hold 64 bit offsets, those of the compact file hold
// 32 bit ones. Its 38 entries fill its three entry arrays, the last array of the compact file has
// room left.
var seekTests = map[string]struct {
	file        string
	first, last uint64
}{
	"compact": {file: "testdata/compressed_after_entry.journal.gz", first: 2443, last: 2500},
	"regular": {file: "testdata/regular.journal.gz", first: 1, last: 38},
}

func TestGetLogsSendsTheEntriesAfterMinSeq(t *testing.T) {
	for name, test := range seekTests {
		t.Run(name, func(t *testing.T) {
			journal := unpack(t, test.file)

			// From before the first entry to after the last one.
			for minSeq := test.first - 1; minSeq <= test.last+1; minSeq++ {
				var want []uint64
				for seq := minSeq + 1; seq <= test.last; seq++ {
					want = append(want, seq)
				}

				got := sequenceNumbers(t, bytes.NewReader(journal), minSeq)

				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("with MinSeq %d got the entries %v, want %v", minSeq, got, want)
				}
			}
		})
	}
}

// The items of the last entry array are made to point into the unused end of the file. An item
// that is no entry must not become the start of the walk: the entries after it would be skipped.
func TestGetLogsReadsTheWholeFileWhenAnEntryArrayIsDamaged(t *testing.T) {
	test := seekTests["compact"]
	journal := unpack(t, test.file)
	unused := uint32(len(journal) - 4096)

	parsed, err := OpenFile(bytes.NewReader(journal))
	if err != nil {
		t.Fatal(err)
	}
	last_array := parsed.Header.entry_array_offset()
	for {
		next := parsed.Profile.EntryArrayObject(parsed.Reader, last_array+16).next_entry_array_offset()
		if next == 0 {
			break
		}
		last_array = next
	}
	size := int64(binary.LittleEndian.Uint64(journal[last_array+8:]))
	for item := last_array + 16 + 8; item < last_array+size; item += 4 {
		if binary.LittleEndian.Uint32(journal[item:]) != 0 {
			binary.LittleEndian.PutUint32(journal[item:], unused)
		}
	}

	got := sequenceNumbers(t, bytes.NewReader(journal), test.last-1)

	if fmt.Sprint(got) != fmt.Sprint([]uint64{test.last}) {
		t.Errorf("got the entries %v, want the last one, %d", got, test.last)
	}
}

// Counts the reads, to tell a walk of the whole file from a short one.
type countingReader struct {
	io.ReaderAt
	reads int
}

func (self *countingReader) ReadAt(buf []byte, offset int64) (int, error) {
	self.reads++
	return self.ReaderAt.ReadAt(buf, offset)
}

func TestGetLogsDoesNotReadTheEntriesBeforeMinSeq(t *testing.T) {
	for name, test := range seekTests {
		t.Run(name, func(t *testing.T) {
			journal := unpack(t, test.file)

			whole := &countingReader{ReaderAt: bytes.NewReader(journal)}
			sequenceNumbers(t, whole, 0)

			tail := &countingReader{ReaderAt: bytes.NewReader(journal)}
			sequenceNumbers(t, tail, test.last-1)

			if tail.reads*10 > whole.reads {
				t.Errorf("the last entry took %d reads, all the entries took %d", tail.reads, whole.reads)
			}
		})
	}
}

func sequenceNumbers(t *testing.T, reader io.ReaderAt, minSeq uint64) []uint64 {
	t.Helper()

	journal, err := OpenFile(reader)
	if err != nil {
		t.Fatal(err)
	}
	journal.RawLogs = true
	journal.MinSeq = minSeq

	var numbers []uint64
	for row := range journal.GetLogs(context.Background()) {
		seq, _ := row.Get("Seq")
		numbers = append(numbers, seq.(uint64))
	}
	return numbers
}

func unpack(t *testing.T, path string) []byte {
	t.Helper()

	fd, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()

	gz, err := gzip.NewReader(fd)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return journal
}
