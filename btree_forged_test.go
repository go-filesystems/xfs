package filesystem_xfs

import (
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestCheckBtreeNodeNumrecs(t *testing.T) {
	const hdr = 56
	blk := make([]byte, 512)
	binary.BigEndian.PutUint16(blk[6:], 0xFFFF) // leaf claiming 65535 records
	if err := checkBtreeNode(blk, hdr, allocRecSize, allocKeySize+allocPtrSize); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("leaf with forged numrecs: %v", err)
	}
	binary.BigEndian.PutUint16(blk[4:], 1) // interior node
	if err := checkBtreeNode(blk, hdr, allocRecSize, allocKeySize+allocPtrSize); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("node with forged numrecs: %v", err)
	}
	binary.BigEndian.PutUint16(blk[4:], 0)
	binary.BigEndian.PutUint16(blk[6:], uint16((len(blk)-hdr)/allocRecSize))
	if err := checkBtreeNode(blk, hdr, allocRecSize, allocKeySize+allocPtrSize); err != nil {
		t.Fatalf("full leaf refused: %v", err)
	}
	if err := checkBtreeNode(blk[:8], hdr, allocRecSize, allocKeySize+allocPtrSize); err == nil {
		t.Fatal("truncated block accepted")
	}
}

// A forged bno tree whose leaf claims more records than fit, or whose interior
// node points at itself, must yield an error, not a panic or a spin.
func TestBnoFindRecordForgedTree(t *testing.T) {
	_, fs := auditFormat(t)
	sb := fs.sb
	hdr := sb.agBTreeHdrSize()
	bs := int(sb.blockSize)
	orig := allocReadAGBlock
	defer func() { allocReadAGBlock = orig }()

	leaf := make([]byte, bs)
	binary.BigEndian.PutUint16(leaf[6:], 0xFFFF)
	allocReadAGBlock = func(io.ReaderAt, int64, *superblock, uint32, uint32) ([]byte, error) { return leaf, nil }
	var ferr error
	noPanic(t, "bnoFindRecord forged numrecs", func() {
		_, _, _, ferr = bnoFindRecord(fs.f, fs.partOffset, sb, 0, 1, 1, 7)
	})
	if ferr == nil {
		t.Fatal("forged numrecs accepted")
	}

	node := make([]byte, bs)
	binary.BigEndian.PutUint16(node[4:], 1)
	binary.BigEndian.PutUint16(node[6:], 1)
	ptrOff := hdr + allocMaxInternal(bs, hdr)*allocKeySize
	binary.BigEndian.PutUint32(node[ptrOff:], 1) // points at itself
	allocReadAGBlock = func(io.ReaderAt, int64, *superblock, uint32, uint32) ([]byte, error) { return node, nil }
	if _, _, _, err := bnoFindRecord(fs.f, fs.partOffset, sb, 0, 1, 2, 7); err == nil {
		t.Fatal("cyclic tree accepted")
	}
}
