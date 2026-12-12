package filesystem_xfs

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-volumes/safeio"
)

// walkCase drives one of the four B-tree walkers that read untrusted nodes.
type walkCase struct {
	name   string
	ptrOff func(sb *superblock, blkLen int) int
	run    func(fs *xfsFS) error
}

func walkCases() []walkCase {
	allocPtr := func(sb *superblock, n int) int {
		h := sb.agBTreeHdrSize()
		return h + allocMaxInternal(n, h)*allocKeySize
	}
	inobtPtr := func(sb *superblock, n int) int {
		h := sb.agBTreeHdrSize()
		return h + inobtMaxInternal(n, h)*inobtKeySize
	}
	return []walkCase{
		{"bnoFindRecord", allocPtr, func(fs *xfsFS) error {
			_, _, _, err := bnoFindRecord(fs.f, fs.partOffset, fs.sb, 0, 1, 2, 7)
			return err
		}},
		{"allocBTreeInsert", allocPtr, func(fs *xfsFS) error {
			return allocBTreeInsert(fs.f, fs.partOffset, fs.sb, 0, 1, 2, 7, 1, true)
		}},
		{"inobtFindFree", inobtPtr, func(fs *xfsFS) error {
			_, _, _, err := inobtFindFree(fs.f, fs.partOffset, fs.sb, 0, 1, 2)
			return err
		}},
		{"inobtFindRecord", inobtPtr, func(fs *xfsFS) error {
			_, _, _, err := inobtFindRecord(fs.f, fs.partOffset, fs.sb, 0, 1, 2, 7)
			return err
		}},
	}
}

func stubBlocks(t *testing.T, f func(agRel uint32) []byte) {
	t.Helper()
	orig := allocReadAGBlock
	t.Cleanup(func() { allocReadAGBlock = orig })
	allocReadAGBlock = func(_ io.ReaderAt, _ int64, _ *superblock, _ uint32, agRel uint32) ([]byte, error) {
		return f(agRel), nil
	}
}

// A node claiming more records than fit is refused with ErrBlockOutOfRange, on
// the leaf and the interior shape, by every walker.
func TestWalkersRefuseForgedNumrecs(t *testing.T) {
	_, fs := auditFormat(t)
	for _, c := range walkCases() {
		for _, lvl := range []uint16{0, 1} {
			blk := make([]byte, fs.sb.blockSize)
			binary.BigEndian.PutUint16(blk[4:], lvl)
			binary.BigEndian.PutUint16(blk[6:], 0xFFFF)
			stubBlocks(t, func(uint32) []byte { return blk })
			var err error
			noPanic(t, c.name, func() { err = c.run(fs) })
			if !errors.Is(err, ErrBlockOutOfRange) {
				t.Errorf("%s level %d: err = %v, want ErrBlockOutOfRange", c.name, lvl, err)
			}
		}
	}
}

// An interior node pointing at itself is a cycle, reported as one at the second
// visit rather than after the step budget.
func TestWalkersRefuseCycle(t *testing.T) {
	_, fs := auditFormat(t)
	for _, c := range walkCases() {
		blk := make([]byte, fs.sb.blockSize)
		binary.BigEndian.PutUint16(blk[4:], 1)
		binary.BigEndian.PutUint16(blk[6:], 1)
		binary.BigEndian.PutUint32(blk[c.ptrOff(fs.sb, len(blk)):], 1)
		stubBlocks(t, func(uint32) []byte { return blk })
		err := c.run(fs)
		if !errors.Is(err, safeio.ErrCycle) || !strings.Contains(err.Error(), "cycle") {
			t.Errorf("%s: err = %v, want a cycle refusal", c.name, err)
		}
	}
}

// A chain of distinct blocks longer than allocBTreeMaxSteps is refused by the
// step budget; a shorter one reaches its leaf.
func TestWalkersStepBudget(t *testing.T) {
	_, fs := auditFormat(t)
	for _, c := range walkCases() {
		for _, tc := range []struct {
			name   string
			length uint32
			budget bool
		}{
			{"past budget", allocBTreeMaxSteps + 5, true},
			{"within budget", 50, false},
		} {
			blk := make([]byte, fs.sb.blockSize)
			po := c.ptrOff(fs.sb, len(blk))
			stubBlocks(t, func(agRel uint32) []byte {
				for i := range blk {
					blk[i] = 0
				}
				if agRel < tc.length {
					binary.BigEndian.PutUint16(blk[4:], 1)
					binary.BigEndian.PutUint16(blk[6:], 1)
					binary.BigEndian.PutUint32(blk[po:], agRel+1)
				}
				if agRel >= tc.length && strings.HasPrefix(c.name, "inobtFindFree") {
					binary.BigEndian.PutUint32(blk[12:], 0xFFFFFFFF)
				}
				return blk
			})
			err := c.run(fs)
			got := err != nil && strings.Contains(err.Error(), "traversal")
			if got != tc.budget {
				t.Errorf("%s %s: err = %v, step-budget refusal = %v, want %v", c.name, tc.name, err, got, tc.budget)
			}
		}
	}
}

// checkBtreeNode edge cases that no other refusal covers.
func TestCheckBtreeNodeShortBlocks(t *testing.T) {
	blk := make([]byte, 512)
	// A block one byte short of its header must be refused, not accepted
	// because the record arithmetic rounds toward zero.
	if err := checkBtreeNode(blk[:55], 56, allocRecSize, allocKeySize+allocPtrSize); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("block shorter than header: %v", err)
	}
	// A header size under the 8 bytes the level and numrecs fields need.
	if err := checkBtreeNode(blk, 4, allocRecSize, allocKeySize+allocPtrSize); !errors.Is(err, ErrBlockOutOfRange) {
		t.Errorf("header size 4: %v", err)
	}
	if err := checkBtreeNode(blk, 8, allocRecSize, allocKeySize+allocPtrSize); err != nil {
		t.Errorf("header size 8 refused: %v", err)
	}
}
