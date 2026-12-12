<p align="center"><img src="https://raw.githubusercontent.com/go-filesystems/brand/main/social/go-filesystems-xfs.png" alt="go-filesystems/xfs" width="720"></p>

# xfs

[![Go Reference](https://pkg.go.dev/badge/github.com/go-filesystems/xfs.svg)](https://pkg.go.dev/github.com/go-filesystems/xfs)
[![License: BSD-3-Clause](https://img.shields.io/badge/License-BSD%203--Clause-blue.svg)](https://opensource.org/licenses/BSD-3-Clause)
[![CI](https://github.com/go-filesystems/xfs/actions/workflows/ci.yml/badge.svg)](https://github.com/go-filesystems/xfs/actions/workflows/ci.yml)

Pure-Go read/write access to XFS filesystem images — no root privileges, no external tools, no CGO.

Supports v5 XFS images (CRC32c metadata checksums, ftype). MBR/GPT partition tables are auto-detected.

Limitations: checksums are verified on read for the superblock, AGF, AGI and
inodes only (btree and directory blocks are not yet verified); the journal is
not replayed (unclean images are opened as-is); the free-inode btree (finobt)
and reverse-map btree (rmapbt) are not maintained on write.

## References

https://docs.kernel.org/filesystems/xfs/index.html

## Support summary

| Feature | Status | Notes |
|---|---:|---|
| Open / Close | ✅ | Supports v5 XFS images (ftype, CRC32c) |
| Format | ✅ | Creates XFS images |
| Grow / Resize | ✅ | Whole-AG **and partial last-AG** growth (`xfs_growfs`-style); shrink returns `ErrShrinkUnsupported` |
| Reflink (shared extents / COW) | ✅ | `FormatConfig.Reflink`; per-AG refcount B-tree, `FS.Reflink` clone, COW-aware delete/overwrite |
| Quotas (user / group / project) | ✅ | `FormatConfig.Quota`; classic quota inodes + dquots, kept consistent by an inode-scan quotacheck |
| ReadFile | ✅ | Full file reads supported, incl. `NREXT64` (64-bit extent counts) images from modern `mkfs.xfs` |
| OpenFile (`filesystem.Opener`) | ✅ | Positional reads: the extent list is read at open, each `ReadAt` reads only the blocks of its window (holes and unwritten extents as zeros). A 1 MiB read at 50 MiB of a 56 MiB file allocates nothing through it and 58.7 MB through `ReadFile` |
| WriteFile | ✅ | Full file writes supported |
| MkDir / Delete / Rename | ✅ | Directory and rename operations supported |
| Stat / timestamps | ✅ | Legacy and `BIGTIME` (64-bit) timestamps, as written by modern `mkfs.xfs` |
| ReadLink / Symlinks | ✅ | Inline and remote (extent-based) targets, incl. the v5 `xfs_dsymlink_hdr` written by the kernel |
| Partitioned images | ✅ | MBR/GPT auto-detected |
| Extended metadata | ✅ | `ExtendedStat` (uid/gid, timestamps, link count, generation); `Chown` / `Chmod` / `Chtimes` / `Truncate` / `Link` (hardlinks) |
| Volume label | ✅ | `Label` / `SetLabel` |
| Layered backends | ✅ | `OpenFromDevice(BlockBackend, partIndex)` for LUKS/qcow2/in-memory callers that don't hand over an `*os.File`-backed image |

All three advanced features above produce `xfs_repair -n`-clean images (validated
against `xfsprogs` 6.13 in CI on native amd64/arm64 runners).

## Advanced features

### Reflink (shared extents, copy-on-write)

Format with `FormatConfig{Reflink: true}` to enable the
`XFS_SB_FEAT_RO_COMPAT_REFLINK` feature bit and a per-AG reference-count B-tree
(`refcountbt`, matching `mkfs.xfs -m reflink=1,rmapbt=0`). `FS.Reflink(src, dst)`
then clones a file so it shares physical extents; deleting or overwriting a
reflinked file is copy-on-write (the shared extents' reference counts are
decremented and blocks are freed only when no longer shared).

### Quotas

Format with `FormatConfig{Quota: QuotaConfig{User, Group, Project, Enforce}}` to
create the classic (non-metadir) quota inodes (`sb_uquotino`/`sb_gquotino`/
`sb_pquotino`), seed their dquot clusters, and set `sb_qflags` + the
`XFS_SB_VERSION_QUOTABIT`. Block/inode accounting is kept consistent after every
mutating operation by a full inode-scan quotacheck.

## Limitations

- Snapshots are an LVM/device-mapper concern, not an XFS on-disk feature, and are
  out of scope for this filesystem-format library.
- Residuals in the advanced features: the reference-count B-tree is single-level
  (a share touching more distinct extents than fit one root block returns an
  error rather than growing the tree); growing a filesystem whose current last AG
  is already partial (in-place extension of that AG) is not supported — the last
  AG must be full before the next grow; quota files are a single dquot block, so
  identities beyond ~30 (one block of dquots) are not tracked.
- Intended for testing and tooling; not recommended for production workloads.

## Untrusted input

An image is attacker-controlled bytes. Every allocation and walk the driver sizes
from a value read off the image is checked against what the image can hold
**before** it happens (tests assert the allocation or the device-read count for
each refused road):

| Input | Bound |
|---|---|
| `di_size` for `ReadFile` / remote symlinks | the smallest of `di_nblocks` (+1 block), the superblock's `sb_dblocks`, and `DefaultMaxReadSize` (1 GiB; `fs.(interface{ SetMaxReadSize(int64) })` changes it). `di_nblocks` and `sb_dblocks` are themselves read from the image, so the read limit is what finally bounds the buffer; refused with `ErrTooLarge` |
| symlinks followed in ONE path lookup | at most `safeio.MaxSymlinks` (40) in total, not only in depth: a chain `l0 -> l1/l1 -> ...` costs 2^n lookups otherwise; refused with `ErrSymlinkLoop` (`go-volumes/safeio` `SymlinkBudget`) |
| directory tree walked by `DeleteDir` | checked without recursion before anything is changed: a directory entry naming an ancestor (cycle), a directory reachable twice, or nesting deeper than `safeio.MaxTreeDepth` is refused (`safeio.ErrCycle` / `ErrTooDeep`) instead of recursing for ever under the fs lock |
| bmbt extent records (in-inode and B-tree) | records that overlap, in file offset or in physical blocks, are refused: each would make a reader read the same blocks again (8 overlapping records read the file 8 times) |
| B-tree leaf `numrecs` | capped by the records the block actually holds |
| allocation groups | the last AG must start inside the device; per-AG loops (free-space scans, superblock copies, inode allocation) run once per `agcount`, a 32-bit field of the image |
| inline source of a reflink | `di_size` must fit the data fork |
| B-tree descent and sibling walks | depth = `level`, 65536 leaves, no block visited twice (unchanged) |

Fuzz targets: `FuzzReadFileBomb`, `FuzzValidateExtents` (allocation and device reads
stay proportional to the input; accepted extent lists never overlap), plus the
existing `FuzzReadSuperblock`, `FuzzReadExtents`, `FuzzBtreeExtents`,
`FuzzCntFindBlock`, `FuzzReadSymlink`, `FuzzPartitionOffset`.

## Module

```
github.com/go-filesystems/xfs
```

## Supported operations

| Operation    | Status         |
|--------------|----------------|
| Open / Close | ✅ implemented |
| Format       | ✅ implemented |
| Stat         | ✅ implemented |
| ListDir      | ✅ implemented |
| ReadFile     | ✅ implemented |
| WriteFile    | ✅ implemented |
| MkDir        | ✅ implemented |
| DeleteFile   | ✅ implemented |
| DeleteDir    | ✅ implemented |
| Rename       | ✅ implemented |
| ReadLink     | ✅ implemented |
| Reflink      | ✅ implemented |
| Grow / Resize | ✅ implemented |

## API

`FS` is an interface (not a struct) — `Format`, `Open`, and `OpenFromDevice`
all return `FS`, and every method below is called through that interface
value (`fs.Reflink(...)`, not `(*FS).Reflink`).

### Format / Open

```go
type FormatConfig struct {
    UUID    [16]byte // zero = randomly generated
    Label   string
    Reflink bool        // enable shared-extent (COW) support
    Quota   QuotaConfig // enable user/group/project quota accounting
}

type QuotaConfig struct {
    User, Group, Project bool // which quota types to account
    Enforce              bool // also set the *_ENFD (limit enforcement) flags
}

func Format(path string, sizeBytes int64, cfg FormatConfig) (FS, error)
func Open(imagePath string, partIndex int) (FS, error)
func OpenFromDevice(dev BlockBackend, partIndex int) (FS, error) // layered backends (LUKS/qcow2/in-memory)
```

### FS interface

```go
type FS interface {
    filesystem.Filesystem // Close, ReadFile, ListDir, Stat, WriteFile, ReadLink,
                           // MkDir, DeleteFile, DeleteDir, Rename

    Grow(newSizeBytes int64) error   // extend to newSizeBytes, whole-AG-aligned
    Resize(newSizeBytes int64) error // routes to Grow; shrink returns filesystem.ErrShrinkUnsupported
    GrowTo(newSizeBytes int64) error // alias of Grow (filesystem.Grower)

    ExtendedStat(path string) (*InodeStat, error) // uid/gid, timestamps, link count, generation
    Chown(path string, uid, gid uint32) error
    Chmod(path string, perm os.FileMode) error
    Chtimes(path string, atime, mtime time.Time) error
    Symlink(target, linkPath string) error
    Truncate(path string, newSize int64) error
    Link(oldPath, newPath string) error

    // Reflink clones srcPath into a new file dstPath sharing srcPath's extents
    // (requires FormatConfig.Reflink); HasReflink reports the feature bit.
    Reflink(srcPath, dstPath string) error
    HasReflink() bool

    Label() string
    SetLabel(label string) error
}
```

## Implements

This package implements the `filesystem.Filesystem` contract defined in the
`github.com/go-filesystems/interface` module. Use the interface to write
generic tooling that works with other filesystem implementations in this
repository. Example:

```go
import (
    filesystem     "github.com/go-filesystems/interface"
    filesystem_xfs "github.com/go-filesystems/xfs"
)

f, _ := filesystem_xfs.Open("image.img", -1)
defer f.Close()
var fs filesystem.Filesystem = f
_, _ = fs.ReadFile("/hello.txt")
```
