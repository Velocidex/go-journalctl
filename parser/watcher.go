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

	// The sequence number of the last entry sent, -1 before the
	// first poll.
	seq int64
}

// Opens the file and sends the entries written since the last poll.
func (self *fileWatcher) poll(ctx context.Context) {
	reader, closer, err := self.opener()
	if err != nil {
		return
	}

	journal, err := OpenFile(reader)
	if err != nil {
		closer()
		return
	}

	last_seq := journal.GetLastSequence()
	if self.seq < 0 {
		self.seq = int64(last_seq)
		closer()
		return
	}

	if int64(last_seq) > self.seq {
		journal.MinSeq = uint64(self.seq)
		journal.MaxSeq = last_seq
		self.seq = int64(last_seq)

		row_chan := journal.GetLogs(context.Background())
		for {
			select {
			case <-ctx.Done():
				closer()
				return

			case row, ok := <-row_chan:
				if !ok {
					closer()
					return
				}
				self.output_chan <- row
			}
		}
	}
}
