package filesystem_xfs

import (
	"bytes"
	"errors"
	"testing"
)

// A block number at or above the AG length must be refused on both the read
// and the write path instead of spilling into the next AG.
func TestAGBlockBeyondAGLengthRefused(t *testing.T) {
	sb := &superblock{blockSize: 4096, agBlocks: 16, agCount: 4, dBlocks: 64, agBlkLog: 4}
	img := bytes.NewReader(make([]byte, 64*4096))
	if _, err := readAGBlock(img, 0, sb, 0, 16); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("read agRel=agBlocks: got %v, want ErrBlockOutOfRange", err)
	}
	if _, err := readAGBlock(img, 0, sb, 0, 15); err != nil {
		t.Fatalf("read last valid block: %v", err)
	}
	w := &memWriterAt{buf: make([]byte, 64*4096)}
	if err := writeAGBTree(w, 0, sb, 0, 16, make([]byte, 4096)); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("write agRel=agBlocks: got %v, want ErrBlockOutOfRange", err)
	}
	if err := writeAGBTree(w, 0, sb, 0, 15, make([]byte, 4096)); err != nil {
		t.Fatalf("write last valid block: %v", err)
	}
}

type memWriterAt struct{ buf []byte }

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(m.buf)) {
		return 0, errors.New("out of range")
	}
	return copy(m.buf[off:], p), nil
}
