package filesystem_xfs

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/go-volumes/safeio"
)

// inodeMaxBytes returns a safe ceiling for any allocation sized from an
// inode's attacker-controlled di_size. A file/symlink cannot legitimately
// occupy more bytes than its allocated blocks (di_nblocks × blockSize); we
// add one block of slack for tail rounding. This bounds class-(A) OOM:
// di_size = 2^60 no longer drives a 2^60-byte make().
func inodeMaxBytes(sb *superblock, in *inode) int64 {
	blocks := in.nBlocks
	// Guard the multiply: nBlocks is a 64-bit on-disk field. Cap at a value
	// whose ×blockSize cannot overflow int64.
	const cap = (1 << 48)
	if blocks > cap {
		blocks = cap
	}
	return (int64(blocks) + 1) * int64(sb.blockSize)
}

// readFileData reads and returns the full content of a regular file.
func readFileData(r io.ReaderAt, partOff int64, sb *superblock, in *inode) ([]byte, error) {
	switch in.format {
	case inodeFmtLocal:
		// Inline data: the file content is stored directly in the data fork.
		if uint64(len(in.dataFork())) < in.size {
			return nil, fmt.Errorf("xfs: inline inode %d size %d exceeds fork space %d",
				in.num, in.size, len(in.dataFork()))
		}
		out := make([]byte, in.size)
		copy(out, in.dataFork())
		return out, nil

	case inodeFmtExtents:
		exts, err := inlineExtentsIn(sb, in)
		if err != nil {
			return nil, fmt.Errorf("xfs: inode %d extents: %w", in.num, err)
		}
		return readExtents(r, partOff, sb, exts, in.size, in)

	case inodeFmtBtree:
		exts, err := btreeExtents(r, partOff, sb, in)
		if err != nil {
			return nil, fmt.Errorf("xfs: inode %d btree extents: %w", in.num, err)
		}
		return readExtents(r, partOff, sb, exts, in.size, in)

	default:
		return nil, fmt.Errorf("xfs: inode %d unsupported fork format %d", in.num, in.format)
	}
}

// xfsSymlinkHdrSize is the size of struct xfs_dsymlink_hdr that prefixes every
// data block of a remote (extent-based) symlink on a v5 (CRC) filesystem.
// xfsSymlinkMagic ("XSLM") is its leading sl_magic field.
const (
	xfsSymlinkHdrSize = 56
	xfsSymlinkMagic   = "XSLM"
)

// readSymlinkTarget reads the target path of a symbolic link inode.
//
// Short targets are stored inline in the data fork (local format). Longer
// targets are "remote": stored in data blocks. On a v5/CRC filesystem the
// kernel prefixes each remote block with a 56-byte xfs_dsymlink_hdr (magic
// "XSLM") that must be stripped before the target bytes; v4 filesystems (and
// this driver's own writer) store the bytes with no header. We detect the
// header per block by its magic so both layouts read correctly. readFileData
// cannot be used for remote symlinks because it would return the header bytes
// as part of the target.
func readSymlinkTarget(r io.ReaderAt, partOff int64, sb *superblock, in *inode) ([]byte, error) {
	if in.format == inodeFmtLocal {
		fork := in.dataFork()
		if uint64(len(fork)) < in.size {
			return nil, fmt.Errorf("xfs: symlink inode %d size %d exceeds fork space %d",
				in.num, in.size, len(fork))
		}
		out := make([]byte, in.size)
		copy(out, in.dataFork())
		return out, nil
	}

	var (
		exts []extent
		err  error
	)
	switch in.format {
	case inodeFmtExtents:
		exts, err = inlineExtentsIn(sb, in)
	case inodeFmtBtree:
		exts, err = btreeExtents(r, partOff, sb, in)
	default:
		return nil, fmt.Errorf("xfs: symlink inode %d unsupported fork format %d", in.num, in.format)
	}
	if err != nil {
		return nil, fmt.Errorf("xfs: symlink inode %d extents: %w", in.num, err)
	}

	// C3: bound the target buffer by the inode's allocated blocks, not by the
	// attacker-controlled di_size, so a 2^60 di_size cannot OOM.
	buf, err := safeio.MakeBytes(int64(in.size), fileCeiling(sb, in))
	if err != nil {
		return nil, fmt.Errorf("xfs: symlink inode %d size %d: %w", in.num, in.size, err)
	}
	out := buf[:0]
	remaining := int(in.size)
	for _, e := range exts {
		for b := uint32(0); b < e.count && remaining > 0; b++ {
			blk, err := readRawBlock(r, partOff, sb, e.startBlock+uint64(b))
			if err != nil {
				return nil, err
			}
			hdr := 0
			if len(blk) >= len(xfsSymlinkMagic) && string(blk[:len(xfsSymlinkMagic)]) == xfsSymlinkMagic {
				hdr = xfsSymlinkHdrSize
			}
			if len(blk) <= hdr {
				continue
			}
			payload := blk[hdr:]
			if len(payload) > remaining {
				payload = payload[:remaining]
			}
			out = append(out, payload...)
			remaining -= len(payload)
		}
	}
	return out, nil
}

// inlineExtents returns the flat extent list stored in an inode data fork
// (format == inodeFmtExtents).
func inlineExtents(in *inode) ([]extent, error) {
	fork := in.dataFork()
	// Compare in uint64: nExts is attacker-controlled and nExts*16 wraps int
	// on a 32-bit build.
	nExts := int(in.nExts)
	if uint64(in.nExts) > uint64(len(fork))/16 {
		return nil, fmt.Errorf("data fork too small for %d extents", nExts)
	}
	exts := make([]extent, nExts)
	for i := range exts {
		exts[i] = decodeExtent(fork[i*16:])
	}
	if err := validateExtents(exts, in.num); err != nil {
		return nil, err
	}
	return exts, nil
}

// btreeExtents walks the in-inode bmbt B-tree and collects all leaf extents.
//
// The in-inode root uses a compact 4-byte header (xfs_bmdr_block_t):
//
//	offset 0: level uint16 (big-endian)
//	offset 2: numrecs uint16 (big-endian)
//
// For a leaf root (level==0), numrecs extent records follow immediately.
// For an internal root (level>0), numrecs keys (16 bytes each) are followed
// by numrecs pointers (8 bytes each, absolute FS block numbers).
func btreeExtents(r io.ReaderAt, partOff int64, sb *superblock, in *inode) ([]extent, error) {
	exts, err := btreeExtentsUnchecked(r, partOff, sb, in)
	if err != nil {
		return nil, err
	}
	if err := validateExtents(exts, in.num); err != nil {
		return nil, err
	}
	if err := checkExtentsInVolume(sb, exts, in.num); err != nil {
		return nil, err
	}
	return exts, nil
}

func btreeExtentsUnchecked(r io.ReaderAt, partOff int64, sb *superblock, in *inode) ([]extent, error) {
	fork := in.dataFork()
	if len(fork) < 4 {
		return nil, fmt.Errorf("inode %d btree fork too short", in.num)
	}
	be := binary.BigEndian
	level := be.Uint16(fork[0:])
	numrecs := be.Uint16(fork[2:])

	if level == 0 {
		// Leaf root: extent records directly in the fork.
		return btreeLeafExtents(fork[4:], int(numrecs)), nil
	}

	// Internal root: follow the leftmost pointer chain down to the leaves.
	// Keys are 16 bytes each; pointers are 8-byte absolute block numbers.
	ptrOff := 4 + int(numrecs)*16 // skip header + keys
	if len(fork) < ptrOff+int(numrecs)*8 {
		return nil, fmt.Errorf("inode %d btree root too small", in.num)
	}
	// Follow the leftmost pointer (first child) at each level. H4: bound the
	// descent depth and guard every block against being too small to index
	// blk[6:] before reading numrecs (live now that C2 admits small blocks).
	hdrSize := btreeHdrSize(sb.hasCRC)
	descend := safeio.NewLoopGuard(int(level))
	var descendSeen safeio.VisitSet
	ptr := be.Uint64(fork[ptrOff:])
	for lvl := level - 1; lvl > 0; lvl-- {
		if err := descend.Next(); err != nil {
			return nil, fmt.Errorf("xfs: inode %d btree too deep: %w", in.num, err)
		}
		if err := descendSeen.Check(ptr); err != nil {
			return nil, fmt.Errorf("xfs: inode %d btree descent cycle: %w", in.num, err)
		}
		blk, err := readRawBlock(r, partOff, sb, ptr)
		if err != nil {
			return nil, err
		}
		if len(blk) < hdrSize+8 {
			return nil, fmt.Errorf("xfs: inode %d btree block too small", in.num)
		}
		nr := int(be.Uint16(blk[6:]))
		ptrStart := hdrSize + nr*16 // skip header + keys
		if ptrStart < 0 || ptrStart+8 > len(blk) {
			return nil, fmt.Errorf("xfs: btree block too small")
		}
		ptr = be.Uint64(blk[ptrStart:])
	}

	// Read all leaf blocks at level 0 by following right-sibling links. H4:
	// bound the iteration count AND reject a cyclic sibling chain so a forged
	// rsib loop terminates instead of spinning forever.
	const maxLeaves = 65536
	walk := safeio.NewLoopGuard(maxLeaves)
	var leafSeen safeio.VisitSet
	var exts []extent
	for {
		if err := walk.Next(); err != nil {
			return nil, fmt.Errorf("xfs: inode %d btree leaf walk: %w", in.num, err)
		}
		if err := leafSeen.Check(ptr); err != nil {
			return nil, fmt.Errorf("xfs: inode %d btree sibling cycle: %w", in.num, err)
		}
		blk, err := readRawBlock(r, partOff, sb, ptr)
		if err != nil {
			return nil, err
		}
		if len(blk) < hdrSize+8 {
			return nil, fmt.Errorf("xfs: inode %d btree leaf block too small", in.num)
		}
		nr := int(be.Uint16(blk[6:]))
		leaf := btreeLeafExtents(blk[hdrSize:], nr)
		exts = append(exts, leaf...)

		// Advance to the right sibling.
		rsib := be.Uint32(blk[12:])
		if rsib == 0xFFFFFFFF {
			break
		}
		ptr = uint64(rsib)
	}
	return exts, nil
}

func btreeLeafExtents(data []byte, n int) []extent {
	// n is numrecs from the block header (up to 65535); the block holds
	// len(data)/16 records whatever the header says.
	if fit := len(data) / 16; n > fit {
		n = fit
	}
	exts := make([]extent, 0, n)
	for i := 0; i < n && (i+1)*16 <= len(data); i++ {
		exts = append(exts, decodeExtent(data[i*16:]))
	}
	return exts
}

// btreeHdrSize returns the size of the on-disk B-tree block header.
// v5 uses a 56-byte long-form header; v4 uses a 16-byte short-form header.
func btreeHdrSize(hasCRC bool) int {
	if hasCRC {
		return 56
	}
	return 16
}

// readExtents reads file data from an extent list up to size bytes.
func readExtents(r io.ReaderAt, partOff int64, sb *superblock, exts []extent, size uint64, in *inode) ([]byte, error) {
	// C3: di_size is attacker-controlled; bound the output buffer by the
	// inode's allocated blocks so a forged 2^60 size cannot OOM the host.
	out, err := safeio.MakeBytes(int64(size), fileCeiling(sb, in))
	if err != nil {
		return nil, fmt.Errorf("xfs: inode %d size %d: %w", in.num, size, err)
	}
	for _, e := range exts {
		byteStart := e.startOff * uint64(sb.blockSize)
		if byteStart >= size {
			continue
		}
		byteEnd := byteStart + uint64(e.count)*uint64(sb.blockSize)
		if byteEnd > size {
			byteEnd = size
		}
		// Reject a forged run that leaves the volume (or whose byte offset
		// overflows int64) before it becomes a read offset.
		if err := sb.checkFsbRun(e.startBlock, uint64(e.count)); err != nil {
			return nil, err
		}
		physOff, err := blockByteOffset(partOff, sb, e.startBlock)
		if err != nil {
			return nil, err
		}
		n := int(byteEnd - byteStart)
		if _, err := r.ReadAt(out[byteStart:byteStart+uint64(n)], physOff); err != nil {
			return nil, fmt.Errorf("xfs: read extent block %d: %w", e.startBlock, err)
		}
	}
	return out, nil
}
