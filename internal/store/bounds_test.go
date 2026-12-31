package store

import (
	"errors"
	"math"
	"syscall"
	"testing"
)

func TestVolumeSpaceBounds(t *testing.T) {
	for _, test := range []struct {
		total, available uint64
		block, wantFree  int64
		wantUsage        int
	}{
		{1000, 700, 4096, 700 * 4096, 30},
		{1000, 701, 4096, 701 * 4096, 29},
		{1 << 62, 1 << 61, 1, 1 << 61, 50},
		{1 << 60, 1 << 58, 4096, math.MaxInt64, 75},
		{math.MaxUint64, 0, 1, 0, 100},
		{math.MaxUint64, 1, 1, 1, 99},
		{math.MaxUint64, math.MaxUint64, 1, math.MaxInt64, 0},
	} {
		got, err := volumeSpace(test.total, test.available, test.block)
		if err != nil || got.free != test.wantFree || got.usedPercent != test.wantUsage {
			t.Fatal(test, got, err)
		}
	}
	for _, unit := range []int64{-1, 0} {
		if _, err := volumeSpace(100, 50, unit); !errors.Is(err, syscall.EIO) {
			t.Fatal(unit, err)
		}
	}
	if _, err := volumeSpace(0, 0, 1); !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	if _, err := volumeSpace(50, 51, 1); !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
}

func TestRejectInvalidMetadataBeforeExport(t *testing.T) {
	for _, stmt := range []string{
		"UPDATE nodes SET size=1152921504606846977 WHERE ino=2",
		"UPDATE nodes SET subdirs=4294967295 WHERE ino=1",
		"UPDATE nodes SET hits=-1",
		"UPDATE nodes SET generation=-1",
		"UPDATE nodes SET mode=mode|2048 WHERE ino=2",
		"UPDATE entries SET cookie=-1",
		"INSERT INTO xattrs VALUES (2,'user.',x'00')",
	} {
		t.Run(stmt, func(t *testing.T) {
			s := fresh(t)
			file(t, s, "data")
			_, err := s.db.Exec(stmt)
			must(t, err)
			if _, err = s.Check(t.Context()); !errors.Is(err, ErrCorrupt) {
				t.Fatal(err)
			}
		})
	}
}
