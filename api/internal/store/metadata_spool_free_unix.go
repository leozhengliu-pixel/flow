//go:build darwin || linux || freebsd

package store

import (
	"math"

	"golang.org/x/sys/unix"
)

func metadataSpoolFreeBytes(dir string) (int64, error) {
	var state unix.Statfs_t
	if err := unix.Statfs(dir, &state); err != nil {
		return 0, err
	}
	blocks, size := uint64(state.Bavail), uint64(state.Bsize)
	if size > 0 && blocks > math.MaxInt64/size {
		return math.MaxInt64, nil
	}
	return int64(blocks * size), nil
}
