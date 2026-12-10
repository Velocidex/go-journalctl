package parser

import "sort"

// Entry arrays double in size, so a chain is never this long.
const max_entry_arrays = 64

// Returns the offset of the last entry with a sequence number of at
// most seq, to start a walk of the objects there instead of at the
// first object.
//
// The entry arrays list the offsets of the entries in the order that
// journald wrote them. Returns the offset of the first object if
// there is no such entry, or if the arrays are not as expected.
func (self *JournalFile) find_entry(seq uint64) int64 {
	first_object := self.Header.header_size()
	end := self.arena_end()

	item_size := int64(8)
	if self.IsCompact {
		item_size = 4
	}

	result := first_object
	array := self.Header.entry_array_offset()
	for depth := 0; array != 0; depth++ {
		obj := self.Profile.ObjectHeader(self.Reader, array)
		if depth >= max_entry_arrays || array < first_object ||
			array >= end || obj.Type().Name != "OBJECT_ENTRY_ARRAY" {
			return first_object
		}

		array_obj := self.Profile.EntryArrayObject(
			self.Reader, array+int64(obj.Size()))
		items := array_obj.Offset + int64(array_obj.Size())
		array_end := array + obj.__real_size()
		count := (array_end - items) / item_size
		if array_end > end || count <= 0 {
			return first_object
		}

		entry_at := func(idx int) int64 {
			if self.IsCompact {
				return int64(ParseUint32(
					self.Reader, items+int64(idx)*item_size))
			}
			return ParseInt64(self.Reader, items+int64(idx)*item_size)
		}

		// The items of an array that is not full yet are 0.
		broken := false
		after := sort.Search(int(count), func(idx int) bool {
			entry := entry_at(idx)
			if entry == 0 {
				return true
			}
			entry_obj := self.Profile.ObjectHeader(self.Reader, entry)
			if entry < first_object || entry >= end || entry%8 != 0 ||
				entry_obj.Type().Name != "OBJECT_ENTRY" {
				broken = true
				return true
			}
			return self.Profile.EntryObject(self.Reader,
				entry+int64(entry_obj.Size())).seqnum() > seq
		})
		if broken {
			return first_object
		}

		if after > 0 {
			result = entry_at(after - 1)
		}
		if after < int(count) {
			break
		}
		array = array_obj.next_entry_array_offset()
	}

	return result
}
