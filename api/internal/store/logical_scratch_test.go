package store

import (
	"errors"
	"testing"
)

func setMetadataSpoolBytes(t *testing.T, bytes int64) {
	t.Helper()
	previous := metadataSpoolBytes.Swap(bytes)
	t.Cleanup(func() { metadataSpoolBytes.Store(previous) })
}

func TestLogicalBuilderKeepsDiskBudgetForItsLifetime(t *testing.T) {
	before := metadataLogicalDiskUsed.Load()
	setMetadataSpoolBytes(t, before+16)
	builder, err := newMetadataLogicalBuilder(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()

	setMetadataSpoolBytes(t, before+8)
	if err := builder.write(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if err := builder.write([]byte{0}); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("append beyond the builder's disk budget must fail")
	}
	builder.Close()

	next, err := newMetadataLogicalBuilder(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.write(make([]byte, 16)); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("the next builder must use the new disk budget")
	}
	if got := metadataLogicalDiskUsed.Load(); got != before {
		t.Fatalf("builder left %d bytes charged", got-before)
	}
}

func TestMetadataSpoolKeepsReloadHeadroom(t *testing.T) {
	const limit = int64(4 << 30)
	const reserve = int64(1 << 30)
	if err := checkMetadataSpoolHeadroom(limit, limit-reserve, reserve, reserve); err != nil {
		t.Fatalf("exact reload reserve refused: %v", err)
	}
	if err := checkMetadataSpoolHeadroom(limit, limit-reserve+1, reserve, reserve); !errors.Is(err, ErrRecordSpoolBudget) {
		t.Fatalf("quota below reload reserve: %v", err)
	}
	if err := checkMetadataSpoolHeadroom(limit, 0, reserve-1, reserve); !errors.Is(err, ErrRecordSpoolBudget) {
		t.Fatalf("filesystem below workspace reload reserve: %v", err)
	}
	if err := checkMetadataSpoolHeadroom(limit, 0, metadataSpoolHeadroom-1, 0); !errors.Is(err, ErrRecordSpoolBudget) {
		t.Fatalf("filesystem below reload reserve: %v", err)
	}
}

func TestScaleLogicalScratchContention(t *testing.T) {
	setMetadataSpoolBytes(t, 1024)
	ctx, _ := withMetadataWorkDemand(t.Context())
	before := metadataLogicalDiskUsed.Load()
	held, err := HoldMetadataLogicalDiskForTesting(512)
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	spool, err := newMetadataLogicalRecordSpool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	if _, err := spool.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	if err := spool.checkAppend(1); !errors.Is(err, ErrRecordSpoolContended) {
		t.Fatal("a fitting preflight must report contention")
	}
	if _, err := spool.Write([]byte{0}); !errors.Is(err, ErrRecordSpoolContended) {
		t.Fatal("a fitting append must report contention")
	}
	if _, err := newMetadataLogicalRecordSpool(ctx); !errors.Is(err, ErrRecordSpoolContended) {
		t.Fatal("a fitting spool creation must report contention")
	}
	for _, size := range []int64{513, metadataLogicalFileAddressBytes + 1} {
		if err := spool.checkAppend(size); !errors.Is(err, ErrRecordSpoolBudget) || errors.Is(err, ErrRecordSpoolContended) {
			t.Fatal("an append that cannot fit must retain its size refusal")
		}
	}
	held()
	if _, err := spool.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil || metadataLogicalDiskUsed.Load() != before || metadataLogicalDiskDemand(ctx).Load() != 0 {
		t.Fatal("closing a spool must return its quota")
	}
}

func TestScaleFullLogicalDiskHoldOutlastsConcurrentScratch(t *testing.T) {
	before := metadataLogicalDiskUsed.Load()
	setMetadataSpoolBytes(t, before+1024)
	ctx, _ := withMetadataWorkDemand(t.Context())
	// Concurrent work (a peer's reload) holds scratch when the disk fills.
	concurrent, err := HoldMetadataLogicalDiskForTesting(512)
	if err != nil {
		t.Fatal(err)
	}
	defer concurrent()
	full, err := HoldMetadataLogicalDiskForTesting(0)
	if err != nil {
		t.Fatal(err)
	}
	defer full()
	concurrent()
	builder, err := newMetadataLogicalBuilder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	if err := builder.write(make([]byte, 16)); !errors.Is(err, ErrRecordSpoolContended) {
		t.Fatal("scratch released by concurrent work must not reopen room under a full disk")
	}
	full()
	if err := builder.write(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	builder.Close()
	if got := metadataLogicalDiskUsed.Load(); got != before {
		t.Fatalf("holds left %d bytes charged", got-before)
	}
}
