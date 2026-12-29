package parser

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"testing"
	"time"

	"github.com/Velocidex/ordereddict"
)

func TestGetLogsStopsOnOverflowingObjectSize(t *testing.T) {
	journal := compactJournalWithXZDataAfterEntry()
	// Set first object's __real_size near MaxInt64 so i + obj_size wraps negative.
	firstObj := int64(binary.LittleEndian.Uint64(journal[88:]))
	binary.LittleEndian.PutUint64(journal[firstObj+8:], math.MaxInt64-15)

	jf, err := OpenFile(bytes.NewReader(journal))
	if err != nil {
		t.Fatal(err)
	}
	defer jf.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range jf.GetLogs(ctx) {
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("GetLogs did not terminate on overflowing object size")
	}
}

func TestFileWatcherHandlesNilCloserAndCancelledSend(t *testing.T) {
	journal := compactJournalWithXZDataAfterEntry()
	opener := func() (io.ReaderAt, func(), error) {
		return bytes.NewReader(journal), nil, nil
	}

	w := &fileWatcher{
		opener:      opener,
		output_chan: make(chan *ordereddict.Dict),
		seq:         0,
	}
	// First poll stores reader + nil closer; second poll invokes previous closer (must not panic).
	w.poll(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.poll(ctx)
}
