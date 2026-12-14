package parser

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Velocidex/ordereddict"
)

// testdata/lz4_jenkins.journal.gz comes from Ubuntu 20.04. Older than
// systemd 246, it hashes with Jenkins' lookup3 and compresses with
// LZ4. The other two journals hash with SipHash, and
// compressed_after_entry.journal.gz is compact.
var indexTests = map[string]string{
	"regular": "testdata/regular.journal.gz",
	"compact": "testdata/compressed_after_entry.journal.gz",
	"jenkins": "testdata/lz4_jenkins.journal.gz",
}

// The test journals, and real ones with e.g.
// JOURNALD_TEST_GLOB='/var/log/journal/*/*.journal'
func indexTestJournals(t *testing.T) map[string][]byte {
	result := make(map[string][]byte)
	for name, file := range indexTests {
		result[name] = unpack(t, file)
	}

	if glob := os.Getenv("JOURNALD_TEST_GLOB"); glob != "" {
		files, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			result[name] = data
		}
	}
	return result
}

type bruteEntry struct {
	offset   int64
	realtime int64
}

type bruteData struct {
	offset     int64
	payload    string
	compressed bool
	entries    []int64
}

// Walks the arena object by object, independently of the index. A
// truncated file can claim an arena larger than its size.
func bruteForce(t *testing.T, index *journalIndex, file_size int64) (
	[]bruteEntry, []*bruteData) {
	t.Helper()

	end := min(index.end, file_size)

	var entries []bruteEntry
	objects := make(map[int64]*bruteData)
	items := make(map[int64][]int64)

	payload_start := index.Profile.Off_DataObject_payload
	if index.IsCompact {
		payload_start = index.Profile.Off_CompatDataObject_payload
	}

	for i := index.first_object; i < end; {
		obj := index.Profile.ObjectHeader(index.Reader, i)
		size := obj.__real_size()
		if size < int64(obj.Size()) || size > end-i {
			break
		}

		switch obj.Type().Name {
		case "OBJECT_DATA":
			payload_offset := i + int64(obj.Size()) + payload_start
			if payload_offset >= i+size {
				break
			}
			payload := index.read_payload(index.Reader,
				payload_offset, i+size-payload_offset, obj.flags())
			objects[i] = &bruteData{
				offset:  i,
				payload: payload,
				compressed: obj.flags()&(objectCompressedXZ|
					objectCompressedLZ4|objectCompressedZSTD) != 0,
			}

			// Every payload hashes to the hash in its object,
			// except a torn (zero-filled) one in a file being
			// written.
			data := index.Profile.DataObject(index.Reader, i+int64(obj.Size()))
			if !strings.HasSuffix(payload, "\x00") &&
				data.hash() != index.hash([]byte(payload)) {
				t.Errorf("DATA object %#x: hash %#x, want %#x of %q",
					i, data.hash(), index.hash([]byte(payload)), payload)
			}

		case "OBJECT_ENTRY":
			entry := index.Profile.EntryObject(index.Reader, i+int64(obj.Size()))
			entries = append(entries, bruteEntry{offset: i, realtime: entry.realtime()})

			for j := entry.Offset + int64(entry.Size()); j < i+size; {
				var object int64
				if index.IsCompact {
					item := index.Profile.CompatEntryItem(index.Reader, j)
					object = int64(item.object())
					j += int64(item.Size())
				} else {
					item := index.Profile.EntryItem(index.Reader, j)
					object = int64(item.object())
					j += int64(item.Size())
				}
				items[object] = append(items[object], i)
			}
		}

		i += (size + 7) &^ 7
	}

	var result []*bruteData
	for offset, d := range objects {
		d.entries = items[offset]
		if len(d.entries) > 0 {
			result = append(result, d)
		}
	}
	slices.SortFunc(result, func(a, b *bruteData) int {
		return int(a.offset - b.offset)
	})

	return entries, result
}

// The entries in a stream, skipping unreadable ones (as in a
// truncated file) like GetIndexedLogs does.
func collect(index *journalIndex, s entryStream) []int64 {
	var result []int64
	if s == nil {
		return result
	}
	for offset := s.Current(); offset != 0; offset = s.Current() {
		if entry, _ := index.entry(offset); entry != nil {
			result = append(result, offset)
		}
		s.Next()
	}
	return result
}

func TestParseMatches(t *testing.T) {
	groups, err := parse_matches([]string{"A=1", "B=x=y", "A=2", "C="})
	if err != nil {
		t.Fatal(err)
	}
	want := []matchGroup{
		{field: "A", payloads: [][]byte{[]byte("A=1"), []byte("A=2")}},
		{field: "B", payloads: [][]byte{[]byte("B=x=y")}},
		{field: "C", payloads: [][]byte{[]byte("C=")}},
	}
	if fmt.Sprint(groups) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", groups, want)
	}

	for _, bad := range []string{"NOEQUALS", "=value"} {
		_, err := parse_matches([]string{bad})
		if err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// Every list in the index holds the entries a walk of the arena finds.
func TestIndexListsTheEntries(t *testing.T) {
	for name, data := range indexTestJournals(t) {
		t.Run(name, func(t *testing.T) {
			journal, err := OpenFile(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			index, err := journal.new_index()
			if err != nil {
				t.Fatal(err)
			}

			entries, objects := bruteForce(t, index, int64(len(data)))
			compressed := 0
			for _, d := range objects {
				if d.compressed {
					compressed++
				}
			}
			t.Logf("compact=%v keyed=%v entries=%d values=%d compressed=%d",
				index.IsCompact, index.keyed, len(entries), len(objects), compressed)

			var all []int64
			for i, e := range entries {
				all = append(all, e.offset)
				if i > 0 && e.realtime < entries[i-1].realtime {
					t.Errorf("realtime goes back at entry %#x", e.offset)
				}
			}
			if got := collect(index, index.all_entries()); !slices.Equal(got, all) {
				t.Errorf("all entries: got %v, want %v", got, all)
			}

			for _, d := range objects {
				if got := index.find_data([]byte(d.payload)); got != d.offset {
					t.Errorf("find_data(%q) = %#x, want %#x", d.payload, got, d.offset)
					continue
				}

				groups, err := parse_matches([]string{d.payload})
				if err != nil {
					t.Fatal(err)
				}
				got := collect(index, index.matching_entries(groups))
				if !slices.Equal(got, d.entries) {
					t.Errorf("entries of %q: got %v, want %v", d.payload, got, d.entries)
				}
			}

			missing, _ := parse_matches([]string{"_SYSTEMD_UNIT=no-such.service"})
			if got := collect(index, index.matching_entries(missing)); len(got) != 0 {
				t.Errorf("a missing value has the entries %v", got)
			}
		})
	}
}

func rowJSON(t *testing.T, row *ordereddict.Dict) string {
	t.Helper()

	serialized, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(serialized)
}

// Whether a raw row satisfies the matches, as journalctl does.
func rowMatches(row *ordereddict.Dict, groups []matchGroup) bool {
	for _, group := range groups {
		value, _ := row.Get(group.field)
		var values []string
		switch v := value.(type) {
		case string:
			values = []string{v}
		case []string:
			values = v
		}

		found := false
		for _, payload := range group.payloads {
			_, want, _ := strings.Cut(string(payload), "=")
			if slices.Contains(values, want) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// GetIndexedLogs returns the rows of GetLogs that satisfy the matches.
func TestGetIndexedLogsReturnsTheRowsOfGetLogs(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	for name, data := range indexTestJournals(t) {
		t.Run(name, func(t *testing.T) {
			journal, err := OpenFile(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			index, err := journal.new_index()
			if err != nil {
				t.Fatal(err)
			}
			entries, objects := bruteForce(t, index, int64(len(data)))
			if len(entries) == 0 || len(objects) == 0 {
				t.Skip("no entries")
			}

			for i := 0; i < 100; i++ {
				journal, err := OpenFile(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				journal.RawLogs = true

				// Half the time, a random time range.
				if rng.Intn(2) == 0 {
					a := entries[rng.Intn(len(entries))].realtime
					b := entries[rng.Intn(len(entries))].realtime
					journal.MinTime = time.UnixMicro(min(a, b))
					journal.MaxTime = time.UnixMicro(max(a, b))
				}

				// Sometimes a sequence number range.
				if rng.Intn(4) == 0 {
					journal.MinSeq = uint64(rng.Intn(len(entries)))
				}
				if rng.Intn(4) == 0 {
					journal.MaxSeq = uint64(rng.Intn(len(entries)) + 1)
				}

				// Up to three values, at times one that does not
				// exist.
				var matches []string
				for j := rng.Intn(4); j > 0; j-- {
					matches = append(matches, objects[rng.Intn(len(objects))].payload)
				}
				if rng.Intn(10) == 0 {
					matches = append(matches, "_SYSTEMD_UNIT=no-such.service")
				}
				groups, err := parse_matches(matches)
				if err != nil {
					t.Fatal(err)
				}

				var want []string
				for row := range journal.GetLogs(context.Background()) {
					if rowMatches(row, groups) {
						want = append(want, rowJSON(t, row))
					}
				}

				output, err := journal.GetIndexedLogs(context.Background(), matches)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for row := range output {
					got = append(got, rowJSON(t, row))
				}

				if !slices.Equal(got, want) {
					t.Fatalf("matches %q, time %v to %v, seq %d to %d: got %d rows, want %d",
						matches, journal.MinTime, journal.MaxTime,
						journal.MinSeq, journal.MaxSeq, len(got), len(want))
				}
			}
		})
	}
}

func TestGetIndexedLogsRefusesAnInvalidMatch(t *testing.T) {
	journal, err := OpenFile(bytes.NewReader(unpack(t, indexTests["regular"])))
	if err != nil {
		t.Fatal(err)
	}
	_, err = journal.GetIndexedLogs(context.Background(), []string{"NOEQUALS"})
	if err == nil {
		t.Fatal("no error")
	}
}

// Like systemd, refuse a journal with an incompatible flag we do not
// know. OpenFile still opens it, as before.
func TestGetIndexedLogsRefusesUnknownIncompatibleFlags(t *testing.T) {
	data := unpack(t, indexTests["regular"])
	offset := NewJournalProfile().Off_FileHeader_incompatible_flags

	withFlags := func(flags uint32) *JournalFile {
		modified := slices.Clone(data)
		binary.LittleEndian.PutUint32(modified[offset:], flags)
		journal, err := OpenFile(bytes.NewReader(modified))
		if err != nil {
			t.Fatal(err)
		}
		return journal
	}

	if err := withFlags(known_incompatible_flags).CheckIncompatibleFlags(); err != nil {
		t.Errorf("the known flags are refused: %v", err)
	}

	for _, flag := range []uint32{1 << 5, 1 << 31} {
		journal := withFlags(flag | 1<<2)

		_, err := journal.GetIndexedLogs(context.Background(), nil)
		if !errors.Is(err, ErrUnknownIncompatibleFlags) {
			t.Errorf("flag %#x: got %v, want ErrUnknownIncompatibleFlags", flag, err)
		}
	}
}
