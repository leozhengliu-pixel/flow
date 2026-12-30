package store

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The search indexes are rebuilt once without stopwords, and once more to
// restore the rows that multi-row upserts dropped from them (see
// mysqlFullTextIndexTables). Versions in the data-migration range keep them
// apart from the schema list; they are applied by the index ensure stages,
// not runDataMigrations.
const (
	issueSearchStopwordsMigrationVersion    = 1004
	metadataSearchStopwordsMigrationVersion = 1005
	issueSearchRestoreMigrationVersion      = 1011
	metadataSearchRestoreMigrationVersion   = 1012
)

// fullTextIndexRebuild is a one-time rebuild of a full-text index, recorded in
// schema_migrations under version.
type fullTextIndexRebuild struct {
	version int
	name    string
}

// fullTextIndexRebuilds are the rebuilds every search index receives once.
func fullTextIndexRebuilds(table string, stopwords, restore int) []fullTextIndexRebuild {
	return []fullTextIndexRebuild{
		{stopwords, table + " full-text index without stopwords"},
		{restore, table + " full-text index rebuilt to restore rows dropped by multi-row upserts"},
	}
}

// mysqlFullTextIndexTables are the tables that hold an InnoDB FULLTEXT index.
// MySQL 8.4 drops the rows a multi-row INSERT ... ON DUPLICATE KEY UPDATE
// (VALUES or SELECT) changes from such an index, often all of them and the
// rows it inserts beside them: MATCH no longer finds them, while LIKE does.
// Rows it leaves unchanged stay. A single-row upsert, several of them in
// one transaction, and a multi-row UPDATE (CASE or JOIN) keep them. Row
// triggers are no escape: the metadata search triggers on
// workspace_metadata_records lose documents the same way when one statement
// changes the search text of several records (none does today; a workspace
// rename moves records whose documents already moved, so it changes none).
// Writers of these tables (syncIssueIndexRows, the issue and metadata index
// repairs) update existing rows in place there and insert only new ones.
var mysqlFullTextIndexTables = map[string]bool{"issue_search_documents": true, "metadata_search_documents": true}

// ensureMySQLNgramIndex creates a FULLTEXT ngram index without InnoDB's
// stopword list. The default list holds "a" and "i", and the ngram parser drops
// every bigram that contains a stopword, so with it most English words
// ("UAT", "data", "billing") have no indexed tokens and a phrase match finds
// nothing. InnoDB records the stopword setting of the session that creates
// the table's first FULLTEXT index and keeps it for later reads, so it is
// turned off only on that session.
//
// An index created by an earlier release still uses the stopwords, and on
// MySQL 8.4 may have lost rows to multi-row upserts; it is dropped and rebuilt
// once while any of rebuilds is unrecorded (one build covers them all; a new
// database builds once too), and every one is then recorded. The rebuild
// reads and tokenizes every row of the table, and InnoDB blocks writes to it
// while a FULLTEXT index is created; documents are not touched. The drop and
// the create must be separate statements: a combined ALTER keeps the old setting. Any
// later statement that rebuilds the table (ALTER ... FORCE, ADD COLUMN,
// OPTIMIZE TABLE) must run through this path too, or the stopwords return.
//
// optional tolerates a user without the INDEX privilege, for indexes whose
// search has a fallback.
func (s *SQLiteStore) ensureMySQLNgramIndex(ctx context.Context, table, index string, optional bool, rebuilds ...fullTextIndexRebuild) error {
	var pending []fullTextIndexRebuild
	for _, rebuild := range rebuilds {
		applied, err := s.migrationApplied(ctx, rebuild.version)
		if err != nil {
			return err
		}
		if !applied {
			pending = append(pending, rebuild)
		}
	}
	applied := len(pending) == 0
	conn, err := s.db.DB.Conn(ctx)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `SET SESSION innodb_ft_enable_stopword=OFF`); err != nil {
		_ = conn.Close()
		return fmt.Errorf("disable full-text stopwords: %w", err)
	}
	release := sync.OnceFunc(func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SET SESSION innodb_ft_enable_stopword=DEFAULT`)
		_ = conn.Close()
	})
	defer release()
	began := time.Now()
	if !applied {
		if _, err := conn.ExecContext(ctx, `DROP INDEX `+index+` ON `+table); err != nil && !isMissingIndex(err) {
			if isMySQLSearchPermissionError(err) {
				slog.Warn("full-text index not rebuilt: it may keep InnoDB stopwords or miss rows; grant INDEX on the table to rebuild it", "table", table, "error", err)
				return nil
			}
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE FULLTEXT INDEX `+index+` ON `+table+`(content) WITH PARSER ngram`); err != nil && !isDuplicateIndex(err) {
		if optional && isMySQLSearchPermissionError(err) {
			return nil
		}
		return err
	}
	if applied {
		return nil
	}
	if elapsed := time.Since(began); elapsed >= time.Second {
		slog.Info("rebuilt full-text index", "table", table, "ms", elapsed.Milliseconds())
	}
	// The pool may contain only this connection. Return it before recording the rebuilds.
	release()
	for _, rebuild := range pending {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`, rebuild.version, rebuild.name, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			// Another instance starting at the same time may have recorded it.
			if applied, checkErr := s.migrationApplied(ctx, rebuild.version); checkErr == nil && applied {
				continue
			}
			return err
		}
	}
	return nil
}

// InnoDB refuses a full-text phrase of more than 128 tokens with Error 191
// "Too many words in a FTS phrase or proximity search"; with the ngram parser
// a CJK run of n characters is n-1 tokens, so a 130-character title is
// already too long. A phrase here holds at most mysqlPhraseMaxRunes
// characters that are not spaces (an upper bound on its tokens for every
// ngram_token_size), and a longer text is searched as at most
// mysqlPhraseMaxParts such phrases that must all match.
const (
	mysqlPhraseMaxRunes = 64
	mysqlPhraseMaxParts = 16
)

// mysqlBooleanPhrase is the BOOLEAN MODE query that finds text: the quoted
// phrase when it fits, otherwise its first mysqlPhraseMaxParts distinct
// pieces, cut at spaces where it can and inside long words (a CJK run)
// where it must, each required (+"…" +"…"). Every row holding the whole text
// still matches; the pieces need not be adjacent.
func mysqlBooleanPhrase(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\"", " "))
	parts := mysqlPhraseParts(text)
	if len(parts) == 1 {
		return "\"" + parts[0] + "\""
	}
	quoted := make([]string, len(parts))
	for index, part := range parts {
		quoted[index] = "+\"" + part + "\""
	}
	return strings.Join(quoted, " ")
}

// mysqlTextMatch finds the rows of s whose content holds text. The ngram
// index has no entry for a character that stands alone between spaces or
// punctuation ("UTF-8", "don't"), and a phrase with one matches nothing. The
// index then finds the pieces around it, and LIKE checks the whole text.
func mysqlTextMatch(text string) (string, []any) {
	pieces, single := mysqlIndexedPieces(text)
	if !single {
		return mysqlMetadataTermMatch, []any{mysqlBooleanPhrase(text)}
	}
	const like = "LOWER(s.content) LIKE ? ESCAPE '!'"
	var phrases []string
	for _, piece := range pieces {
		for _, part := range mysqlPhraseParts(piece) {
			phrase := "+\"" + part + "\""
			if len(phrases) < mysqlPhraseMaxParts && !slices.Contains(phrases, phrase) {
				phrases = append(phrases, phrase)
			}
		}
	}
	if len(phrases) == 0 {
		return like, []any{issueTextPattern(text)}
	}
	return mysqlMetadataTermMatch + " AND " + like, []any{strings.Join(phrases, " "), issueTextPattern(text)}
}

// mysqlIndexedPieces returns the text between characters that stand alone,
// and whether there are any.
func mysqlIndexedPieces(text string) (pieces []string, single bool) {
	separates := func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || r < utf8.RuneSelf && unicode.IsSymbol(r)
	}
	runes, start := []rune(text), 0
	add := func(end int) {
		if piece := strings.TrimFunc(string(runes[start:end]), separates); piece != "" {
			pieces = append(pieces, strings.ReplaceAll(piece, "\"", " "))
		}
	}
	for i, r := range runes {
		if separates(r) || i > 0 && !separates(runes[i-1]) || i+1 < len(runes) && !separates(runes[i+1]) {
			continue
		}
		single = true
		add(i)
		start = i + 1
	}
	add(len(runes))
	return pieces, single
}

// mysqlPhraseParts splits text into distinct pieces of at most
// mysqlPhraseMaxRunes non-space characters (at most mysqlPhraseMaxParts of
// them); a text that fits is one piece, unchanged.
func mysqlPhraseParts(text string) []string {
	words := strings.Fields(text)
	total := 0
	for _, word := range words {
		total += utf8.RuneCountInString(word)
	}
	if total <= mysqlPhraseMaxRunes {
		return []string{text}
	}
	parts := []string{}
	var current []string
	size := 0
	flush := func() {
		if len(current) == 0 {
			return
		}
		part := strings.Join(current, " ")
		current, size = nil, 0
		if !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	for _, word := range words {
		runes := []rune(word)
		for len(runes) > 0 && len(parts) < mysqlPhraseMaxParts {
			room := mysqlPhraseMaxRunes - size
			if len(runes) <= room {
				current, size = append(current, string(runes)), size+len(runes)
				break
			}
			if size > 0 && len(runes) <= mysqlPhraseMaxRunes {
				// The word fits a piece of its own.
				flush()
				continue
			}
			// A word longer than a piece (a CJK run) fills this one.
			current = append(current, string(runes[:room]))
			runes = runes[room:]
			size = mysqlPhraseMaxRunes
			flush()
		}
		if len(parts) >= mysqlPhraseMaxParts {
			break
		}
	}
	if len(parts) < mysqlPhraseMaxParts {
		flush()
	}
	// A last piece of one character is shorter than an ngram token and
	// could match nothing; it is dropped (the pieces before it remain).
	if last := parts[len(parts)-1]; len(parts) > 1 && utf8.RuneCountInString(strings.ReplaceAll(last, " ", "")) < 2 {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func isMissingIndex(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "check that column/key exists") || strings.Contains(msg, "error 1091")
}
