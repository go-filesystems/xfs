package filesystem_xfs

import (
	"encoding/binary"
	"fmt"
	"os"
	"time"
)

// writeXfsLegacyTimespec writes an XFS legacy on-disk timestamp at dst[0:8]:
// big-endian seconds since the epoch (be32, signed) + nanoseconds (be32).
// The bigtime variant (introduced in newer XFS) packs a single int64 of
// nanoseconds; we don't emit that here — every image we open today still
// reports legacy timestamps and the kernel mounts both interchangeably.
func writeXfsLegacyTimespec(dst []byte, t time.Time) {
	be := binary.BigEndian
	be.PutUint32(dst[0:], uint32(t.Unix()))
	be.PutUint32(dst[4:], uint32(t.Nanosecond()))
}

// writeBigtime writes a bigtime on-disk timestamp at dst[0:8]: a big-endian
// uint64 count of nanoseconds since the bigtime epoch (unix time -2^31). It is
// the inverse of decodeInodeTime; values before the epoch clamp to 0 and values
// past the uint64 range clamp to the maximum.
func writeBigtime(dst []byte, t time.Time) {
	sec := t.Unix() + xfsBigtimeEpochOffset
	var total uint64
	switch {
	case sec < 0:
		total = 0
	case uint64(sec) > (^uint64(0)-999_999_999)/1_000_000_000:
		total = ^uint64(0)
	default:
		total = uint64(sec)*1_000_000_000 + uint64(t.Nanosecond())
	}
	binary.BigEndian.PutUint64(dst[0:], total)
}

// writeInodeTime stamps the timestamp at raw[off:] in the encoding the inode
// uses: bigtime when the inode carries XFS_DIFLAG2_BIGTIME, legacy otherwise.
func writeInodeTime(raw []byte, off int, t time.Time) {
	if inodeHasBigtime(raw) {
		writeBigtime(raw[off:], t)
		return
	}
	writeXfsLegacyTimespec(raw[off:], t)
}

// bumpCTime stamps the inode's ctime field with the current time. Called
// from every setattr path: POSIX considers any inode-metadata change a
// "change time" event.
func bumpCTime(in *inode) {
	writeInodeTime(in.raw, inoOffCTime, time.Now().UTC())
}

// chownInode updates the uid/gid of the inode at path. ctime is refreshed.
// Mode bits, file body, atime and mtime are left intact.
func chownInode(rw readerWriterAt, partOff int64, sb *superblock, path string, uid, gid uint32) error {
	in, err := pathLookup(rw, partOff, sb, path)
	if err != nil {
		return fmt.Errorf("xfs chown: %q: %w", path, err)
	}
	be := binary.BigEndian
	be.PutUint32(in.raw[inoOffUID:], uid)
	be.PutUint32(in.raw[inoOffGID:], gid)
	bumpCTime(in)
	return writeInode(rw, partOff, sb, in)
}

// chmodInode replaces the permission bits of the inode at path, preserving
// the file-type bits (regular/dir/symlink). ctime is refreshed.
func chmodInode(rw readerWriterAt, partOff int64, sb *superblock, path string, perm os.FileMode) error {
	in, err := pathLookup(rw, partOff, sb, path)
	if err != nil {
		return fmt.Errorf("xfs chmod: %q: %w", path, err)
	}
	be := binary.BigEndian
	cur := be.Uint16(in.raw[inoOffMode:])
	newMode := (cur &^ 0o7777) | (uint16(perm) & 0o7777)
	be.PutUint16(in.raw[inoOffMode:], newMode)
	in.mode = newMode
	bumpCTime(in)
	return writeInode(rw, partOff, sb, in)
}

// chtimesInode replaces atime and mtime on the inode at path. ctime is
// refreshed to "now" per POSIX. crtime (birth time) is left untouched.
func chtimesInode(rw readerWriterAt, partOff int64, sb *superblock, path string, atime, mtime time.Time) error {
	in, err := pathLookup(rw, partOff, sb, path)
	if err != nil {
		return fmt.Errorf("xfs chtimes: %q: %w", path, err)
	}
	writeInodeTime(in.raw, inoOffATime, atime.UTC())
	writeInodeTime(in.raw, inoOffMTime, mtime.UTC())
	bumpCTime(in)
	return writeInode(rw, partOff, sb, in)
}
