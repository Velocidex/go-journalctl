package parser

import (
	"context"
	"io"
	"time"

	"github.com/Velocidex/ordereddict"
)

type FileOpener func() (reader io.ReaderAt, closer func(), err error)

func WatchFile(ctx context.Context,
	opener FileOpener) chan *ordereddict.Dict {
	output_chan := make(chan *ordereddict.Dict)

	go func() {
		defer close(output_chan)

		watcher := &fileWatcher{
			opener:      opener,
			output_chan: output_chan,
			seq:         -1,
		}
		defer watcher.close()

		for {
			select {
			case <-ctx.Done():
				return

			case <-time.After(time.Second * 2):
				watcher.poll(ctx)
			}
		}
	}()
	return output_chan
}

type fileWatcher struct {
	opener      FileOpener
	output_chan chan *ordereddict.Dict

	// The sequence number of the newest entry seen, -1 before the
	// first poll.
	seq int64

	// The file as the last poll opened it. It is read at the next
	// poll: journald may replace the file by then, and what it
	// wrote to the old file last can only be read from here.
	reader io.ReaderAt
	closer func()
}

// Opens the file, and sends the new entries of the file that the last
// poll opened.
func (self *fileWatcher) poll(ctx context.Context) {
	if self.seq < 0 && !self.startAtTheEnd() {
		return
	}

	reader, closer, err := self.opener()
	if err != nil {
		if closer != nil {
			closer()
		}
		return
	}

	if self.reader != nil {
		self.sendNewEntries(ctx)
		if self.closer != nil {
			self.closer()
		}
	}
	self.reader = reader
	self.closer = closer
}

func (self *fileWatcher) startAtTheEnd() bool {
	reader, closer, err := self.opener()
	if err != nil {
		if closer != nil {
			closer()
		}
		return false
	}
	if closer != nil {
		defer closer()
	}

	journal, err := OpenFile(reader)
	if err != nil {
		return false
	}
	defer journal.Close()

	self.seq = int64(journal.GetLastSequence())
	return true
}

func (self *fileWatcher) sendNewEntries(ctx context.Context) {
	journal, err := OpenFile(self.reader)
	if err != nil {
		return
	}
	defer journal.Close()

	last_seq := journal.GetLastSequence()
	if int64(last_seq) <= self.seq {
		return
	}

	journal.MinSeq = uint64(self.seq)
	journal.MaxSeq = last_seq
	self.seq = int64(last_seq)

	row_chan := journal.GetLogs(ctx)
	for {
		select {
		case <-ctx.Done():
			return

		case row, ok := <-row_chan:
			if !ok {
				return
			}
			select {
			case <-ctx.Done():
				return
			case self.output_chan <- row:
			}
		}
	}
}

func (self *fileWatcher) close() {
	if self.closer != nil {
		self.closer()
	}
}
