//go:build !darwin && !linux && !freebsd

package store

import "math"

func metadataSpoolFreeBytes(string) (int64, error) { return math.MaxInt64, nil }
