package store

import (
	"fmt"
	"os"
	"sync/atomic"
)

const (
	defaultMetadataSpoolBytes = 4 << 30
	metadataSpoolHeadroom     = 16 << 20
	MinMetadataSpoolBytes     = metadataSpoolHeadroom + 1
	metadataSpoolSetting      = "server.database.metadataSpoolBytes"
)

var metadataSpoolBytes atomic.Int64

func metadataLogicalDiskCap() int64 {
	if bytes := metadataSpoolBytes.Load(); bytes > 0 {
		return bytes
	}
	return defaultMetadataSpoolBytes
}

// A full workspace reload builds a new source before releasing the old one.
func (r *metadataResidency) startupSpoolReserve() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	reserve := int64(metadataSpoolHeadroom)
	for _, source := range r.logical {
		var bytes int64
		for _, storage := range source.stores {
			bytes += storage.bytes
		}
		reserve = max(reserve, bytes)
	}
	return reserve
}

func checkMetadataSpoolSpace(reserve int64) error {
	dir := metadataSpoolDirectory("")
	if dir == "" {
		dir = os.TempDir()
	}
	free, err := metadataSpoolFreeBytes(dir)
	if err != nil {
		return fmt.Errorf("check free space for metadata spool: %w", err)
	}
	return checkMetadataSpoolHeadroom(metadataLogicalDiskCap(), metadataLogicalDiskUsed.Load(), free, reserve)
}

func checkMetadataSpoolHeadroom(limit, used, free, reserve int64) error {
	minimumFree := max(metadataSpoolHeadroom, reserve)
	if free < minimumFree {
		return fmt.Errorf("%w: metadata spool filesystem has %d bytes free and needs %d for a workspace reload", ErrRecordSpoolBudget, free, minimumFree)
	}
	if reserve > 0 && limit-used < reserve {
		return fmt.Errorf("%w: metadata spool uses %d of %d bytes and needs %d free for a workspace reload; raise %s", ErrRecordSpoolBudget, used, limit, reserve, metadataSpoolSetting)
	}
	return nil
}
