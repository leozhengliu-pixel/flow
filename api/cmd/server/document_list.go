package main

import (
	"bufio"
	"errors"
	"io"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func pinnedDocumentList(r *http.Request) bool {
	_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	return pinned && r.URL.Path == "/api/documents"
}

func (s *server) serveBoundedDocumentDirectoryList(w http.ResponseWriter, r *http.Request) {
	_, _ = takePagedMetadata(r, workspaceKey(r), authUser(r).ID)
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	// The authorization's directory read, when it opened one, is this
	// response's read (document_read_authority.go).
	read := takeDocumentDirectoryRead(r, workspaceKey(r), userID)
	var err error
	for attempt := 0; read == nil && attempt < 3; attempt++ {
		read, err = s.store.BeginDocumentDirectoryRead(r.Context(), workspaceKey(r), userID, documentRecordCredential(r))
		if !errors.Is(err, store.ErrResourceAccessChanged) || !errors.Is(err, store.ErrAuthForbidden) {
			break
		}
		read = nil
	}
	if err != nil {
		// The literal development accessor returns an empty list when its
		// installed workspace is absent.
		if s.authDisabled && errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrResourceAccessChanged) {
			writeJSON(w, http.StatusOK, []domain.Document{})
			return
		}
		documentDirectoryError(w, r, err)
		return
	}
	defer read.Close()
	policy := read.Data
	policy.Documents = nil
	filterBootstrapForAPIKey(&policy, r)
	query := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("q")))
	teamID := strings.TrimSpace(r.URL.Query().Get("teamId"))
	archived := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("archived")))
	entries := slices.DeleteFunc(read.Entries, func(entry store.DocumentDirectoryEntry) bool {
		view := policy
		view.Documents = []domain.Document{entry.Document}
		filterBootstrapForAPIKey(&view, r)
		if len(view.Documents) == 0 {
			return true
		}
		document := view.Documents[0]
		return !documentVisibleToViewer(s, policy, document) || teamID != "" && !slices.Contains(document.TeamIDs, teamID) || archived != "all" && (archived == "true") != (document.ArchivedAt != nil)
	})
	slices.SortStableFunc(entries, func(a, b store.DocumentDirectoryEntry) int {
		return b.Document.UpdatedAt.Compare(a.Document.UpdatedAt)
	})
	release, err := legacyStreamLease(r.Context(), 256<<10)
	if err != nil {
		documentDirectoryError(w, r, err)
		return
	}
	defer release()
	file, _ := newLegacySpool()
	defer removeLegacySpool(file)
	spool := &legacyResponseSpool{ResponseWriter: w, ctx: r.Context(), file: file}
	var dst io.Writer = spool
	var pending *resourceConnectionSpool
	if pinnedDocumentList(r) {
		// Disk exhaustion must not publish even a prefix before reauthorization.
		pending = &resourceConnectionSpool{file: file, reserve: func(size uint64) error { return read.Reserve(r.Context(), size) }}
		dst = pending
	} else {
		spool.Header().Set("Content-Type", "application/json; charset=utf-8")
		spool.WriteHeader(http.StatusOK)
	}
	buffer := bufio.NewWriterSize(dst, 32<<10)
	ctx := hydratedSigningContext(r.Context(), spool)
	err = func() error {
		if err := buffer.WriteByte('['); err != nil {
			return err
		}
		first := true
		for _, entry := range entries {
			matched, err := read.MatchSearch(r.Context(), entry.Ordinal, query)
			if err != nil {
				return err
			}
			if !matched {
				continue
			}
			if err := func() error {
				// A spooled response is published only after read.Validate
				// below, so its items skip the per-item authority check. A
				// response streamed straight to the client keeps it.
				load := read.LoadPageItem
				if spool.passthrough {
					load = read.Load
				}
				value, err := load(r.Context(), entry.Ordinal)
				if err != nil {
					return err
				}
				defer value.Close()
				if value.RevisionError != nil {
					log.Printf("load document versions document=%s: %v", value.Document.ID, value.RevisionError)
				}
				view := policy
				view.Documents = []domain.Document{value.Document}
				filterBootstrapForAPIKey(&view, r)
				if len(view.Documents) == 0 {
					return nil
				}
				value.Document = view.Documents[0]
				if !first {
					if err := buffer.WriteByte(','); err != nil {
						return err
					}
				}
				first = false
				if err := encodeHydratedJSON(ctx, buffer, reflect.ValueOf(value.Document), 0); err != nil {
					return err
				}
				if documentListEncodedHook != nil {
					documentListEncodedHook()
				}
				return nil
			}(); err != nil {
				return err
			}
		}
		if pending == nil {
			if err := s.validateReadCredential(r); err != nil {
				return err
			}
		}
		if err := read.Validate(r.Context()); err != nil {
			return err
		}
		if _, err := buffer.WriteString("]\n"); err != nil {
			return err
		}
		return buffer.Flush()
	}()
	if pending != nil {
		if err != nil {
			documentDirectoryError(w, r, err)
			return
		}
		s.writePinnedDocumentSpool(w, r, pending, read.Close, release)
		return
	}
	read.Close()
	releaseHydratedProducer(r.Context())
	if err != nil || spool.err != nil || r.Context().Err() != nil {
		if err != nil && !spool.passthrough && r.Context().Err() == nil {
			documentDirectoryError(w, r, err)
			return
		}
		panic(http.ErrAbortHandler)
	}
	if !spool.passthrough && file != nil {
		if err := sendLegacySpool(r.Context(), w, spool.status, file); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

// The plain array and connection both finish encoding before the live
// credential and epoch check. An epoch retry must be able to spend the
// first attempt's transport, spool and metadata allowances.
func (s *server) writePinnedDocumentSpool(w http.ResponseWriter, r *http.Request, spool *resourceConnectionSpool, closeRead, release func()) {
	if len(spool.overflow) == 0 {
		closeRead()
	}
	if !s.validateIssueRead(w, r, func() {
		spool.overflow = nil
		removeLegacySpool(spool.file)
		closeRead()
		release()
	}) {
		return
	}
	spool.send(w, r)
}

func documentDirectoryError(w http.ResponseWriter, r *http.Request, err error) {
	if authorizationDenied(err) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	if authorizationRetryAfter(err) > 0 && writeAuthorizationReadFailure(w, r, err) {
		return
	}
	writeError(w, http.StatusServiceUnavailable, "Workspace snapshot is busy; retry later")
}
