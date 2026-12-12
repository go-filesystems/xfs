package filesystem_xfs

// Regression tests for the 2026-12-11 security audit: every on-disk address
// and length read from the image must be bounded against the volume, and a
// forged structure must be REFUSED (error, no panic, no byte touched outside
// the filesystem).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func auditFormat(t *testing.T) (string, *xfsFS) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.img")
	fs, err := Format(p, fmtMinSize, FormatConfig{})
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	x, ok := fs.(*xfsFS)
	if !ok {
		t.Fatalf("Format returned %T", fs)
	}
	return p, x
}

func auditReopen(t *testing.T, p string) (*xfsFS, error) {
	t.Helper()
	fs, err := Open(p, -1)
	if err != nil {
		fs, err = Open(p, 0)
	}
	if err != nil {
		return nil, err
	}
	return fs.(*xfsFS), nil
}

func auditPatch(t *testing.T, p string, off int64, b []byte) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

// noPanic runs fn and fails the test if it panics.
func noPanic(t *testing.T, what string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v", what, r)
		}
	}()
	fn()
}

// A forged di_forkoff must be refused when the inode is read, and must never
// let a directory write run past the inode buffer.
func TestAuditForkOffRefused(t *testing.T) {
	p, fs := auditFormat(t)
	off := inodeByteOff(fs.sb, fs.partOffset, fs.sb.rootIno)
	fs.Close()
	auditPatch(t, p, off+inoOffForkOff, []byte{255})
	// The raw patch leaves a stale CRC: opening (or the first inode read)
	// must refuse it.
	noPanic(t, "Open", func() {
		x, err := auditReopen(t, p)
		if err != nil {
			return
		}
		defer x.Close()
		if _, err := x.ReadFile("/"); !errors.Is(err, ErrBadChecksum) {
			t.Fatalf("forged inode (stale CRC) accepted: %v", err)
		}
	})
}

// Same forgery with a valid CRC: the forkoff bound must refuse it.
func TestAuditForkOffBoundWithValidCRC(t *testing.T) {
	_, fs := auditFormat(t)
	defer fs.Close()
	in, err := readInode(fs.f, fs.partOffset, fs.sb, fs.sb.rootIno)
	if err != nil {
		t.Fatal(err)
	}
	in.raw[inoOffForkOff] = 255
	if err := writeInode(fs.f, fs.partOffset, fs.sb, in); err != nil {
		t.Fatal(err)
	}
	if _, err := readInode(fs.f, fs.partOffset, fs.sb, fs.sb.rootIno); err == nil {
		t.Fatal("di_forkoff 255 accepted")
	}
	noPanic(t, "WriteFile", func() {
		for i := 0; i < 64; i++ {
			name := fmt.Sprintf("/%s%02d", strings.Repeat("n", 40), i)
			if err := fs.WriteFile(name, []byte("x"), 0o644); err != nil {
				return
			}
		}
	})
}

// sb_sectsize outside [512, 32768] or not a power of two is refused.
func TestAuditSectorSizeRefused(t *testing.T) {
	for _, ss := range []uint16{0, 16, 511, 513, 1000, 65535} {
		p, fs := auditFormat(t)
		fs.Close()
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], ss)
		auditPatch(t, p, sbOffSectSize, b[:])
		noPanic(t, "Open", func() {
			if x, err := auditReopen(t, p); err == nil {
				x.Close()
				if ss != 0 { // 0 means "unset" and falls back to 512
					t.Errorf("sectsize %d accepted", ss)
				}
			}
		})
	}
}

// A bit flip in a v5 superblock, inode, AGF or AGI is caught by its CRC.
func TestAuditCRCVerifiedOnRead(t *testing.T) {
	p, fs := auditFormat(t)
	sbv := fs.sb
	inoOff := inodeByteOff(sbv, fs.partOffset, sbv.rootIno)
	agfOff := sbv.agFByteOffset(fs.partOffset, 0)
	agiOff := sbv.agIByteOffset(fs.partOffset, 0)
	fs.Close()

	cases := []struct {
		name string
		off  int64
	}{
		{"superblock", fs.partOffset + 100},
		{"inode", inoOff + inoOffSize + 3},
		{"agf", agfOff + agfOffFreeBlks},
		{"agi", agiOff + agiOffFreeCount},
	}
	orig, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := filepath.Join(t.TempDir(), "c.img")
			img := bytes.Clone(orig)
			img[c.off] ^= 0x40
			if err := os.WriteFile(q, img, 0o644); err != nil {
				t.Fatal(err)
			}
			noPanic(t, "open+read", func() {
				x, err := auditReopen(t, q)
				if err != nil {
					if !errors.Is(err, ErrBadChecksum) {
						t.Fatalf("open: want ErrBadChecksum, got %v", err)
					}
					return
				}
				defer x.Close()
				// Lazily-read structures: touch the inode, then allocate.
				_, e1 := x.ReadFile("/")
				e2 := x.WriteFile("/f", []byte("x"), 0o644)
				if !errors.Is(e1, ErrBadChecksum) && !errors.Is(e2, ErrBadChecksum) {
					t.Fatalf("corruption in %s not detected: %v / %v", c.name, e1, e2)
				}
			})
		})
	}
}

// An extent pointing outside the volume is refused on read and on write, and
// nothing outside the filesystem is read or modified.
func TestAuditExtentOutsideVolumeRefused(t *testing.T) {
	for _, name := range []string{"pastAGCount", "pastAGEnd", "huge"} {
		t.Run(name, func(t *testing.T) {
			p, fs := auditFormat(t)
			defer fs.Close()
			if err := fs.WriteFile("/victim", bytes.Repeat([]byte("A"), 4096), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			in, err := pathLookup(fs.f, fs.partOffset, fs.sb, "/victim")
			if err != nil {
				t.Fatal(err)
			}
			exts, err := inlineExtents(in)
			if err != nil || len(exts) == 0 {
				t.Fatalf("exts=%v err=%v fmt=%d", exts, err, in.format)
			}
			var start uint64
			switch name {
			case "pastAGCount":
				start = uint64(fs.sb.agAbsBlock(fs.sb.agCount, 0))
			case "pastAGEnd":
				start = uint64(fs.sb.agAbsBlock(fs.sb.agCount-1, fs.sb.agBlocks)) + 1
			default:
				start = 1 << 50
			}
			e := exts[0]
			e.startBlock = start
			rec := encodeExtent(e)
			copy(in.dataFork(), rec[:])
			if err := writeInode(fs.f, fs.partOffset, fs.sb, in); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(p)
			noPanic(t, name, func() {
				if _, err := fs.ReadFile("/victim"); err == nil {
					t.Errorf("read of out-of-volume extent accepted")
				}
				if err := fs.WriteFile("/victim", bytes.Repeat([]byte("W"), 4096), 0o644); err == nil {
					t.Errorf("write over out-of-volume extent accepted")
				}
				if err := fs.Truncate("/victim", 0); err == nil {
					t.Errorf("truncate of out-of-volume extent accepted")
				}
				if err := fs.DeleteFile("/victim"); err == nil {
					t.Errorf("delete freeing out-of-volume extent accepted")
				}
			})
			after, _ := os.ReadFile(p)
			if len(after) != len(before) {
				t.Errorf("image length changed %d -> %d (touched outside volume)", len(before), len(after))
			}
		})
	}
}

// A forged inode number (beyond the volume) is refused by readInode and
// writeInode before any offset arithmetic.
func TestAuditForgedInodeNumberRefused(t *testing.T) {
	_, fs := auditFormat(t)
	defer fs.Close()
	for _, ino := range []uint64{1 << 62, ^uint64(0), uint64(fs.sb.agCount) << (fs.sb.agBlkLog + fs.sb.inopBLog)} {
		noPanic(t, "readInode", func() {
			if _, err := readInode(fs.f, fs.partOffset, fs.sb, ino); err == nil {
				t.Errorf("inode %#x accepted", ino)
			}
		})
	}
}

// agcount that disagrees with dblocks/agblocks, or dblocks that overflow int64
// byte offsets, are refused at geometry validation.
func TestAuditGeometryConsistency(t *testing.T) {
	cases := []struct {
		name    string
		agCount uint32
		dBlocks uint64
	}{
		{"agcount-too-big", 1 << 20, 32768},
		{"agcount-too-small", 1, 16384 * 8},
		{"dblocks-overflow", 2, 1 << 62},
		{"dblocks-zero", 2, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := buildSBBuf(4096, 16384, c.agCount, 128, 512, 8, 3, 14, 0, 0x0005, xfsSBFeatFType, 0)
			binary.BigEndian.PutUint64(buf[sbOffDBlocks:], c.dBlocks)
			updateCRC(buf, sbOffCRC, len(buf))
			if _, err := readSuperblock(bytes.NewReader(buf), 0); err == nil {
				t.Fatal("inconsistent geometry accepted")
			}
		})
	}
}

// checkFsbRun is overflow-safe for hostile (start, count).
func TestAuditCheckFsbRunOverflow(t *testing.T) {
	sb := allocTestSB()
	sb.dBlocks = uint64(sb.agBlocks) * uint64(sb.agCount)
	if err := sb.checkFsbRun(0, 1); err != nil {
		t.Fatalf("valid run refused: %v", err)
	}
	for _, c := range [][2]uint64{
		{0, ^uint64(0)},
		{^uint64(0), 1},
		{^uint64(0), ^uint64(0)},
		{uint64(sb.agAbsBlock(0, sb.agBlocks-1)), 2},
		{uint64(sb.agAbsBlock(sb.agCount, 0)), 1},
	} {
		if err := sb.checkFsbRun(c[0], c[1]); err == nil {
			t.Errorf("run %v accepted", c)
		}
	}
}
