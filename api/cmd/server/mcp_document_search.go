package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Document search for the agent and MCP clients: the full-text index picks the
// candidate documents, the caller's own document list decides access, and the
// ranking and snippets come from the candidates alone, so no tool call scans
// every document body.

// documentSearchCandidates caps the index hits read per query.
const documentSearchCandidates = 500

// documentSearchStopPhrases are question words that separate keywords in
// unspaced Chinese queries ("UAT的准出标准是什么" → "UAT", "准出标准").
var documentSearchStopPhrases = []string{"是什么", "什么", "有哪些", "哪些", "怎么样", "怎么", "如何", "是否", "为什么", "吗", "呢", "的"}

// documentSearchTerms splits a query into keywords: on spaces and punctuation,
// at Chinese/Japanese/Korean and Latin boundaries, and at question words. Single
// characters are dropped when longer keywords remain.
func documentSearchTerms(query string) []string {
	for _, phrase := range documentSearchStopPhrases {
		query = strings.ReplaceAll(query, phrase, " ")
	}
	terms := []string{}
	var current []rune
	currentCJK := false
	flush := func() {
		term := strings.Trim(string(current), "-_./#+")
		current = current[:0]
		if term != "" && !slices.ContainsFunc(terms, func(other string) bool { return strings.EqualFold(other, term) }) {
			terms = append(terms, term)
		}
	}
	for _, r := range query {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && !strings.ContainsRune("-_./#+", r) {
			flush()
			continue
		}
		cjk := documentSearchCJK(r)
		if len(current) > 0 && cjk != currentCJK {
			flush()
		}
		current, currentCJK = append(current, r), cjk
	}
	flush()
	if slices.ContainsFunc(terms, func(term string) bool { return utf8.RuneCountInString(term) > 1 }) {
		terms = slices.DeleteFunc(terms, func(term string) bool { return utf8.RuneCountInString(term) < 2 })
	}
	return terms[:min(len(terms), 8)]
}

func documentSearchCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

type documentMatch struct {
	document domain.Document
	score    int
	terms    []string
	all      bool
	snippet  string
	section  string
}

// rankDocumentMatches returns the candidates whose title or body contain the
// query's keywords, best first: documents with every keyword (or, when
// anyFallback is set and none has them all, any keyword), then title hits,
// then how often the keywords occur. Only documents in candidates are returned,
// so the caller's access rules apply unchanged.
func (s *server) rankDocumentMatches(ctx context.Context, workspace string, candidates []domain.Document, query string, anyFallback bool) ([]documentMatch, error) {
	terms := documentSearchTerms(query)
	if len(terms) == 0 {
		return []documentMatch{}, nil
	}
	byID := make(map[string]domain.Document, len(candidates))
	for _, document := range candidates {
		byID[document.ID] = document
	}
	return s.rankDocumentTerms(ctx, workspace, byID, terms, anyFallback)
}

func (s *server) rankDocumentTerms(ctx context.Context, workspace string, byID map[string]domain.Document, terms []string, anyFallback bool) ([]documentMatch, error) {
	matches := []documentMatch{}
	for _, matchAll := range []bool{true, false} {
		if !matchAll && (!anyFallback || len(terms) == 1) {
			break
		}
		ids, err := s.store.SearchDocumentIDs(ctx, workspace, terms, matchAll, documentSearchCandidates)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			document, ok := byID[id]
			if !ok {
				continue
			}
			if match := scoreDocumentMatch(document, terms); len(match.terms) > 0 {
				matches = append(matches, match)
			}
		}
		if len(matches) > 0 {
			break
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].document.UpdatedAt.After(matches[j].document.UpdatedAt)
	})
	return matches, nil
}

// scoreDocumentMatch weighs matched keywords above title hits above
// occurrences, and finds the first body line with a keyword for the snippet.
func scoreDocumentMatch(document domain.Document, terms []string) documentMatch {
	match := documentMatch{document: document}
	title, content := strings.ToLower(document.Title), strings.ToLower(document.Content)
	titleHits, occurrences := 0, 0
	folded := make([]string, 0, len(terms))
	for _, term := range terms {
		key := strings.ToLower(term)
		inTitle, count := strings.Contains(title, key), countDocumentTerm(content, key)
		if !inTitle && count == 0 {
			continue
		}
		match.terms, folded = append(match.terms, term), append(folded, key)
		if inTitle {
			titleHits++
		}
		occurrences += count
	}
	match.all = len(match.terms) == len(terms)
	match.score = len(match.terms)*1000 + titleHits*200 + occurrences
	if phrase := strings.ToLower(strings.Join(terms, " ")); len(terms) > 1 && (strings.Contains(title, phrase) || strings.Contains(content, phrase)) {
		match.score += 100
	}
	if len(folded) > 0 {
		match.snippet, match.section = documentSnippet(document.Content, content, folded)
	}
	return match
}

func countDocumentTerm(content, term string) int {
	if term == "" {
		return min(20, strings.Count(content, term))
	}
	for count := 0; count < 20; count++ {
		at := strings.Index(content, term)
		if at < 0 {
			return count
		}
		content = content[at+len(term):]
	}
	return 20
}

// documentSnippet returns about 240 characters from the first match on the
// first body line with the most keywords, and the heading of its section.
func documentSnippet(content, lowerContent string, folded []string) (string, string) {
	bestCount := 0
	var bestLine, bestLower, bestTail, section, bestSection string
	original := content
	for lower := range strings.SplitSeq(lowerContent, "\n") {
		line, tail, _ := strings.Cut(original, "\n")
		original = tail
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			section = strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		}
		count := 0
		for _, term := range folded {
			if strings.Contains(lower, term) {
				count++
			}
		}
		if count > bestCount {
			bestCount, bestLine, bestLower, bestTail, bestSection = count, line, lower, tail, section
			if count == len(folded) {
				break
			}
		}
	}
	if bestCount == 0 {
		return documentSnippetPreview(false, content, ""), ""
	}
	at := len(bestLower)
	for _, term := range folded {
		if position := strings.Index(bestLower, term); position >= 0 {
			at = min(at, position)
		}
	}
	// Case folding can change byte widths, but preserves rune offsets.
	skip := max(0, utf8.RuneCountInString(bestLower[:at])-60)
	for range skip {
		_, width := utf8.DecodeRuneInString(bestLine)
		bestLine = bestLine[width:]
	}
	tail := bestTail
	for range 5 {
		_, next, more := strings.Cut(tail, "\n")
		if !more {
			tail = ""
			break
		}
		tail = next
	}
	return documentSnippetPreview(skip > 0, bestLine, bestTail[:len(bestTail)-len(tail)]), bestSection
}

func documentSnippetPreview(leading bool, line, tail string) string {
	runes := make([]rune, 0, 242)
	space := false
	for _, text := range []string{line, " ", tail} {
		for _, char := range text {
			if unicode.IsSpace(char) {
				space = len(runes) > 0
				continue
			}
			if space {
				runes = append(runes, ' ')
				space = false
			}
			runes = append(runes, char)
			if len(runes) > 240 {
				break
			}
		}
		if len(runes) > 240 {
			break
		}
	}
	snippet := string(runes[:min(len(runes), 240)])
	if leading {
		snippet = "…" + snippet
	}
	if len(runes) > 240 {
		snippet += "…"
	}
	return snippet
}

func mcpDocumentURL(workspace, slug string, args map[string]any) string {
	path := "/" + url.PathEscape(workspace) + "/document/" + url.PathEscape(slug)
	if base := strings.TrimRight(stringArg(args, "__flowBaseURL"), "/"); base != "" {
		return base + path
	}
	return path
}

// searchMCPDocuments answers search_documents: several keyword sets, merged
// like search_issues, each hit with where it lives and a snippet to quote.
func (s *server) searchMCPDocuments(ctx context.Context, data domain.Bootstrap, args map[string]any) (any, error) {
	queries := stringsArg(args, "queries")
	if len(queries) == 0 || len(queries) > 5 {
		return nil, fmt.Errorf("provide 1 to 5 queries")
	}
	var team *domain.Team
	if value := stringArg(args, "team"); value != "" {
		found, err := mcpFindTeam(data, value)
		if err != nil {
			return nil, err
		}
		team = &found
	}
	var project *domain.Project
	if value := stringArg(args, "project"); value != "" {
		found, err := mcpFindProject(data, value)
		if err != nil {
			return nil, err
		}
		project = &found
	}
	includeArchived := boolArg(args, "includeArchived")
	byID := make(map[string]domain.Document, len(data.Documents))
	for _, item := range data.Documents {
		if !includeArchived && item.ArchivedAt != nil || team != nil && !slices.Contains(item.TeamIDs, team.ID) || project != nil && !slices.Contains(item.ProjectIDs, project.ID) {
			continue
		}
		byID[item.ID] = item
	}
	limit := min(max(intArg(args, "limit", 10), 1), 25)
	type hit struct {
		best    documentMatch
		score   int
		terms   []string
		queries []string
	}
	hits := map[string]*hit{}
	for _, query := range queries {
		terms := documentSearchTerms(query)
		if len(terms) == 0 {
			continue
		}
		matches, err := s.rankDocumentTerms(ctx, data.Workspace.URLKey, byID, terms, true)
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			current := hits[match.document.ID]
			if current == nil {
				current = &hit{best: match}
				hits[match.document.ID] = current
			}
			if match.score > current.best.score {
				current.best = match
			}
			if !slices.Contains(current.queries, query) {
				current.queries = append(current.queries, query)
				current.score += match.score
			}
			for _, term := range match.terms {
				if !slices.Contains(current.terms, term) {
					current.terms = append(current.terms, term)
				}
			}
		}
	}
	ranked := make([]*hit, 0, len(hits))
	for _, item := range hits {
		ranked = append(ranked, item)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].best.document.UpdatedAt.After(ranked[j].best.document.UpdatedAt)
	})
	projects := map[string]domain.Project{}
	for _, item := range data.Projects {
		projects[item.ID] = item
	}
	teams := map[string]domain.Team{}
	for _, item := range data.Teams {
		teams[item.ID] = item
	}
	items := []map[string]any{}
	for _, item := range ranked[:min(limit, len(ranked))] {
		document := item.best.document
		result := map[string]any{"id": document.ID, "slugId": document.SlugID, "title": document.Title, "url": mcpDocumentURL(data.Workspace.URLKey, document.SlugID, args), "snippet": item.best.snippet, "matchedTerms": item.terms, "allTermsMatched": item.best.all, "matchedQueries": item.queries, "score": item.score, "updatedAt": document.UpdatedAt, "updatedBy": document.UpdatedBy}
		if item.best.section != "" {
			result["section"] = item.best.section
		}
		for _, id := range document.ProjectIDs {
			if parent, ok := projects[id]; ok {
				result["project"] = map[string]any{"id": parent.ID, "name": parent.Name, "slugId": parent.SlugID}
				break
			}
		}
		for _, id := range document.TeamIDs {
			if parent, ok := teams[id]; ok {
				result["team"] = map[string]any{"id": parent.ID, "key": parent.Key, "name": parent.Name}
				break
			}
		}
		if document.ArchivedAt != nil {
			result["archivedAt"] = document.ArchivedAt
		}
		items = append(items, result)
	}
	return map[string]any{"queries": queries, "items": items, "total": len(ranked)}, nil
}
