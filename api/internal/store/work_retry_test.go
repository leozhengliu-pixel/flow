package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMetadataWorkRefusalDistinguishesLiveDemand(t *testing.T) {
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: newMetadataWorkBudget(10)}}
	ctx, demand := withMetadataWorkDemand(t.Context())
	_, release, err := repo.tryAdmitAdditionalMetadataWork(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(ctx, 3); !errors.Is(err, ErrMetadataWorkBudget) || MetadataWorkContended(err) {
		t.Fatal("an attempt too big for the entire budget must stay a size refusal")
	}
	release()

	_, releaseOther, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOther()
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(ctx, 3); !MetadataWorkContended(err) {
		t.Fatal("released work must not make a later refusal look permanent")
	}
	releaseOther()
	if !repo.awaitMetadataWork(ctx, demand, time.Now().Add(time.Second)) {
		t.Fatal("the attempt fits again after other work releases")
	}
}

func TestMetadataWorkPageRetryUsesOrdinaryRoomAndReserve(t *testing.T) {
	const limit = 256 << 20
	budget := newMetadataWorkBudget(limit)
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: budget}}
	reserve := budget.reserve()
	_, releaseRead, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-reserve-4<<20+1)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseRead()
	pageCtx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	_, releasePage, err := repo.tryAdmitAdditionalMetadataWork(pageCtx, reserve/4-2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePage()
	// Queued writes hold their whole share, so the page cannot borrow it.
	queuedCtx, _ := interactiveWriteContext(t, time.Minute)
	_, releaseQueued, err := repo.tryAdmitAdditionalMetadataWork(queuedCtx, reserve-reserve/4)
	if err != nil {
		t.Fatal(err)
	}
	attempt, demand := withMetadataWorkDemand(pageCtx)
	_, releaseBase, err := repo.tryAdmitAdditionalMetadataWork(attempt, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(attempt, 4<<20); !MetadataWorkContended(err) {
		t.Fatalf("page past both allowances = %v, want contention", err)
	}
	releaseBase()
	releaseQueued()
	releaseRead()
	_, releaseRead, err = repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-reserve-4<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseRead()
	if !repo.awaitMetadataWork(pageCtx, demand, time.Now().Add(time.Second)) {
		t.Fatal("page retry could not use both shares")
	}
}

// A page whose policy falls back to the canonical rows (2 MiB base, 2 MiB
// resident policy, 12 MiB team rows, a 4 MiB projection and the remembered
// policy) runs while bulk reads hold all their room: it uses the reserve
// queued writes are not holding. Once a write waits for room, pages keep to
// their own share again.
func TestMetadataWorkPagePolicyFallbackUsesIdleReserve(t *testing.T) {
	const limit = 256 << 20
	budget := newMetadataWorkBudget(limit)
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: budget}}
	reserve := budget.reserve()
	_, releaseRead, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-reserve)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseRead()
	pageCtx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	attempt, _ := withMetadataWorkDemand(pageCtx)
	var releases []func()
	for _, bytes := range []int{2 << 20, 2 << 20, 12 << 20, 4 << 20, 256 << 10} {
		_, release, err := repo.tryAdmitAdditionalMetadataWork(attempt, bytes)
		if err != nil {
			t.Fatalf("page policy fallback refused at %d bytes: %v", bytes, err)
		}
		releases = append(releases, release)
	}
	if budget.pages+budget.queued > reserve || budget.readRoom() != 0 {
		t.Fatalf("pages %d and queued %d past the reserve %d, read room %d", budget.pages, budget.queued, reserve, budget.readRoom())
	}
	for _, release := range releases {
		release()
	}
	budget.mu.Lock()
	budget.waiting = 1
	budget.mu.Unlock()
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(attempt, reserve/4+1); !MetadataWorkContended(err) {
		t.Fatalf("a page past its share while a write waits = %v, want contention", err)
	}
	budget.mu.Lock()
	budget.waiting = 0
	budget.mu.Unlock()
}

func TestMetadataWorkFullQueueRefusesOnlyFittingWorkAsContention(t *testing.T) {
	budget := newMetadataWorkBudget(10)
	budget.waiting = 128
	if _, _, err := budget.acquire(t.Context(), 1); !MetadataWorkContended(err) {
		t.Fatal("a full wait queue must refuse fitting work as contention")
	}
	if _, _, err := budget.acquire(t.Context(), 11); !errors.Is(err, ErrMetadataWorkBudget) || MetadataWorkContended(err) {
		t.Fatal("a full wait queue must preserve size refusals")
	}
}

func TestMetadataWorkDeadlineWhileWaitingIsContention(t *testing.T) {
	budget := newMetadataWorkBudget(10)
	_, release, err := budget.acquire(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := budget.acquire(ctx, 1); !errors.Is(err, context.DeadlineExceeded) || !MetadataWorkContended(err) {
		t.Fatal("the request deadline expired while fitting work waited for admission")
	}
	if _, _, err := budget.acquire(ctx, 1); !errors.Is(err, context.DeadlineExceeded) || MetadataWorkContended(err) {
		t.Fatal("a deadline before admission must keep the original error")
	}
}

func TestMetadataWorkMixedSnapshotRefusals(t *testing.T) {
	for _, first := range []bool{true, false} {
		d := &metadataWorkDemand{active: 2}
		if first {
			d.refuse(1)
		}
		d.refuseSnapshot(4, workHolder)
		if !first {
			d.refuse(1)
		}
		if d.need != 6 || d.readNeed != 3 {
			t.Fatalf("ordinary first=%v, peak=%d prefix=%d", first, d.need, d.readNeed)
		}
	}

	const limit = 256 << 20
	b := newMetadataWorkBudget(limit)
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: b}}
	d := &metadataWorkDemand{active: 2 << 20}
	d.refuseSnapshot(b.reserve()+1, workHolder)
	d.charge(-2 << 20)
	_, release, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-b.reserve()-2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if repo.awaitMetadataWork(t.Context(), d, time.Now().Add(25*time.Millisecond)) {
		t.Fatal("read prefix fits but the critical allocation exceeds total room")
	}
	release()
	if !repo.awaitMetadataWork(t.Context(), d, time.Now().Add(time.Second)) {
		t.Fatal("full capacity should admit both stages")
	}
}
