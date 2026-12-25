package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Simulate the visibility of two READ COMMITTED statements, even on SQLite.
// A change on the same transaction becomes visible to its next read. Neither
// root is truncated. Only combining the old size and the new image is wrong.
func TestProjectScopedSummaryRecipientRootChange(t *testing.T) {
	f, s, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var viewer map[string]json.RawMessage
	if err := json.Unmarshal(root["viewer"], &viewer); err != nil {
		t.Fatal(err)
	}
	image := func(n int) []byte {
		for _, key := range []string{"name", "displayName"} {
			viewer[key] = json.RawMessage(`"` + strings.Repeat("m", n) + `"`)
		}
		u, err := json.Marshal(viewer)
		if err != nil {
			t.Fatal(err)
		}
		root["viewer"] = u
		b, err := json.Marshal(root)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	short, long := image(7), image(8)
	if !json.Valid(short) || !json.Valid(long) || len(long) != len(short)+2 {
		t.Fatal("invalid fixture")
	}
	padded := append(bytes.Repeat([]byte(" "), metadataRecordChunkBytes), short...)
	large := append(bytes.Repeat([]byte(" "), 9*metadataRecordChunkBytes), short...)
	sameSize := bytes.Replace(padded, []byte("mmmmmmm"), []byte("nnnnnnn"), 1)
	if bytes.Equal(sameSize, padded) {
		t.Fatal("missing viewer")
	}
	for _, tc := range []struct {
		name          string
		before, after []byte
	}{{"shrink", long, short}, {"grow", short, long}, {"stable", short, short}, {"pages", padded, padded}, {"page-change", padded, short}, {"large", large, large}, {"same-size-peer", padded, sameSize}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "same-size-peer" && s.dialect == "sqlite" {
				t.Skip("a second connection must commit between pages")
			}
			tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			write := func(b []byte) {
				if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", b, ws); err != nil {
					t.Fatal(err)
				}
			}
			// The network databases can expose an actual peer commit while
			// the reader stays open. SQLite serializes the two writers.
			if s.dialect != "sqlite" {
				write = func(b []byte) {
					peer, err := s.db.BeginTx(ctx, s.recordTxOptions())
					if err != nil {
						t.Fatal(err)
					}
					defer peer.Rollback()
					if _, err := peer.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", b, ws); err != nil {
						t.Fatal(err)
					}
					if err := peer.Commit(); err != nil {
						t.Fatal(err)
					}
				}
			}
			write(tc.before)
			stamp, err := readMetadataStamp(ctx, tx, ws)
			if err != nil {
				t.Fatal(err)
			}
			source, err := s.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: s, source: source}
			defer owner.Close()
			a := newSmallRecordAttempt(s, tx, owner, ws, stamp, source)
			want, err := a.receiverDecision(ctx, true)
			if err != nil {
				t.Fatal("control", err)
			}
			var observed, changed bool
			pages := 0
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if observed && !changed && tc.name != "pages" && tc.name != "large" {
					changed = true
					write(tc.after)
				}
				if strings.Contains(q, " FROM workspace_states WHERE ") && strings.Contains(q, "LENGTH(") {
					observed = true
					pages++
				}
			})
			got, err := a.receiverDecision(probe, true)
			if !observed || (!changed && tc.name != "pages" && tc.name != "large") {
				t.Fatalf("missed root read and interleaving: %v %v, err=%v", observed, changed, err)
			}
			if used := s.metadataResidency.work.used; used != 0 {
				t.Fatalf("receiver work still reserved: %d", used)
			}
			if tc.name == "page-change" || tc.name == "same-size-peer" {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("mixed pages accepted or wrong error: %v", err)
				}
				return
			}
			width := metadataRecordChunkBytes
			if len(tc.before) > metadataReadWindowMinRow {
				width = metadataReadWindowWidth(int64(len(tc.before)))
			}
			if pages != 1+(max(0, len(tc.before)-metadataRecordChunkBytes)+width-1)/width {
				t.Fatalf("root query count=%d", pages)
			}
			if err != nil || got != want {
				t.Fatalf("root size %d -> %d, recipients=%t want=%t, err=%v", len(tc.before), len(tc.after), got, want, err)
			}
		})
	}
}

// The recipient body must still match its staged length. Without a
// committed revision change a short read must remain visible to the caller.
func TestProjectScopedSummaryRecipientRowChange(t *testing.T) {
	f, s, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	hook := domain.Webhook{ID: "recipient", URL: "https://example.test/receiver", Enabled: true}
	if err := f.MutateWorkspace(WithColdWork(ctx, "recipient fixture"), ws, "webhook.updated", hook.ID, nil, func(b *domain.Bootstrap) error {
		b.Webhooks = []domain.Webhook{hook}
		b.Loops = nil
		b.IntegrationConnections = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: s, source: source}
	defer owner.Close()
	a := newSmallRecordAttempt(s, tx, owner, ws, stamp, source)
	if ok, err := a.receiverDecision(ctx, true); err != nil || !ok {
		t.Fatalf("control recipients=%v err=%v", ok, err)
	}
	changed := false
	probe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if changed || !strings.Contains(q, "FROM workspace_metadata_records WHERE") || !strings.Contains(q, "AND record_key IN (") || len(args) < 3 || args[2] != "webhooks" {
			return
		}
		changed = true
		hook.Enabled = false
		hook.URL += "/longer"
		if s.dialect == "sqlite" {
			journalScalePut(t, tx, ws, "webhooks", hook.ID, hook)
			return
		}
		peer := beginFenceTx(t, s)
		journalScalePut(t, peer, ws, "webhooks", hook.ID, hook)
		if err := peer.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	_, err = a.receiverDecision(probe, true)
	if !changed {
		t.Fatal("missed receiver row interleaving")
	}
	want := ErrConcurrentWrite
	if s.dialect == "sqlite" {
		want = io.ErrUnexpectedEOF
	}
	if !errors.Is(err, want) {
		t.Fatalf("row change err=%v, want %v", err, want)
	}
	if ok, err := a.receiverDecision(ctx, true); err != nil || ok {
		t.Fatalf("new recipients=%v err=%v", ok, err)
	}
}

func TestReceiverRecoveryBetweenChunks(t *testing.T) {
	f, s, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	hook := domain.Webhook{ID: "chunked", Name: strings.Repeat("a", MetadataRecordPageMaxBytes+1024), URL: "https://example.test/receiver", Enabled: true}
	if err := f.MutateWorkspace(WithColdWork(ctx, "recipient fixture"), ws, "webhook.updated", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks = []domain.Webhook{hook}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"grow", "delete", "invalid type"} {
		t.Run(change, func(t *testing.T) {
			seed := beginFenceTx(t, s)
			if change == "invalid type" {
				journalScalePut(t, seed, ws, "webhooks", hook.ID, map[string]any{"id": hook.ID, "enabled": "invalid", "name": hook.Name})
			} else {
				journalScalePut(t, seed, ws, "webhooks", hook.ID, hook)
			}
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			stamp, err := readMetadataStamp(ctx, tx, ws)
			if err != nil {
				t.Fatal(err)
			}
			attempt := newSmallRecordAttempt(s, tx, nil, ws, stamp, nil)
			chunks := 0
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if !strings.HasPrefix(q, "SELECT SUBSTR(") || !strings.Contains(q, "FROM workspace_metadata_records WHERE") || !strings.Contains(q, "AND record_key=?") {
					return
				}
				chunks++
				if chunks != 2 || change == "invalid type" {
					return
				}
				peer := tx
				if s.dialect != "sqlite" {
					peer = beginFenceTx(t, s)
				}
				if change == "grow" {
					larger := hook
					larger.Name += "more"
					journalScalePut(t, peer, ws, "webhooks", hook.ID, larger)
				} else if _, err := peer.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks' AND record_key=?", ws, hook.ID); err != nil {
					t.Fatal(err)
				}
				if peer != tx {
					if err := peer.Commit(); err != nil {
						t.Fatal(err)
					}
				} else {
					// SQLite has one writer. Make the revision visible with the new row.
					if _, err := tx.ExecContext(ctx, "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?", ws, cacheKindMetadata); err != nil {
						t.Fatal(err)
					}
				}
			})
			_, err = attempt.receiverDecision(probe, true)
			if chunks < 2 {
				t.Fatalf("only %d chunks: %v", chunks, err)
			}
			if change == "invalid type" {
				var invalid *json.UnmarshalTypeError
				if !errors.As(err, &invalid) || errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("stable invalid row: %v", err)
				}
			} else if !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("changed row: %v", err)
			}
		})
	}
}
