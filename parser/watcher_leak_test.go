package parser

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestFileWatcherClosesOpenerOnError(t *testing.T) {
	closedStart := false
	w := &fileWatcher{
		seq: -1,
		opener: func() (io.ReaderAt, func(), error) {
			return nil, func() { closedStart = true }, errors.New("reader init failed")
		},
	}
	if w.startAtTheEnd() {
		t.Fatalf("expected startAtTheEnd to return false on opener error")
	}
	if !closedStart {
		t.Fatalf("expected startAtTheEnd to invoke closer when opener returns an error")
	}

	closedPoll := false
	w2 := &fileWatcher{
		seq: 0,
		opener: func() (io.ReaderAt, func(), error) {
			return nil, func() { closedPoll = true }, errors.New("reader init failed")
		},
	}
	w2.poll(context.Background())
	if !closedPoll {
		t.Fatalf("expected poll to invoke closer when opener returns an error")
	}
}
