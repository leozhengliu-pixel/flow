package store

import "sync/atomic"

// ZZMutant takes one fix out for a scratch run. Never committed.
var ZZMutant atomic.Int32

func zz(n int32) bool { return ZZMutant.Load() == n }
