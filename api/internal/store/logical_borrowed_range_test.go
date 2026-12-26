package store

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"testing"

	"flow/api/internal/domain"
)

// A storage that borrows ranges of settled storages (and ranges those
// storages borrowed themselves) reads exactly the bytes a copy would hold,
// across borrowed and own bytes, buffered and flushed, and past the end. A
// patch of a borrowed range is refused, the lender limit makes the caller
// copy, and every lender stays open until its last borrower is discarded.
func TestScaleLogicalBorrowedRangesMatchCopies(t *testing.T) {
	for _, seed := range []uint64{3, 41} {
		random := rand.New(rand.NewPCG(seed, 5))
		directory := t.TempDir()
		randomBytes := func(size int) []byte {
			data := make([]byte, size)
			for index := range data {
				data[index] = byte(random.Uint32())
			}
			return data
		}
		type modeled struct {
			storage *metadataLogicalStorage
			model   []byte
		}
		check := func(step int, s modeled) {
			t.Helper()
			for range 24 {
				offset := random.IntN(len(s.model))
				size := 1 + random.IntN(min(len(s.model)-offset, []int{8, 3000, 70000, 400000}[random.IntN(4)]))
				got := make([]byte, size)
				count, err := s.storage.ReadAt(got, int64(offset))
				if err != nil || count != size || !bytes.Equal(got, s.model[offset:offset+size]) {
					t.Fatalf("seed %d step %d: read %d+%d of %d: count %d err %v", seed, step, offset, size, len(s.model), count, err)
				}
			}
			past := make([]byte, 64)
			start := len(s.model) - 16
			if count, err := s.storage.ReadAt(past, int64(start)); !errors.Is(err, io.EOF) || count != 16 || !bytes.Equal(past[:count], s.model[start:]) {
				t.Fatalf("seed %d step %d: read past the end: count %d err %v", seed, step, count, err)
			}
		}
		base := modeled{storage: &metadataLogicalStorage{directory: directory, refs: 1}}
		base.model = randomBytes(3 << 20)
		if err := base.storage.append(base.model); err != nil {
			t.Fatal(err)
		}
		if err := base.storage.settle(); err != nil {
			t.Fatal(err)
		}
		generations := []modeled{base}
		for step := range 12 {
			lender := generations[random.IntN(len(generations))]
			next := modeled{storage: &metadataLogicalStorage{directory: directory, refs: 1}}
			if borrowed, err := next.storage.borrow(lender.storage, 0, metadataLogicalBorrowMinimum); err != nil || !borrowed {
				t.Fatalf("seed %d step %d: borrow from a settled storage = %v %v", seed, step, borrowed, err)
			}
			next.model = append(next.model, lender.model[:metadataLogicalBorrowMinimum]...)
			for range 6 {
				own := randomBytes([]int{1, 300, 50000}[random.IntN(3)])
				if err := next.storage.append(own); err != nil {
					t.Fatal(err)
				}
				next.model = append(next.model, own...)
				from := random.IntN(len(lender.model) - metadataLogicalBorrowMinimum)
				size := metadataLogicalBorrowMinimum + random.IntN(min(len(lender.model)-from-metadataLogicalBorrowMinimum, 600000)+1)
				borrowed, err := next.storage.borrow(lender.storage, int64(from), int64(size))
				if err != nil {
					t.Fatal(err)
				}
				if borrowed {
					next.model = append(next.model, lender.model[from:from+size]...)
				}
				check(step, next)
			}
			if err := next.storage.writeAt([]byte{1}, int64(metadataLogicalBorrowMinimum/2)); !errors.Is(err, ErrMetadataRecordQuery) {
				t.Fatalf("seed %d step %d: patch of a borrowed range = %v", seed, step, err)
			}
			if lent, ok := next.storage.lent(0, 1); ok || lent != nil {
				t.Fatalf("seed %d step %d: an unsettled storage lent its bytes", seed, step)
			}
			if err := next.storage.settle(); err != nil {
				t.Fatal(err)
			}
			check(step, next)
			if len(next.storage.lenders) > metadataLogicalLenderLimit {
				t.Fatalf("seed %d step %d: %d lenders", seed, step, len(next.storage.lenders))
			}
			// Borrowed ranges resolve to the storage holding the bytes.
			for _, borrow := range *next.storage.borrows.Load() {
				if borrow.lender.borrowedOverlap(borrow.from, borrow.from+borrow.size) {
					t.Fatalf("seed %d step %d: a range was borrowed from a range its lender borrowed", seed, step)
				}
			}
			generations = append(generations, next)
		}
		// Discarding every generation but the last keeps its lenders
		// readable.
		last := generations[len(generations)-1]
		for _, generation := range generations[:len(generations)-1] {
			generation.storage.Release()
		}
		check(-1, last)
		last.storage.Release()
		for _, generation := range generations {
			if generation.storage.refs != 0 {
				t.Fatalf("seed %d: a storage still has %d references", seed, generation.storage.refs)
			}
		}
	}
}

// A storage never borrows from more than metadataLogicalLenderLimit
// storages: the next borrow is refused and the caller copies.
func TestScaleLogicalBorrowedRangesLenderLimit(t *testing.T) {
	directory := t.TempDir()
	borrower := &metadataLogicalStorage{directory: directory, refs: 1}
	defer borrower.Release()
	for index := range metadataLogicalLenderLimit + 1 {
		lender := &metadataLogicalStorage{directory: directory, refs: 1}
		if err := lender.append(make([]byte, metadataLogicalBorrowMinimum)); err != nil {
			t.Fatal(err)
		}
		if err := lender.settle(); err != nil {
			t.Fatal(err)
		}
		borrowed, err := borrower.borrow(lender, 0, metadataLogicalBorrowMinimum)
		lender.Release()
		if err != nil || borrowed != (index < metadataLogicalLenderLimit) {
			t.Fatalf("borrow %d = %v %v", index, borrowed, err)
		}
	}
}

func TestLogicalBorrowedRangeReleasesOldDocumentIndex(t *testing.T) {
	before := documentPointIndexBytes.Load()
	source, err := captureMetadataLogicalSource(t.Context(), domain.Bootstrap{
		Documents: []domain.Document{{ID: "document", Title: "Original"}},
	}, copyStamp{workspaceID: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("documents")
	frame := source.fields[field]
	index, err := buildDocumentPointIndex(t.Context(), frame, nil, nil)
	if err != nil || index == nil {
		t.Fatalf("build document index: %v", err)
	}
	want := make([]byte, frame.size)
	if _, err := frame.source.ReadAt(want, frame.offset); err != nil {
		t.Fatal(err)
	}
	borrower := &metadataLogicalStorage{directory: t.TempDir(), refs: 1}
	defer borrower.Release()
	if borrowed, err := borrower.borrowAtLeast(frame.source, frame.offset, frame.size, 1); err != nil || !borrowed {
		t.Fatalf("borrow the document frame: borrowed=%t err=%v", borrowed, err)
	}
	if frame.documentPointIndex() != index {
		t.Fatal("borrowing discarded the source's live index")
	}
	source.Release()
	if frame.documentPointIndex() != nil || documentPointIndexBytes.Load() != before {
		t.Fatal("borrowed bytes retained the retired document index")
	}
	got := make([]byte, len(want))
	if _, err := borrower.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("borrowed frame changed after releasing the source: %v", err)
	}
}

// The index belongs to direct readers. A later generation can keep the
// project bytes alive without retaining the prior generation's lookup maps.
func TestLogicalBorrowedRangeReleasesOldProjectIndex(t *testing.T) {
	ctx := t.Context()
	before := documentProjectIndexBytes.Load()
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: []domain.Project{{ID: "project", Name: "Original"}}}, copyStamp{workspaceID: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	frame := source.fields[field]
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
	if err != nil || index == nil {
		t.Fatalf("project index: %v", err)
	}
	want := make([]byte, frame.size)
	if _, err := frame.source.ReadAt(want, frame.offset); err != nil {
		t.Fatal(err)
	}
	borrower := &metadataLogicalStorage{directory: t.TempDir(), refs: 1}
	defer borrower.Release()
	if borrowed, err := borrower.borrowAtLeast(frame.source, frame.offset, frame.size, 1); err != nil || !borrowed {
		t.Fatalf("borrow: %v %v", borrowed, err)
	}
	if err := frame.source.Retain(); err != nil {
		t.Fatal(err)
	}
	source.Release()
	if frame.documentProjectIndex() != index || documentProjectIndexBytes.Load() != before+index.bytes {
		t.Error("lost the live direct reader's index")
	}
	frame.source.Release()
	if frame.documentProjectIndex() != nil || documentProjectIndexBytes.Load() != before {
		t.Error("loan retained the old project index")
	}
	got := make([]byte, len(want))
	if _, err := borrower.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("borrowed project changed: %v", err)
	}
	borrower.Release()
	if documentProjectIndexBytes.Load() != before {
		t.Error("project index charge released twice")
	}
}

// A reader may keep the middle frame intact while a younger frame
// reborrows bytes from both it and its predecessor. Only the last direct
// reader returning can sever the middle frame's link to the predecessor.
func TestLogicalBorrowedRangeDirectReaderExit(t *testing.T) {
	dir := t.TempDir()
	frame := func() *metadataLogicalStorage {
		s := &metadataLogicalStorage{directory: dir, refs: 1}
		return s
	}
	store := func(s *metadataLogicalStorage, body string) {
		t.Helper()
		if err := s.append([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := s.settle(); err != nil {
			t.Fatal(err)
		}
	}
	loan := func(to, from *metadataLogicalStorage, n int64) {
		t.Helper()
		if ok, err := to.borrowAtLeast(from, 0, n, 1); err != nil || !ok {
			t.Fatalf("borrow: %v %v", ok, err)
		}
	}
	check := func(s *metadataLogicalStorage, want string) error {
		got := make([]byte, len(want))
		if n, err := s.ReadAt(got, 0); err != nil || n != len(want) || string(got) != want {
			return errors.New("borrowed frame changed")
		}
		return nil
	}
	old, middle, young, last := frame(), frame(), frame(), frame()
	store(old, "A")
	loan(middle, old, 1)
	store(middle, "B")
	old.Release()
	if err := middle.Retain(); err != nil {
		t.Fatal(err)
	}
	loan(young, middle, 2)
	store(young, "C")
	middle.Release()
	if err := check(middle, "AB"); err != nil {
		t.Fatal(err)
	}
	oldRanges := *middle.borrows.Load()
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(ready)
		for range 256 {
			if err := check(young, "ABC"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	<-ready
	middle.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A read of B that loaded the old table before release must see
	// exactly the same bytes as one starting after the table was dropped.
	var buf [1]byte
	if n, err := middle.readBorrowedAt(buf[:], 1, oldRanges); err != nil || n != 1 || buf[0] != 'B' {
		t.Fatalf("old range table: %d %q %v", n, buf, err)
	}
	buf[0] = 0
	if n, err := middle.ReadAt(buf[:], 1); err != nil || n != 1 || buf[0] != 'B' {
		t.Fatalf("released range table: %d %q %v", n, buf, err)
	}
	if err := middle.Retain(); !errors.Is(err, errMetadataLogicalClosed) {
		t.Fatalf("revived obsolete frame: %v", err)
	}
	if len(middle.lenders) != 0 || middle.borrows.Load() != nil || old.refs != 1 {
		t.Fatal("old loans survived last direct reader")
	}
	loan(last, young, 3)
	store(last, "D")
	young.Release()
	if err := check(last, "ABCD"); err != nil {
		t.Fatal(err)
	}
	last.Release()
	for _, s := range []*metadataLogicalStorage{old, middle, young, last} {
		if s.refs != 0 || s.lenderRefs != 0 || !s.closed {
			t.Fatal("storage still retained after final release")
		}
	}
}
