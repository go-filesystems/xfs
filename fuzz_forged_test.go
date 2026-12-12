package filesystem_xfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// forgedBase formats one minimal volume and returns its bytes together with the
// byte offsets of the metadata a forger would target.
func forgedBase(tb testing.TB) (img []byte, sbOff, agfOff, agiOff, inoOff int64, inoSize int) {
	tb.Helper()
	p := filepath.Join(tb.TempDir(), "base.img")
	fs, err := Format(p, fmtMinSize, FormatConfig{})
	if err != nil {
		tb.Fatalf("Format: %v", err)
	}
	x := fs.(*xfsFS)
	sbOff = x.partOffset
	agfOff = x.sb.agFByteOffset(x.partOffset, 0)
	agiOff = x.sb.agIByteOffset(x.partOffset, 0)
	inoOff = inodeByteOff(x.sb, x.partOffset, x.sb.rootIno)
	inoSize = int(x.sb.inodeSize)
	if err := x.WriteFile("/seed", bytes.Repeat([]byte("s"), 6000), 0o644); err != nil {
		tb.Fatal(err)
	}
	x.Close()
	img, err = os.ReadFile(p)
	if err != nil {
		tb.Fatal(err)
	}
	return
}

// FuzzForgedVolumeWrite patches bytes of the superblock, AGF, AGI or root
// inode of a valid volume (and repairs the CRCs, so the structure is judged by
// its bounds and not by its checksum), then drives the READ and the WRITE paths
// over it. A forged volume must be refused or handled: never a panic, never a
// file longer than the volume (nothing written outside it), never an
// allocation unrelated to the input.
func FuzzForgedVolumeWrite(f *testing.F) {
	base, sbOff, agfOff, agiOff, inoOff, inoSize := forgedBase(f)
	targets := []struct {
		off  int64
		size int
		crc  int
	}{
		{sbOff, 512, sbOffCRC},
		{agfOff, 512, agfOffCRC},
		{agiOff, 512, agiOffCRC},
		{inoOff, inoSize, inoOffCRC},
	}
	// Seeds: the forgeries of the audit (forkoff, sectsize, extent start).
	f.Add(uint8(3), uint16(inoOffForkOff), []byte{255})
	f.Add(uint8(0), uint16(sbOffSectSize), []byte{0, 16})
	f.Add(uint8(3), uint16(inodeCoreSize), []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(0), uint16(sbOffAgCount), []byte{0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(1), uint16(agfOffFreeBlks), []byte{0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, which uint8, off uint16, patch []byte) {
		if len(patch) > 64 {
			patch = patch[:64]
		}
		tg := targets[int(which)%len(targets)]
		img := bytes.Clone(base)
		o := tg.off + int64(int(off)%tg.size)
		copy(img[o:], patch)
		updateCRC(img[tg.off:tg.off+int64(tg.size)], tg.crc, tg.size)

		p := filepath.Join(t.TempDir(), "f.img")
		if err := os.WriteFile(p, img, 0o644); err != nil {
			t.Fatal(err)
		}
		before := int64(len(img))
		got := allocDelta(func() {
			fs, err := Open(p, -1)
			if err != nil {
				return
			}
			defer fs.Close()
			_, _ = fs.ReadFile("/seed")
			_, _ = fs.ListDir("/")
			_ = fs.WriteFile("/w1", bytes.Repeat([]byte("w"), 9000), 0o644)
			_ = fs.WriteFile("/seed", bytes.Repeat([]byte("z"), 3000), 0o644)
			_ = fs.MkDir("/d", 0o755)
			_ = fs.Truncate("/seed", 10)
			_ = fs.DeleteFile("/w1")
		})
		if got > fuzzAllocBudget(len(patch))+64<<20 {
			t.Fatalf("allocated %d bytes for a %d-byte patch", got, len(patch))
		}
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > before {
			t.Fatalf("image grew %d -> %d: bytes written outside the volume", before, st.Size())
		}
	})
}
