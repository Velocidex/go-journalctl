package parser

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	"github.com/Velocidex/ordereddict"
)

// A compact journal with one entry for each sequence number. The MESSAGE of an entry is its
// sequence number.
func journalWithEntries(seqs ...uint64) []byte {
	b := make([]byte, 4096)
	le := binary.LittleEndian

	copy(b, "LPKSHHRH")
	le.PutUint32(b[12:], 16) // COMPACT
	le.PutUint64(b[88:], headerSize)
	le.PutUint64(b[96:], uint64(len(b)-headerSize))

	object := func(offset int, objectType byte, size int) (next int) {
		b[offset] = objectType
		le.PutUint64(b[offset+8:], uint64(size))
		return offset + (size+7)/8*8
	}

	offset := headerSize
	for _, seq := range seqs {
		payload := fmt.Sprintf("MESSAGE=%d", seq)

		data := offset
		copy(b[data+16+56:], payload)
		entry := object(data, 1, 16+56+len(payload))

		le.PutUint64(b[entry+16:], seq)
		le.PutUint32(b[entry+16+48:], uint32(data))
		offset = object(entry, 3, 16+48+4)

		le.PutUint64(b[160:], seq) // tail_entry_seqnum
	}
	return b
}

// A journal file on disk. A test replaces its content to write to it.
type testFile struct {
	content []byte
}

// Reads the file as it is at the time of the read, as an open file does.
type testReader struct {
	file *testFile
}

func (self *testReader) ReadAt(buf []byte, offset int64) (int, error) {
	return bytes.NewReader(self.file.content).ReadAt(buf, offset)
}

// A watcher of the file that open returns at each poll.
func newTestWatcher(open func() *testFile) *fileWatcher {
	return &fileWatcher{
		opener: func() (io.ReaderAt, func(), error) {
			return &testReader{file: open()}, func() {}, nil
		},
		output_chan: make(chan *ordereddict.Dict, 10),
		seq:         -1,
	}
}

func sentMessages(watcher *fileWatcher) []string {
	var messages []string
	for {
		select {
		case row := <-watcher.output_chan:
			message, _ := eventData(row).GetString("MESSAGE")
			messages = append(messages, message)
		default:
			return messages
		}
	}
}

func TestWatchFileStartsAtTheEndAndSendsNewEntries(t *testing.T) {
	file := &testFile{content: journalWithEntries(1, 2)}
	watcher := newTestWatcher(func() *testFile { return file })

	watcher.poll(context.Background())
	file.content = journalWithEntries(1, 2, 3, 4)
	watcher.poll(context.Background())

	if got := fmt.Sprint(sentMessages(watcher)); got != "[3 4]" {
		t.Errorf("got entries %s, want [3 4]", got)
	}
}
