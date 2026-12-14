package parser

// Reading a journal through its index, as journalctl does, instead of
// walking every object.
//
// A journal indexes its entries in two ways:
//
//   - The global entry array chain (FileHeader.entry_array_offset)
//     lists every entry in the order it was written.
//   - Every distinct FIELD=value payload is stored once in a DATA
//     object, found through the data hash table. A DATA object lists
//     the entries that use it: the first in entry_offset, the others
//     in an entry array chain.
//
// Entries are appended, so every list is sorted by offset and by
// sequence number. journald rotates the file when the clock jumps
// back, so the lists are also sorted by time. We can therefore bisect
// a list to the first wanted entry and merge several lists, and read
// only the entries we return.
//
// See https://systemd.io/JOURNAL_FILE_FORMAT/

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Velocidex/ordereddict"
)

// The incompatible flags known to systemd v259
// (HEADER_INCOMPATIBLE_ANY). Any other flag changes the format in a
// way we cannot know.
const known_incompatible_flags = 0x1f

// A hash chain longer than this is taken to be a corrupt loop.
const max_hash_chain = 1000000

var ErrUnknownIncompatibleFlags = errors.New("unknown incompatible flags")

// Returns ErrUnknownIncompatibleFlags if the journal sets an
// incompatible flag we do not know. systemd refuses to read such a
// file, and so should we, as we cannot know its format.
func (self *JournalFile) CheckIncompatibleFlags() error {
	unknown := self.Header.incompatible_flags().Value &^ known_incompatible_flags
	if unknown != 0 {
		return fmt.Errorf("%w %#x: the journal uses a format newer than systemd v259",
			ErrUnknownIncompatibleFlags, unknown)
	}
	return nil
}

// GetIndexedLogs returns the entries GetLogs would return (with the
// same MinTime, MaxTime, MinSeq, MaxSeq and RawLogs) that also
// satisfy the matches.
//
// Matches are journalctl style FIELD=value: matches on the same field
// are ORed, matches on different fields are ANDed. With no matches,
// every entry is returned.
//
// Only the returned entries are read, through the journal's index.
// Returns an error if the index cannot be used, in which case GetLogs
// may still be able to read the file.
func (self *JournalFile) GetIndexedLogs(
	ctx context.Context, matches []string) (chan *ordereddict.Dict, error) {

	groups, err := parse_matches(matches)
	if err != nil {
		return nil, err
	}

	index, err := self.new_index()
	if err != nil {
		return nil, err
	}

	var time_start, time_end int64

	if !self.MinTime.IsZero() {
		time_start = self.MinTime.UnixNano() / 1000
	}

	if !self.MaxTime.IsZero() {
		time_end = self.MaxTime.UnixNano() / 1000
	} else {
		time_end = int64(^uint64(0) >> 1)
	}

	output_chan := make(chan *ordereddict.Dict)

	go func() {
		defer close(output_chan)

		stream := index.matching_entries(groups)
		if stream == nil {
			return
		}

		// Skip the entries before the start.
		if time_start > 0 || self.MinSeq > 0 {
			stream.Seek(func(offset int64) bool {
				entry, _ := index.entry(offset)
				return entry != nil && (entry.realtime() < time_start ||
					entry.seqnum() <= self.MinSeq)
			})
		}

		for offset := stream.Current(); offset != 0; offset = stream.Current() {
			stream.Next()

			// An unused array slot or a torn entry.
			entry, entry_size := index.entry(offset)
			if entry == nil {
				continue
			}

			// Entries are in time and sequence order: none of the
			// rest is wanted.
			if entry.realtime() > time_end ||
				(self.MaxSeq > 0 && entry.seqnum() > self.MaxSeq) {
				return
			}

			if entry.realtime() < time_start || entry.seqnum() <= self.MinSeq {
				continue
			}

			var row *ordereddict.Dict
			if self.RawLogs {
				row = entry.GetRaw(self, entry_size)
			} else {
				row = entry.GetParsed(self, entry_size)
			}

			select {
			case <-ctx.Done():
				return
			case output_chan <- row:
			}
		}
	}()

	return output_chan, nil
}

type journalIndex struct {
	*JournalFile

	// Objects lie between these offsets.
	first_object int64
	end          int64

	keyed   bool
	file_id []byte

	hash_table     int64
	hash_item_size int64
	n_buckets      int64

	// The size of an entry array item: a 64 bit offset, or a 32 bit
	// one in a compact journal.
	item_size int64
}

func (self *JournalFile) new_index() (*journalIndex, error) {
	err := self.CheckIncompatibleFlags()
	if err != nil {
		return nil, err
	}

	result := &journalIndex{
		JournalFile:  self,
		first_object: self.Header.header_size(),
		end:          self.arena_end(),
		keyed:        self.Header.incompatible_flags().IsSet("KEYED_HASH"),
		file_id:      []byte(self.Header.file_id()),
		item_size:    8,
	}

	if self.IsCompact {
		result.item_size = 4
	}

	// The table holds the HashItems, after its object header.
	table := self.Header.data_hash_table_offset()
	table_size := self.Header.data_hash_table_size()
	if table < result.first_object || table_size < 0 ||
		table_size > result.end-table {
		return nil, fmt.Errorf("data hash table (%#x+%#x) lies outside the arena",
			table, table_size)
	}

	result.hash_table = table
	result.hash_item_size = int64(self.Profile.HashItem(self.Reader, table).Size())
	result.n_buckets = table_size / result.hash_item_size

	return result, nil
}

// Returns the header and size of the object at offset, or nil if
// offset cannot hold an object of this type.
func (self *journalIndex) object(offset int64, obj_type string) (*ObjectHeader, int64) {
	if offset < self.first_object || offset >= self.end || offset%8 != 0 {
		return nil, 0
	}

	obj := self.Profile.ObjectHeader(self.Reader, offset)
	size := obj.__real_size()
	if size < int64(obj.Size()) || size > self.end-offset ||
		obj.Type().Name != obj_type {
		return nil, 0
	}

	return obj, size
}

// Returns the entry at offset and its size (without the object
// header), or nil if offset does not hold an entry.
func (self *journalIndex) entry(offset int64) (*EntryObject, int64) {
	obj, size := self.object(offset, "OBJECT_ENTRY")
	if obj == nil {
		return nil, 0
	}

	entry := self.Profile.EntryObject(self.Reader, offset+int64(obj.Size()))
	return entry, size - int64(obj.Size())
}

// As journal_file_hash_data()
func (self *journalIndex) hash(payload []byte) uint64 {
	if self.keyed {
		return siphash24(payload, self.file_id)
	}
	return jenkins_hash64(payload)
}

// Returns the offset of the DATA object holding payload
// (FIELD=value), or 0 if the file has no such value. As
// journal_file_find_data_object_with_hash()
func (self *journalIndex) find_data(payload []byte) int64 {
	if self.n_buckets == 0 {
		return 0
	}

	hash := self.hash(payload)
	bucket := self.Profile.HashItem(self.Reader, self.hash_table+
		int64(hash%uint64(self.n_buckets))*self.hash_item_size)

	payload_start := self.Profile.Off_DataObject_payload
	if self.IsCompact {
		payload_start = self.Profile.Off_CompatDataObject_payload
	}

	offset := bucket.head_hash_offset()
	for i := 0; offset != 0 && i < max_hash_chain; i++ {
		obj, size := self.object(offset, "OBJECT_DATA")
		if obj == nil {
			return 0
		}

		data := self.Profile.DataObject(self.Reader, offset+int64(obj.Size()))
		if data.hash() == hash {
			payload_offset := data.Offset + payload_start
			payload_len := offset + size - payload_offset

			// journald keeps a compressed payload only if it is
			// smaller than the original, so we never read more
			// than the payload we look for.
			flags := obj.flags()
			compressed := flags&(objectCompressedXZ|objectCompressedLZ4|
				objectCompressedZSTD) != 0
			if payload_len == int64(len(payload)) ||
				(compressed && payload_len > 0 && payload_len < int64(len(payload))) {

				// The hash covers the uncompressed payload.
				found := self.read_payload(self.Reader,
					payload_offset, payload_len, flags)
				if found == string(payload) {
					return offset
				}
			}
		}

		offset = data.next_hash_offset()
	}

	return 0
}

// A sorted stream of entry offsets. Current() returns 0 once the
// stream is exhausted.
type entryStream interface {
	Current() int64

	// Advance past the current entry.
	Next()

	// Advance to the first entry (at or after the current one) for
	// which before() is false. before() must be true for a prefix of
	// the stream, then false.
	Seek(before func(offset int64) bool)
}

// A list of entries: an optional first entry, then an entry array
// chain holding the rest.
type entryCursor struct {
	index *journalIndex

	// The first entry of a DATA object's list, until consumed.
	extra int64

	// The current entry array, 0 when exhausted.
	array int64
	next  int64
	items int64

	// The used items in the current array and our position in it.
	count int64
	pos   int64

	// The entries left in the arrays, from the current array's start.
	remaining int64
}

// All the entries of the file, in the order they were written.
func (self *journalIndex) all_entries() *entryCursor {
	result := &entryCursor{
		index:     self,
		remaining: int64(self.NumEntries),
	}
	result.load_array(self.Header.entry_array_offset())
	return result
}

// The entries that use the DATA object at offset. n_entries counts
// entry_offset and the entries in the array chain, as in
// generic_array_bisect_for_data()
func (self *journalIndex) data_entries(offset int64) *entryCursor {
	result := &entryCursor{index: self}

	obj, _ := self.object(offset, "OBJECT_DATA")
	if obj == nil {
		return result
	}

	data := self.Profile.DataObject(self.Reader, offset+int64(obj.Size()))
	n_entries := int64(data.n_entries())
	if n_entries <= 0 {
		return result
	}

	result.extra = data.entry_offset()
	result.remaining = n_entries - 1
	result.load_array(data.entry_array_offset())
	return result
}

func (self *entryCursor) load_array(offset int64) {
	self.array = 0
	self.pos = 0
	self.count = 0

	if offset == 0 || self.remaining <= 0 {
		return
	}

	obj, size := self.index.object(offset, "OBJECT_ENTRY_ARRAY")
	if obj == nil {
		return
	}

	array_obj := self.index.Profile.EntryArrayObject(
		self.index.Reader, offset+int64(obj.Size()))
	self.items = array_obj.Offset + int64(array_obj.Size())

	capacity := (offset + size - self.items) / self.index.item_size
	self.count = min(capacity, self.remaining)
	if self.count > 0 {
		self.array = offset
		self.next = array_obj.next_entry_array_offset()
	}
}

func (self *entryCursor) next_array() {
	self.remaining -= self.count
	self.load_array(self.next)
}

func (self *entryCursor) item(i int64) int64 {
	offset := self.items + i*self.index.item_size
	if self.index.IsCompact {
		return int64(ParseUint32(self.index.Reader, offset))
	}
	return ParseInt64(self.index.Reader, offset)
}

func (self *entryCursor) Current() int64 {
	if self.extra != 0 {
		return self.extra
	}
	if self.array == 0 {
		return 0
	}
	return self.item(self.pos)
}

func (self *entryCursor) Next() {
	if self.extra != 0 {
		self.extra = 0
		return
	}

	if self.array == 0 {
		return
	}

	self.pos++
	if self.pos >= self.count {
		self.next_array()
	}
}

func (self *entryCursor) Seek(before func(offset int64) bool) {
	if self.extra != 0 {
		if !before(self.extra) {
			return
		}
		self.extra = 0
	}

	for self.array != 0 {
		// Skip a whole array when even its last entry is before
		// the target. An unused (0) item is never before, so it
		// ends the list there, as in generic_array_bisect_step()
		last := self.item(self.count - 1)
		if last != 0 && before(last) {
			self.next_array()
			continue
		}

		// Bisect for the first item that is not before. The last
		// item is known not to be.
		lo, hi := self.pos, self.count-1
		for lo < hi {
			mid := lo + (hi-lo)/2
			item := self.item(mid)
			if item != 0 && before(item) {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		self.pos = lo
		return
	}
}

// The OR of several streams.
type unionStream struct {
	streams []entryStream
}

func (self *unionStream) Current() int64 {
	var result int64
	for _, s := range self.streams {
		current := s.Current()
		if current != 0 && (result == 0 || current < result) {
			result = current
		}
	}
	return result
}

func (self *unionStream) Next() {
	current := self.Current()
	for _, s := range self.streams {
		if current != 0 && s.Current() == current {
			s.Next()
		}
	}
}

func (self *unionStream) Seek(before func(offset int64) bool) {
	for _, s := range self.streams {
		s.Seek(before)
	}
}

// The AND of several streams.
type intersectStream struct {
	streams []entryStream
}

// Advance the streams until they all agree on an entry.
func (self *intersectStream) align() {
	for {
		var target int64
		for _, s := range self.streams {
			current := s.Current()
			if current == 0 {
				return
			}
			target = max(target, current)
		}

		aligned := true
		for _, s := range self.streams {
			if s.Current() != target {
				aligned = false
				s.Seek(func(offset int64) bool {
					return offset < target
				})
			}
		}

		if aligned {
			return
		}
	}
}

func (self *intersectStream) Current() int64 {
	var result int64
	for i, s := range self.streams {
		current := s.Current()
		if current == 0 || (i > 0 && current != result) {
			return 0
		}
		result = current
	}
	return result
}

func (self *intersectStream) Next() {
	for _, s := range self.streams {
		s.Next()
	}
	self.align()
}

func (self *intersectStream) Seek(before func(offset int64) bool) {
	for _, s := range self.streams {
		s.Seek(before)
	}
	self.align()
}

// Matches on one field: any of the payloads (FIELD=value) matches.
type matchGroup struct {
	field    string
	payloads [][]byte
}

// Parses journalctl style matches (FIELD=value) into one group per
// field, in the order the fields first appear.
func parse_matches(matches []string) ([]matchGroup, error) {
	var result []matchGroup
	index := make(map[string]int)

	for _, match := range matches {
		field, _, ok := strings.Cut(match, "=")
		if !ok || field == "" {
			return nil, fmt.Errorf("invalid match %q: expected FIELD=value", match)
		}

		i, pres := index[field]
		if !pres {
			i = len(result)
			index[field] = i
			result = append(result, matchGroup{field: field})
		}
		result[i].payloads = append(result[i].payloads, []byte(match))
	}

	return result, nil
}

// The entries that satisfy the matches, or nil if none can. With no
// matches, all the entries.
func (self *journalIndex) matching_entries(groups []matchGroup) entryStream {
	if len(groups) == 0 {
		return self.all_entries()
	}

	var streams []entryStream
	for _, group := range groups {
		var alternatives []entryStream
		for _, payload := range group.payloads {
			offset := self.find_data(payload)
			if offset != 0 {
				alternatives = append(alternatives, self.data_entries(offset))
			}
		}

		switch len(alternatives) {
		case 0:
			// No value of this field is in the file, so the AND
			// cannot match.
			return nil
		case 1:
			streams = append(streams, alternatives[0])
		default:
			streams = append(streams, &unionStream{streams: alternatives})
		}
	}

	if len(streams) == 1 {
		return streams[0]
	}

	result := &intersectStream{streams: streams}
	result.align()
	return result
}
