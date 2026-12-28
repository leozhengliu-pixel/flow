package main

import (
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Queueing sees compact jobs without rows. Keep only counts by column for
// recent immutable uploads. A miss (including on another server) costs no read.
type importSizeCache struct {
	recent [32]atomic.Pointer[importSize]
	next   atomic.Uint32
}

type importSize struct {
	id      string
	columns map[string]importColumn
}

type importColumn struct {
	titles, titleBytes, descriptionBytes int
}

func (c *importSizeCache) remember(job domain.ImportJob, searchChars int) {
	if len(job.Headers) > 128 {
		return
	}
	columns := make(map[string]importColumn, len(job.Headers))
	for _, header := range job.Headers {
		if _, duplicate := columns[header]; duplicate || header == "" || len(header) > 256 || !utf8.ValidString(header) || strings.ContainsRune(header, 0) {
			return
		}
		var column importColumn
		for _, row := range job.Rows {
			value := row[header]
			if !utf8.ValidString(value) {
				return
			}
			// Discount a possible spreadsheet quote. Escaping can only add bytes.
			title := strings.TrimSpace(value)
			if title != "" && utf8.RuneCountInString(title) <= domain.IssueTitleMaxLength {
				column.titles++
				column.titleBytes += len(strings.TrimPrefix(title, "'"))
			}
			n := len(strings.TrimPrefix(value, "'"))
			// Each indexed character takes at least one byte, including the
			// identifier and title that precede the description.
			indexed := n
			if searchChars > 0 {
				indexed = min(n, searchChars)
			}
			column.descriptionBytes += n + indexed
		}
		columns[strings.Clone(header)] = column
	}
	slot := c.next.Add(1) % uint32(len(c.recent))
	c.recent[slot].Store(&importSize{job.ID, columns})
}

func (c *importSizeCache) exceeds(job domain.ImportJob, input importCommitInput, limit int) bool {
	m := input.Mapping
	if limit <= 0 || job.RowsTotal <= 0 || job.UserID == "" || m["sourceId"] != "" || m["parentId"] != "" {
		return false
	}
	for i := range c.recent {
		size := c.recent[i].Load()
		if size == nil || size.id != job.ID {
			continue
		}
		title := size.columns[m["title"]]
		if title.titles != job.RowsTotal {
			return false
		}
		// The title appears in the detail, list and scalar column.
		minimum := store.MinimumImportIssueBytes(input.TeamID, job.UserID, job.ID)
		return job.RowsTotal*minimum+3*title.titleBytes+size.columns[m["description"]].descriptionBytes > limit
	}
	return false
}
