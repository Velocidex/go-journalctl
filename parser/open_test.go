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

	"github.com/Velocidex/ordereddict"
)

// Object offsets in compactJournalWithXZDataAfterEntry.
const (
	headerSize = 272
	dataA      = 272 // MESSAGE=hello
	dataB      = 360 // PRIORITY=6
	entryArray = 448 // 0x1c0, the 01 at byte 257 of the header
	entry      = 480
	xzData     = 552
	fileEnd    = 4096
)

// A compact journal holding two DATA objects, an ENTRY_ARRAY, one ENTRY with two items, and an
// xz flagged DATA object written directly after the ENTRY. Walking 16 bytes past the ENTRY reads
// that DATA's type and flags (01 01) as an item offset of 257, which lands in the file header.
func compactJournalWithXZDataAfterEntry() []byte {
	b := make([]byte, fileEnd)
	le := binary.LittleEndian

	copy(b, "LPKSHHRH")
	le.PutUint32(b[12:], 1|16) // COMPRESSED_XZ | COMPACT
	le.PutUint64(b[88:], headerSize)
	le.PutUint64(b[96:], fileEnd-headerSize)
	le.PutUint64(b[144:], 5) // n_objects
	le.PutUint64(b[152:], 1) // n_entries
	le.PutUint32(b[256:], entryArray)
	le.PutUint64(b[264:], entry)

	object := func(offset int, objectType, flags byte, size int) {
		b[offset], b[offset+1] = objectType, flags
		le.PutUint64(b[offset+8:], uint64(size))
	}
	data := func(offset int, flags byte, payload string) {
		object(offset, 1, flags, 16+56+len(payload))
		copy(b[offset+16+56:], payload)
	}

	data(dataA, 0, "MESSAGE=hello")
	data(dataB, 0, "PRIORITY=6")

	object(entryArray, 6, 0, 16+8+4)
	le.PutUint32(b[entryArray+16+8:], entry)

	object(entry, 3, 0, 16+48+2*4)
	le.PutUint64(b[entry+16:], 1) // seqnum
	le.PutUint32(b[entry+16+48:], dataA)
	le.PutUint32(b[entry+16+48+4:], dataB)

	data(xzData, 1, "\xfd7zXZ\x00\x00\x00")

	return b
}

func TestGetLogsStopsAtEndOfEntryObject(t *testing.T) {
	rows := readLogs(t, bytes.NewReader(compactJournalWithXZDataAfterEntry()))

	if len(rows) != 1 {
		t.Fatalf("got %d entries, want 1", len(rows))
	}
	fields := eventData(rows[0])
	if got := fmt.Sprint(fields.Keys()); got != "[MESSAGE PRIORITY]" {
		t.Errorf("got fields %s, want [MESSAGE PRIORITY]", got)
	}
	if got, _ := fields.GetString("MESSAGE"); got != "hello" {
		t.Errorf("got MESSAGE %q, want hello", got)
	}
}

// A DATA object whose size field reads 0, as in a torn or partly written journal, gives a payload
// length of 0 - 16 - 56 = -72. It sits after the ENTRY because the object walk stops at a zero size.
func TestGetLogsSkipsDataObjectWithZeroSize(t *testing.T) {
	journal := compactJournalWithXZDataAfterEntry()
	journal[xzData+1] = 0
	binary.LittleEndian.PutUint64(journal[xzData+8:], 0)
	binary.LittleEndian.PutUint32(journal[entry+16+48+4:], xzData)

	rows := readLogs(t, bytes.NewReader(journal))

	if len(rows) != 1 {
		t.Fatalf("got %d entries, want 1", len(rows))
	}
	fields := eventData(rows[0])
	if got := fmt.Sprint(fields.Keys()); got != "[MESSAGE]" {
		t.Errorf("got fields %s, want [MESSAGE]", got)
	}
}

// testdata/compressed_after_entry.journal.gz was written by systemd-journal-remote (systemd 255)
// and passes `journalctl --verify`. Its entries have an even item count and are each followed by
// a zstd DATA object, so the same walk past the ENTRY reads an item offset of 1025, inside the
// field hash table.
func TestGetLogsSystemdJournalWithCompressedDataAfterEntry(t *testing.T) {
	rows := readLogs(t, bytes.NewReader(systemdJournal(t)))

	if len(rows) != 58 {
		t.Fatalf("got %d entries, want 58", len(rows))
	}
	if got, _ := eventData(rows[57]).GetString("SYSLOG_IDENTIFIER"); got != "kernel" {
		t.Errorf("got last entry from %q, want the kernel boot line", got)
	}
}

// The 58 entries of the systemd journal have the sequence numbers 2443 to 2500.
func TestGetLogsStopsAtMaxSeq(t *testing.T) {
	tests := map[string]struct {
		maxSeq uint64
		want   int
	}{
		"inside the file":        {maxSeq: 2452, want: 10},
		"before the first entry": {maxSeq: 2442, want: 0},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			journal, err := OpenFile(bytes.NewReader(systemdJournal(t)))
			if err != nil {
				t.Fatal(err)
			}
			journal.MaxSeq = test.maxSeq

			got := 0
			for range journal.GetLogs(context.Background()) {
				got++
			}

			if got != test.want {
				t.Errorf("got %d entries, want %d", got, test.want)
			}
		})
	}
}

func systemdJournal(t *testing.T) []byte {
	t.Helper()

	fd, err := os.Open("testdata/compressed_after_entry.journal.gz")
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

// journald fills a file up to its size limit, so the last objects of a full file start in its last
// header_size bytes. Here the xz DATA is made to reach up to an ENTRY that ends with the file.
func TestGetLogsReadsAnEntryAtTheEndOfTheFile(t *testing.T) {
	const lastEntry = fileEnd - (16 + 48 + 2*4)

	journal := compactJournalWithXZDataAfterEntry()
	le := binary.LittleEndian

	le.PutUint64(journal[xzData+8:], lastEntry-xzData)

	journal[lastEntry] = 3
	le.PutUint64(journal[lastEntry+8:], fileEnd-lastEntry)
	le.PutUint64(journal[lastEntry+16:], 2) // seqnum
	le.PutUint32(journal[lastEntry+16+48:], dataA)
	le.PutUint32(journal[lastEntry+16+48+4:], dataB)

	rows := readLogs(t, bytes.NewReader(journal))

	if len(rows) != 2 {
		t.Fatalf("got %d entries, want 2", len(rows))
	}
	if got, _ := eventData(rows[1]).GetString("MESSAGE"); got != "hello" {
		t.Errorf("got MESSAGE %q in the last entry, want hello", got)
	}
}

// The newest fields of the last entry are right before it. Here the entry at the end of the file
// has a DATA object of its own, which also starts in the last header_size bytes.
func TestGetLogsReadsTheFieldsAtTheEndOfTheFile(t *testing.T) {
	const (
		lastEntry = fileEnd - (16 + 48 + 2*4)
		lastData  = lastEntry - 88 // 16 + 56 + len("MESSAGE=bye"), aligned
	)

	journal := compactJournalWithXZDataAfterEntry()
	le := binary.LittleEndian

	le.PutUint64(journal[xzData+8:], lastData-xzData)

	journal[lastData] = 1
	le.PutUint64(journal[lastData+8:], 16+56+uint64(len("MESSAGE=bye")))
	copy(journal[lastData+16+56:], "MESSAGE=bye")

	journal[lastEntry] = 3
	le.PutUint64(journal[lastEntry+8:], fileEnd-lastEntry)
	le.PutUint64(journal[lastEntry+16:], 2) // seqnum
	le.PutUint32(journal[lastEntry+16+48:], lastData)
	le.PutUint32(journal[lastEntry+16+48+4:], dataB)

	rows := readLogs(t, bytes.NewReader(journal))

	if len(rows) != 2 {
		t.Fatalf("got %d entries, want 2", len(rows))
	}
	fields := eventData(rows[1])
	if got := fmt.Sprint(fields.Keys()); got != "[MESSAGE PRIORITY]" {
		t.Errorf("got fields %s in the last entry, want [MESSAGE PRIORITY]", got)
	}
	if got, _ := fields.GetString("MESSAGE"); got != "bye" {
		t.Errorf("got MESSAGE %q in the last entry, want bye", got)
	}
}

func TestRawLogsHaveTheSequenceNumber(t *testing.T) {
	rows := readRawLogs(t, bytes.NewReader(compactJournalWithXZDataAfterEntry()))

	if len(rows) != 1 {
		t.Fatalf("got %d entries, want 1", len(rows))
	}
	if got, _ := rows[0].Get("Seq"); got != uint64(1) {
		t.Errorf("got sequence number %v, want 1", got)
	}
}

// The second item of the entry is turned into a second MESSAGE, of the same length as PRIORITY=6.
func TestRawLogsKeepEveryValueOfARepeatedField(t *testing.T) {
	journal := compactJournalWithXZDataAfterEntry()
	copy(journal[dataB+16+56:], "MESSAGE=yo")

	rows := readRawLogs(t, bytes.NewReader(journal))

	if len(rows) != 1 {
		t.Fatalf("got %d entries, want 1", len(rows))
	}
	if got, _ := rows[0].Get("MESSAGE"); fmt.Sprint(got) != "[hello yo]" {
		t.Errorf("got MESSAGE %v, want [hello yo]", got)
	}
}

func readLogs(t *testing.T, reader io.ReaderAt) []*ordereddict.Dict {
	t.Helper()

	journal, err := OpenFile(reader)
	if err != nil {
		t.Fatal(err)
	}

	var rows []*ordereddict.Dict
	for row := range journal.GetLogs(context.Background()) {
		rows = append(rows, row)
	}
	return rows
}

func readRawLogs(t *testing.T, reader io.ReaderAt) []*ordereddict.Dict {
	t.Helper()

	journal, err := OpenFile(reader)
	if err != nil {
		t.Fatal(err)
	}
	journal.RawLogs = true

	var rows []*ordereddict.Dict
	for row := range journal.GetLogs(context.Background()) {
		rows = append(rows, row)
	}
	return rows
}

func eventData(row *ordereddict.Dict) *ordereddict.Dict {
	value, _ := row.Get("EventData")
	return value.(*ordereddict.Dict)
}
