package filesystem_xfs

// Direct tests of every refusal added by the 2026-12-11 audit fixes: each one
// is exercised with values on both sides of its guard, so a guard that is
// removed or inverted fails here and not only in the end-to-end tests.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"
)

// hsb is a hand-built two-AG geometry: AG0 has 100 blocks, AG1 has 50.
func hsb() *superblock {
	return &superblock{
		blockSize:  4096,
		sectorSize: 512,
		agBlocks:   100,
		agCount:    2,
		dBlocks:    150,
		inodeSize:  256,
		inopBlock:  16,
		inopBLog:   4,
		agBlkLog:   7,
	}
}

type recWriter struct{ writes int }

func (w *recWriter) WriteAt(p []byte, off int64) (int, error) {
	w.writes++
	return len(p), nil
}

// fillReader answers every read with a copy of buf, wherever it is read.
type fillReader struct{ buf []byte }

func (r fillReader) ReadAt(p []byte, off int64) (int, error) {
	for i := range p {
		p[i] = r.buf[i%len(r.buf)]
	}
	return len(p), nil
}

func TestAuditCheckFsbRunBounds(t *testing.T) {
	sb := hsb()
	// last block of AG0 / AG1, and one past each.
	cases := []struct {
		fsbno, count uint64
		ok           bool
	}{
		{99, 1, true},
		{100, 1, false},
		{98, 2, true},
		{99, 2, false},
		{1<<7 | 49, 1, true},
		{1<<7 | 50, 1, false},
		{2 << 7, 1, false},
		{0, 0, true},
	}
	for _, c := range cases {
		err := sb.checkFsbRun(c.fsbno, c.count)
		if (err == nil) != c.ok {
			t.Errorf("checkFsbRun(%d,%d) = %v, want ok=%v", c.fsbno, c.count, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrBlockOutOfRange) {
			t.Errorf("checkFsbRun(%d,%d): %v does not wrap ErrBlockOutOfRange", c.fsbno, c.count, err)
		}
	}
	sb.agBlkLog = 64
	if err := sb.checkFsbRun(5, 1); err == nil {
		t.Error("agBlkLog 64: checkFsbRun(5,1) accepted")
	}
}

func TestAuditCheckInoBounds(t *testing.T) {
	sb := hsb()
	shift := uint(sb.agBlkLog) + uint(sb.inopBLog)
	ino := func(ag, blk, slot uint64) uint64 {
		return ag<<shift | blk<<uint(sb.inopBLog) | slot
	}
	cases := []struct {
		ino uint64
		ok  bool
	}{
		{ino(0, 0, 0), true},
		{ino(0, 99, 15), true},
		{ino(0, 100, 0), false},
		{ino(1, 49, 0), true},
		{ino(1, 50, 0), false},
		{ino(2, 0, 0), false},
		{ino(3, 0, 0), false},
	}
	for _, c := range cases {
		err := sb.checkIno(c.ino)
		if (err == nil) != c.ok {
			t.Errorf("checkIno(%#x) = %v, want ok=%v", c.ino, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrBlockOutOfRange) {
			t.Errorf("checkIno(%#x): %v does not wrap ErrBlockOutOfRange", c.ino, err)
		}
	}
	big := hsb()
	big.agBlkLog, big.inopBLog = 40, 30
	if err := big.checkIno(5); err == nil {
		t.Error("shift 70: checkIno(5) accepted")
	}
}

func TestAuditValidateGeometryDBlocks(t *testing.T) {
	good := hsb()
	if err := validateGeometry(good); err != nil {
		t.Fatalf("hand-built geometry refused: %v", err)
	}
	huge := hsb()
	huge.dBlocks = 1 << 62
	huge.agBlocks = 1 << 31
	huge.agCount = 1 << 31
	huge.agBlkLog = 31
	if err := validateGeometry(huge); err == nil || !strings.Contains(err.Error(), "sb_dblocks") {
		t.Errorf("huge dblocks: err = %v, want sb_dblocks refusal", err)
	}
	zero := hsb()
	zero.dBlocks = 0
	if err := validateGeometry(zero); err == nil || !strings.Contains(err.Error(), "sb_dblocks") {
		t.Errorf("zero dblocks: err = %v, want sb_dblocks refusal", err)
	}
	small := hsb()
	small.dBlocks, small.agBlocks, small.agCount = 10, 100, 1
	if err := validateGeometry(small); err == nil || !strings.Contains(err.Error(), "sb_agblocks") {
		t.Errorf("agblocks > dblocks: err = %v, want sb_agblocks refusal", err)
	}
	cnt := hsb()
	cnt.agCount = 3
	if err := validateGeometry(cnt); err == nil || !strings.Contains(err.Error(), "sb_agcount") {
		t.Errorf("inconsistent agcount: err = %v, want sb_agcount refusal", err)
	}
}

func TestAuditReadSuperblockGuards(t *testing.T) {
	p, fs := auditFormat(t)
	if !fs.sb.hasCRC {
		t.Fatal("Format did not produce a v5 volume")
	}
	fs.Close()
	img, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	// Baseline: the untouched superblock is accepted.
	if _, err := readSuperblock(bytes.NewReader(img), 0); err != nil {
		t.Fatalf("baseline: %v", err)
	}

	// A root inode outside the volume, with a valid CRC, is refused.
	b := append([]byte(nil), img[:512]...)
	binary.BigEndian.PutUint64(b[sbOffRootIno:], 1<<62)
	updateCRC(b, sbOffCRC, 512)
	if _, err := readSuperblock(bytes.NewReader(b), 0); err == nil || !strings.Contains(err.Error(), "bad root inode") {
		t.Errorf("forged root inode: err = %v, want bad root inode", err)
	}

	// A 1024-byte sector: the CRC covers all of it, so the second half must be
	// read, and a short image must be refused.
	s := append([]byte(nil), img[:1024]...)
	binary.BigEndian.PutUint16(s[sbOffSectSize:], 1024)
	updateCRC(s, sbOffCRC, 1024)
	if _, err := readSuperblock(bytes.NewReader(s), 0); err != nil {
		t.Errorf("1024-byte sector with a valid CRC refused: %v", err)
	}
	// The read failure itself must be reported, not a checksum error over a
	// zero-padded buffer.
	if _, err := readSuperblock(bytes.NewReader(s[:512]), 0); err == nil ||
		errors.Is(err, ErrBadChecksum) || !strings.Contains(err.Error(), "read superblock sector") {
		t.Errorf("superblock whose second sector half is missing: err = %v, want a read error", err)
	}
	s[900] ^= 0xff
	if _, err := readSuperblock(bytes.NewReader(s), 0); !errors.Is(err, ErrBadChecksum) {
		t.Errorf("flip in the second sector half: err = %v, want ErrBadChecksum", err)
	}
}

func TestAuditReadWriteInodeGuards(t *testing.T) {
	_, fs := auditFormat(t)
	defer fs.Close()
	sb := fs.sb
	root, err := readInode(fs.f, fs.partOffset, sb, sb.rootIno)
	if err != nil {
		t.Fatal(err)
	}
	rd := fillReader{buf: root.raw}

	shift := uint(sb.agBlkLog) + uint(sb.inopBLog)
	bad := uint64(sb.agCount) << shift

	// A reader that would answer any offset: only the inode-number guard
	// stands between a forged number and a read.
	if _, err := readInode(rd, 0, sb, sb.rootIno); err != nil {
		t.Fatalf("good inode refused: %v", err)
	}
	if _, err := readInode(rd, 0, sb, bad); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("readInode(forged number) = %v, want ErrBlockOutOfRange", err)
	}

	// v5: only version 3 inodes exist, even with a valid CRC.
	for _, v := range []byte{0, 1, 2, 4} {
		raw := append([]byte(nil), root.raw...)
		raw[inoOffVersion] = v
		updateCRC(raw, inoOffCRC, len(raw))
		if _, err := readInode(fillReader{buf: raw}, 0, sb, sb.rootIno); err == nil {
			t.Errorf("inode version %d with a valid CRC accepted on a v5 volume", v)
		}
	}

	// writeInode refuses a forged number and writes nothing.
	w := &recWriter{}
	in := &inode{num: bad, raw: make([]byte, sb.inodeSize)}
	if err := writeInode(w, 0, sb, in); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("writeInode(forged number) = %v, want ErrBlockOutOfRange", err)
	}
	if w.writes != 0 {
		t.Errorf("writeInode(forged number) wrote %d times", w.writes)
	}
	in.num = sb.rootIno
	if err := writeInode(w, 0, sb, in); err != nil || w.writes != 1 {
		t.Errorf("writeInode(good number) = %v after %d writes", err, w.writes)
	}
}

func TestAuditExtentsInVolume(t *testing.T) {
	sb := hsb()
	inside := extent{startBlock: 1<<7 | 49, count: 1}
	cross := extent{startBlock: 1<<7 | 49, count: 2}
	garbage0 := extent{startBlock: 99 << 7, count: 0}
	if err := checkExtentsInVolume(sb, []extent{inside, garbage0}, 7); err != nil {
		t.Errorf("good extents refused: %v", err)
	}
	if err := checkExtentsInVolume(sb, []extent{inside, cross}, 7); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("crossing extent: err = %v, want ErrBlockOutOfRange", err)
	}

	// inlineExtentsIn must pass that refusal on.
	in := &inode{num: 7, nExts: 1, raw: make([]byte, sb.inodeSize)}
	rec := encodeExtent(cross)
	copy(in.dataFork(), rec[:])
	if _, err := inlineExtentsIn(sb, in); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("inlineExtentsIn(crossing) = %v, want ErrBlockOutOfRange", err)
	}
	rec = encodeExtent(inside)
	copy(in.dataFork(), rec[:])
	if _, err := inlineExtentsIn(sb, in); err != nil {
		t.Errorf("inlineExtentsIn(inside) = %v", err)
	}
}

func TestAuditInlineExtentsCount(t *testing.T) {
	in := &inode{num: 7, raw: make([]byte, 256)}
	fit := uint32(len(in.dataFork()) / 16)
	in.nExts = fit + 1
	noPanic(t, "inlineExtents(fit+1)", func() {
		if _, err := inlineExtents(in); err == nil || !strings.Contains(err.Error(), "too small") {
			t.Errorf("nExts %d: err = %v, want 'too small'", in.nExts, err)
		}
	})
	in.nExts = 1<<32 - 1
	noPanic(t, "inlineExtents(max)", func() {
		if _, err := inlineExtents(in); err == nil || !strings.Contains(err.Error(), "too small") {
			t.Errorf("nExts max: err = %v, want 'too small'", err)
		}
	})
	in.nExts = fit
	if _, err := inlineExtents(in); err != nil && strings.Contains(err.Error(), "too small") {
		t.Errorf("nExts %d (exactly fits) refused as too small: %v", fit, err)
	}
}

func TestAuditBlockByteOffsetAndRawWrite(t *testing.T) {
	sb := hsb()
	if _, err := blockByteOffset(0, sb, 1<<7|49); err != nil {
		t.Errorf("last block of AG1 refused: %v", err)
	}
	for _, f := range []uint64{1<<7 | 50, 2 << 7, 100} {
		if _, err := blockByteOffset(0, sb, f); !errors.Is(err, ErrBlockOutOfRange) {
			t.Errorf("blockByteOffset(%d) = %v, want ErrBlockOutOfRange", f, err)
		}
	}

	w := &recWriter{}
	blk := make([]byte, sb.blockSize)
	if err := writeRawBlock(w, 0, sb, 2<<7, blk); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("writeRawBlock(bad block) = %v, want ErrBlockOutOfRange", err)
	}
	if w.writes != 0 {
		t.Errorf("writeRawBlock(bad block) wrote %d times", w.writes)
	}

	// A two-block buffer at the last block of AG0 leaves the AG: refused,
	// nothing written; one block earlier it fits.
	two := make([]byte, 2*sb.blockSize)
	if err := writeRawBlock(w, 0, sb, 99, two); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("writeRawBlock(run leaves AG) = %v, want ErrBlockOutOfRange", err)
	}
	if w.writes != 0 {
		t.Errorf("writeRawBlock(run leaves AG) wrote %d times", w.writes)
	}
	if err := writeRawBlock(w, 0, sb, 98, two); err != nil || w.writes != 1 {
		t.Errorf("writeRawBlock(run fits) = %v after %d writes", err, w.writes)
	}

	// writeBlocksData: same bound on its own.
	w2 := &recWriter{}
	if err := writeBlocksData(w2, 0, sb, 99, 2, []byte("x")); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("writeBlocksData(run leaves AG) = %v, want ErrBlockOutOfRange", err)
	}
	if w2.writes != 0 {
		t.Errorf("writeBlocksData(run leaves AG) wrote %d times", w2.writes)
	}
}

func TestAuditFindFreeSlotForgedLength(t *testing.T) {
	for _, hasCRC := range []bool{true, false} {
		hdr := dirDataHdrSize(hasCRC)
		mk := func(length uint16) []byte {
			blk := make([]byte, 256)
			binary.BigEndian.PutUint16(blk[hdr:], dirFreeTag)
			binary.BigEndian.PutUint16(blk[hdr+2:], length)
			return blk
		}
		if got := findFreeSlot(mk(4), 2, false, hasCRC); got != -1 {
			t.Errorf("free slot of length 4: got %d, want -1", got)
		}
		if got := findFreeSlot(mk(0xFFFF), 16, false, hasCRC); got != -1 {
			t.Errorf("free slot running past the block: got %d, want -1", got)
		}
		if got := findFreeSlot(mk(uint16(256-hdr)), 16, false, hasCRC); got != hdr {
			t.Errorf("free slot filling the block: got %d, want %d", got, hdr)
		}
		if got := findFreeSlot(mk(uint16(256-hdr+1)), 16, false, hasCRC); got != -1 {
			t.Errorf("free slot one byte past the block: got %d, want -1", got)
		}
	}
}

// A forged extent reaching a file read, by either path, is an error.
func TestAuditForgedExtentReads(t *testing.T) {
	_, fs := auditFormat(t)
	defer fs.Close()
	sb := fs.sb
	bs := uint64(sb.blockSize)
	cross := extent{startOff: 0, startBlock: uint64(sb.agBlocks) - 1, count: 2}

	// readExtents (ReadFile path).
	in := &inode{num: 9, nBlocks: 8, raw: make([]byte, sb.inodeSize)}
	if _, err := readExtents(fs.f, fs.partOffset, sb, []extent{cross}, 2*bs, in); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("readExtents(run leaves AG) = %v, want ErrBlockOutOfRange", err)
	}

	// xfsFile.ReadAt (OpenFile path).
	f := &xfsFile{fs: fs, size: int64(2 * bs), exts: []extent{cross}}
	if _, err := f.ReadAt(make([]byte, 2*bs), 0); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("xfsFile.ReadAt(run leaves AG) = %v, want ErrBlockOutOfRange", err)
	}

	// btreeExtents: a leaf root whose record leaves the volume.
	bin := &inode{num: 9, format: inodeFmtBtree, raw: make([]byte, sb.inodeSize)}
	fork := bin.dataFork()
	binary.BigEndian.PutUint16(fork[2:], 1)
	rec := encodeExtent(cross)
	copy(fork[4:], rec[:])
	if _, err := btreeExtents(fs.f, fs.partOffset, sb, bin); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("btreeExtents(run leaves AG) = %v, want ErrBlockOutOfRange", err)
	}

	// OpenFile of a real file whose extent record was forged on disk.
	if err := fs.WriteFile("/f", bytes.Repeat([]byte{1}, int(bs)), 0o644); err != nil {
		t.Fatal(err)
	}
	fin, err := fsPathLookup(fs.f, fs.partOffset, sb, "/f")
	if err != nil {
		t.Fatal(err)
	}
	if fin.format != inodeFmtExtents || fin.nExts == 0 {
		t.Skipf("file is not in extent format (format %d, %d extents)", fin.format, fin.nExts)
	}
	forged := encodeExtent(extent{startOff: 0, startBlock: uint64(sb.agCount) << sb.agBlkLog, count: 1})
	copy(fin.dataFork(), forged[:])
	if err := writeInode(fs.f, fs.partOffset, sb, fin); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.OpenFile("/f"); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("OpenFile(forged extent) = %v, want ErrBlockOutOfRange", err)
	}
}
