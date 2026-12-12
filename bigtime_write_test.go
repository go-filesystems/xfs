package filesystem_xfs

import (
	"encoding/binary"
	"testing"
	"time"
)

// A bigtime inode must be stamped in bigtime encoding: reading back what a
// setattr wrote returns the same instant (it used to be decoded as a huge
// nanosecond count from a legacy seconds+nanoseconds pair).
func TestBigtimeTimestampRoundTrip(t *testing.T) {
	raw := make([]byte, 512)
	raw[inoOffVersion] = 3
	binary.BigEndian.PutUint64(raw[inoOffFlags2:], xfsDiflag2Bigtime)
	for _, want := range []time.Time{
		time.Unix(0, 0).UTC(),
		time.Unix(1_700_000_000, 123_456_789).UTC(),
		time.Unix(-1_000_000_000, 5).UTC(), // 1938
		time.Unix(4_000_000_000, 0).UTC(),  // 2096, past 2038
	} {
		writeInodeTime(raw, inoOffMTime, want)
		if got := decodeInodeTime(raw, inoOffMTime, true); !got.Equal(want) {
			t.Errorf("bigtime round trip: wrote %v, read %v", want, got)
		}
	}
}

func TestBigtimeClamps(t *testing.T) {
	raw := make([]byte, 512)
	raw[inoOffVersion] = 3
	binary.BigEndian.PutUint64(raw[inoOffFlags2:], xfsDiflag2Bigtime)
	writeInodeTime(raw, inoOffATime, time.Unix(-1<<40, 0))
	if got := binary.BigEndian.Uint64(raw[inoOffATime:]); got != 0 {
		t.Errorf("pre-1901 not clamped to the epoch: %d", got)
	}
	writeInodeTime(raw, inoOffATime, time.Unix(1<<40, 0))
	if got := binary.BigEndian.Uint64(raw[inoOffATime:]); got != ^uint64(0) {
		t.Errorf("far future not clamped to max: %d", got)
	}
}

// A legacy inode keeps the legacy encoding.
func TestLegacyTimestampUnchanged(t *testing.T) {
	raw := make([]byte, 512)
	raw[inoOffVersion] = 3
	want := time.Unix(1_700_000_000, 42).UTC()
	writeInodeTime(raw, inoOffMTime, want)
	if got := decodeInodeTime(raw, inoOffMTime, false); !got.Equal(want) {
		t.Errorf("legacy round trip: wrote %v, read %v", want, got)
	}
}
