package parser

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/Velocidex/ordereddict"
	"github.com/klauspost/compress/zstd"
)

type JournalFile struct {
	Reader  io.ReaderAt
	Profile *JournalProfile
	Header  *FileHeader

	IsCompact  bool
	NumEntries uint64
	NumObjects uint64
	ArenaSize  int64

	// The minimum sequence number to process
	MinSeq  uint64
	MaxSeq  uint64
	MinTime time.Time
	MaxTime time.Time

	RawLogs bool

	mu           sync.Mutex
	zstd_decoder *zstd.Decoder
}

func (self *JournalFile) Close() {
	self.mu.Lock()
	defer self.mu.Unlock()

	if self.zstd_decoder != nil {
		self.zstd_decoder.Close()
	}
	self.zstd_decoder = nil
}

func (self *JournalFile) DebugString() string {
	return self.Header.DebugString()
}

func (self *JournalFile) GetLastSequence() uint64 {
	return self.Header.tail_entry_seqnum()
}

// The objects are in the arena, which comes after the header: this
// is the offset where it ends.
func (self *JournalFile) arena_end() int64 {
	return self.Header.header_size() + self.Header.arena_size()
}

func (self *JournalFile) GetLogs(ctx context.Context) chan *ordereddict.Dict {
	output_chan := make(chan *ordereddict.Dict)

	var time_start, time_end int64

	if !self.MinTime.IsZero() {
		time_start = self.MinTime.UnixNano() / 1000
	}

	if !self.MaxTime.IsZero() {
		time_end = self.MaxTime.UnixNano() / 1000
	} else {
		time_end = int64(^uint64(0) >> 1)
	}

	go func() {
		defer close(output_chan)

		i := self.Header.header_size()
		end := self.arena_end()

		// The entries up to MinSeq are not wanted: start at the
		// last of them.
		if self.MinSeq > 0 {
			i = self.find_entry(self.MinSeq)
		}

		for i < end {
			obj := self.Profile.ObjectHeader(self.Reader, i)
			obj_size := obj.__real_size()
			if obj_size <= 0 || obj_size > end-i {
				break
			}

			switch obj.Type().Name {
			case "OBJECT_ENTRY":
				// OBJECT_ENTRY follows the object header
				entry := self.Profile.EntryObject(
					self.Reader, i+int64(obj.Size()))

				// Entries are in sequence order: none of the rest is wanted.
				if self.MaxSeq > 0 && entry.seqnum() > self.MaxSeq {
					return
				}

				// obj_size includes the object header, the entry does not
				entry_size := obj_size - int64(obj.Size())

				rt := entry.realtime()

				// Check the entry time is within range.
				if rt >= time_start && rt <= time_end &&

					// Only forward entries with sequence number
					// higher than the minimum required
					entry.seqnum() > self.MinSeq {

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
						// Sent log to channel
					}
				}
			}

			// Size is rounded up to be 64 bit aligned
			if rem := obj_size % 8; rem > 0 {
				pad := 8 - rem
				if obj_size > end-i-pad {
					break
				}
				obj_size += pad
			}
			i += obj_size
		}
	}()

	return output_chan
}

func OpenFile(reader io.ReaderAt) (*JournalFile, error) {
	self := &JournalFile{
		Reader:  reader,
		Profile: NewJournalProfile(),
	}

	self.Header = self.Profile.FileHeader(reader, 0)
	if self.Header.Signature() != "LPKSHHRH" {
		return nil, errors.New("Unknown signature!")
	}

	// The header was 208 bytes long in the first version of the
	// file format, and the objects come after it.
	if self.Header.header_size() < 208 {
		return nil, errors.New("Invalid header size!")
	}

	self.IsCompact = self.Header.incompatible_flags().IsSet("COMPACT")
	self.NumEntries = self.Header.n_entries()
	self.NumObjects = self.Header.n_objects()
	self.ArenaSize = self.Header.arena_size()

	return self, nil
}
