package filesystem_xfs

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"time"
)

// inode is a parsed in-memory representation of an XFS inode.
type inode struct {
	num     uint64
	mode    uint16
	format  uint8 // di_format: 1=local, 2=extents, 3=btree
	size    uint64
	nBlocks uint64 // di_nblocks
	nExts   uint32 // di_nextents
	forkOff uint8  // di_forkoff (in 8-byte units from data-fork start)
	raw     []byte // full inode buffer (inodeSize bytes)
}

func (in *inode) isRegular() bool { return in.mode&0xF000 == 0x8000 }
func (in *inode) isDir() bool     { return in.mode&0xF000 == 0x4000 }
func (in *inode) isSymlink() bool { return in.mode&0xF000 == 0xA000 }

// dataForkOffset returns the byte offset of the data fork within the raw
// inode buffer. For v3 inodes the core is always 176 bytes.
const inodeCoreSize = 176

func (in *inode) dataFork() []byte {
	return in.raw[inodeCoreSize:]
}

// v3 inode field offsets. All fields are big-endian unless tagged otherwise.
// Layout mirrors `struct xfs_dinode` from fs/xfs/libxfs/xfs_format.h.
const (
	inoOffMagic        = 0
	inoOffMode         = 2
	inoOffVersion      = 4
	inoOffFormat       = 5
	inoOffUID          = 8  // __be32
	inoOffGID          = 12 // __be32
	inoOffNLink        = 16 // __be32
	inoOffATime        = 32 // legacy timespec: sec(be32) + nsec(be32), 8 bytes total
	inoOffMTime        = 40
	inoOffCTime        = 48
	inoOffSize         = 56
	inoOffNBlocks      = 64
	inoOffNExtents     = 76
	inoOffForkOff      = 82
	inoOffAFormat      = 83  // di_aformat (attribute-fork format)
	inoOffGen          = 92  // __be32 inode generation
	inoOffNextUnlinked = 96  // __be32 di_next_unlinked; NULLAGINO when not on the unlinked list
	inoOffCRC          = 100 // __le32, v3 only
	inoOffFlags2       = 120 // __be64 di_flags2, v3 only
	inoOffCRTime       = 144 // v3 only: legacy timespec (sec+nsec)
	inoOffIno          = 152 // uint64 absolute inode number, v3 only
	inoOffUUID         = 160 // di_uuid (16 bytes), v3 only — must match sb_uuid

	// di_big_nextents: 64-bit data-fork extent count present when the inode
	// carries the NREXT64 feature. It overlays the legacy v3 padding right
	// after di_projid_hi, NOT the di_nextents slot at offset 76.
	inoOffBigNExtents = 24

	// xfsDiflag2Reflink (XFS_DIFLAG2_REFLINK) marks an inode whose data-fork
	// extents may be shared with other inodes (copy-on-write). Every inode that
	// participates in a reflink share carries this flag; xfs_repair uses it to
	// decide whether an extent is allowed to appear in the refcount B-tree.
	xfsDiflag2Reflink = 0x02

	// xfsDiflag2Nrext64 (XFS_DIFLAG2_NREXT64) marks an inode that stores its
	// data-fork extent count in di_big_nextents. Set by modern mkfs.xfs.
	xfsDiflag2Nrext64 = 0x10

	// xfsDiflag2Bigtime (XFS_DIFLAG2_BIGTIME) marks an inode whose timestamps
	// are stored as a 64-bit nanosecond count since the bigtime epoch rather
	// than a legacy seconds+nanoseconds pair. Default in modern mkfs.xfs.
	xfsDiflag2Bigtime = 0x08

	// xfsBigtimeEpochOffset is the seconds offset of the bigtime epoch
	// (1901-12-13 20:45:52 UTC) before the Unix epoch: 2^31 seconds.
	xfsBigtimeEpochOffset = 2147483648
)

// decodeInodeTime reads the 8-byte timestamp at off in a raw inode buffer. A
// legacy timestamp is a signed seconds + nanoseconds pair; a bigtime timestamp
// (xfsDiflag2Bigtime set) is a single big-endian uint64 nanosecond count since
// the bigtime epoch.
func decodeInodeTime(raw []byte, off int, bigtime bool) time.Time {
	be := binary.BigEndian
	if bigtime {
		total := be.Uint64(raw[off:])
		sec := int64(total/1_000_000_000) - xfsBigtimeEpochOffset
		nsec := int64(total % 1_000_000_000)
		return time.Unix(sec, nsec).UTC()
	}
	sec := int64(int32(be.Uint32(raw[off:])))
	nsec := int64(int32(be.Uint32(raw[off+4:])))
	return time.Unix(sec, nsec).UTC()
}

// inodeHasBigtime reports whether an inode's timestamps use bigtime encoding.
func inodeHasBigtime(raw []byte) bool {
	return raw[inoOffVersion] >= 3 && binary.BigEndian.Uint64(raw[inoOffFlags2:])&xfsDiflag2Bigtime != 0
}

// inodeByteOff returns the absolute byte offset of inode ino within the image.
func inodeByteOff(sb *superblock, partOff int64, ino uint64) int64 {
	agBlockLog := uint64(sb.agBlkLog)
	inopBLog := uint64(sb.inopBLog)
	ag := ino >> (agBlockLog + inopBLog)
	agRel := ino & ((1 << (agBlockLog + inopBLog)) - 1)
	agBlock := agRel >> inopBLog
	blkOff := agRel & ((1 << inopBLog) - 1)
	return partOff + int64(ag)*int64(sb.agBlocks)*int64(sb.blockSize) +
		int64(agBlock)*int64(sb.blockSize) +
		int64(blkOff)*int64(sb.inodeSize)
}

// inoAG returns the allocation group number that owns ino.
func inoAG(sb *superblock, ino uint64) uint32 {
	return uint32(ino >> (uint64(sb.agBlkLog) + uint64(sb.inopBLog)))
}

// inoAGRel returns the AG-relative inode number.
func inoAGRel(sb *superblock, ino uint64) uint32 {
	mask := (uint64(1) << (uint64(sb.agBlkLog) + uint64(sb.inopBLog))) - 1
	return uint32(ino & mask)
}

// inoFromAGRel computes an absolute inode number from ag + AG-relative inode.
func inoFromAGRel(sb *superblock, ag uint32, agRel uint32) uint64 {
	return uint64(ag)<<(uint64(sb.agBlkLog)+uint64(sb.inopBLog)) | uint64(agRel)
}

// readInode reads the inode with number ino.
func readInode(r io.ReaderAt, partOff int64, sb *superblock, ino uint64) (*inode, error) {
	if err := sb.checkIno(ino); err != nil {
		return nil, err
	}
	off := inodeByteOff(sb, partOff, ino)
	buf := make([]byte, sb.inodeSize)
	if err := readBytes(r, off, buf); err != nil {
		return nil, fmt.Errorf("xfs: read inode %d: %w", ino, err)
	}
	be := binary.BigEndian
	magic := be.Uint16(buf[inoOffMagic:])
	if magic != magicInode {
		return nil, fmt.Errorf("xfs: inode %d bad magic 0x%04X", ino, magic)
	}
	if sb.hasCRC {
		// xfs_dinode_verify: a v5 filesystem has only v3 inodes, each with a
		// CRC32c over the whole inode (di_crc at offset 100).
		if buf[inoOffVersion] != 3 {
			return nil, fmt.Errorf("xfs: inode %d: version %d on a v5 filesystem: %w", ino, buf[inoOffVersion], ErrBadChecksum)
		}
		if err := checkCRC(buf, inoOffCRC, fmt.Sprintf("inode %d", ino)); err != nil {
			return nil, err
		}
	}
	in := &inode{
		num:     ino,
		mode:    be.Uint16(buf[inoOffMode:]),
		format:  buf[inoOffFormat],
		size:    be.Uint64(buf[inoOffSize:]),
		nBlocks: be.Uint64(buf[inoOffNBlocks:]),
		nExts:   be.Uint32(buf[inoOffNExtents:]),
		forkOff: buf[inoOffForkOff],
		raw:     buf,
	}
	// di_forkoff is in 8-byte units from the start of the data fork; the
	// attribute fork cannot start past the end of the inode literal area
	// (xfs_dinode_verify). Trusting it raw let a short-form directory believe
	// it had up to 2040 bytes in a ~336-byte fork.
	if int(in.forkOff)*8 > len(buf)-inodeCoreSize {
		return nil, fmt.Errorf("xfs: inode %d: di_forkoff %d beyond the inode literal area: %w", ino, in.forkOff, ErrBlockOutOfRange)
	}
	// Modern mkfs.xfs sets the NREXT64 feature, which moves the data-fork
	// extent count into the 64-bit di_big_nextents field; the legacy
	// di_nextents slot reads as 0. Without this, every extent-based file,
	// directory, or symlink on a kernel-created image looks empty.
	if buf[inoOffVersion] >= 3 && be.Uint64(buf[inoOffFlags2:])&xfsDiflag2Nrext64 != 0 {
		// Saturate rather than truncate: a count above 2^32-1 must stay
		// "too many extents", not wrap to a small plausible number.
		big := be.Uint64(buf[inoOffBigNExtents:])
		if big > math.MaxUint32 {
			big = math.MaxUint32
		}
		in.nExts = uint32(big)
	}
	return in, nil
}

// writeInode writes a (possibly modified) inode back to the image, updating
// the CRC for v5 inodes.
func writeInode(rw io.WriterAt, partOff int64, sb *superblock, in *inode) error {
	if err := sb.checkIno(in.num); err != nil {
		return err
	}
	if sb.hasCRC {
		updateCRC(in.raw, inoOffCRC, int(sb.inodeSize))
	}
	off := inodeByteOff(sb, partOff, in.num)
	if _, err := rw.WriteAt(in.raw, off); err != nil {
		return fmt.Errorf("xfs: write inode %d: %w", in.num, err)
	}
	return nil
}

// zeroInode marks inode in as unlinked/free by zeroing its mode.
func zeroInode(in *inode) {
	binary.BigEndian.PutUint16(in.raw[inoOffMode:], 0)
}

// setInodeSize updates di_size in the raw inode buffer.
func setInodeSize(in *inode, sz uint64) {
	binary.BigEndian.PutUint64(in.raw[inoOffSize:], sz)
	in.size = sz
}

// setInodeNBlocks updates di_nblocks.
func setInodeNBlocks(in *inode, n uint64) {
	binary.BigEndian.PutUint64(in.raw[inoOffNBlocks:], n)
	in.nBlocks = n
}

// setInodeNExtents updates di_nextents.
func setInodeNExtents(in *inode, n uint32) {
	binary.BigEndian.PutUint32(in.raw[inoOffNExtents:], n)
	in.nExts = n
}

// setInodeFormat updates di_format.
func setInodeFormat(in *inode, fmt uint8) {
	in.raw[inoOffFormat] = fmt
	in.format = fmt
}

// initInodeV3 initialises a fresh v3 inode in the buffer (inodeSize bytes).
// The caller is responsible for filling in the data fork and calling
// writeInode.
//
// `nlink` is the initial link count: 1 for a regular file or symlink (the
// dir entry that will point at the inode), 2 for a fresh directory (parent
// entry + "." self-reference). All four timestamp fields — atime, mtime,
// ctime, crtime (v3 birth time) — are stamped with the current time so
// `ls -l` and `stat(1)` don't show 1970.
func initInodeV3(buf []byte, ino uint64, mode uint16, inodeSize uint16, nlink uint32, uuid [16]byte) {
	clear(buf)
	be := binary.BigEndian
	be.PutUint16(buf[inoOffMagic:], magicInode)
	be.PutUint16(buf[inoOffMode:], mode)
	buf[inoOffVersion] = 3
	buf[inoOffFormat] = inodeFmtLocal // start as local; caller updates
	be.PutUint32(buf[inoOffNLink:], nlink)
	now := time.Now().UTC()
	sec := uint32(now.Unix())
	nsec := uint32(now.Nanosecond())
	stampLegacy := func(off int) {
		be.PutUint32(buf[off:], sec)
		be.PutUint32(buf[off+4:], nsec)
	}
	stampLegacy(inoOffATime)
	stampLegacy(inoOffMTime)
	stampLegacy(inoOffCTime)
	stampLegacy(inoOffCRTime)
	be.PutUint64(buf[inoOffIno:], ino)
	// Not on the AG unlinked list: di_next_unlinked = NULLAGINO. xfs_repair
	// flags a zeroed next_unlinked on every inode otherwise.
	be.PutUint32(buf[inoOffNextUnlinked:], 0xFFFFFFFF)
	// Empty attribute fork: di_aformat must be a valid format enum (extents),
	// not 0, or xfs_repair reports "bad attribute format".
	buf[inoOffAFormat] = inodeFmtExtents
	// di_uuid must match sb_uuid or the v5 inode verifier (and xfs_repair)
	// rejects the inode and clears it.
	copy(buf[inoOffUUID:inoOffUUID+16], uuid[:])
}
