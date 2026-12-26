package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// AI filter (the reference app "Filter with AI"): the Flow Agent model turns a sentence
// into filter-bar filters. The client sends the vocabulary it can filter by
// (field -> options) so the model can only pick ids that exist; anything else
// in the reply is dropped. Without a configured Agent the endpoint answers 503,
// and where the workspace AI policy (HIPAA mode, the AI switch, guests) does
// not allow AI it answers 403; the client then uses its rule-based parser.

type aiFilterOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type aiFilterInput struct {
	Query      string                      `json:"query"`
	ViewerName string                      `json:"viewerName,omitempty"`
	Today      string                      `json:"today,omitempty"`
	Fields     map[string][]aiFilterOption `json:"fields"`
}

type aiFilterResult struct {
	Field  string         `json:"field"`
	Option aiFilterOption `json:"option"`
}

const aiFilterSystemPrompt = `You convert a request about issues into filters for an issue tracker.
Reply with one JSON object and nothing else:
{"filters":[{"field":"<field>","ids":["<option id>"]}],"text":"<remaining keywords to search in titles, or empty>"}
Rules:
- Use only the fields and option ids listed in the vocabulary. Never invent ids.
- "me", "my", "mine" refer to the current user.
- Put words that name no listed option (topics, feature names) in "text"; leave it empty when everything was matched.
- Omit a field when the request does not mention it.`

func (s *server) aiIssueFilter(w http.ResponseWriter, r *http.Request) {
	var input aiFilterInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Query = strings.TrimSpace(input.Query)
	if input.Query == "" || len([]rune(input.Query)) > 500 {
		writeError(w, http.StatusBadRequest, "query must be 1-500 characters")
		return
	}
	// The vocabulary carries member names, labels, projects and cycles: the
	// workspace AI policy decides before anything reaches the model (the
	// workspace middleware refuses the route too, as it refuses /api/agent).
	if err := s.requestAIPolicy(r); err != nil {
		if !writeStoreReadUnavailable(w, err) {
			writeAIPolicyRefusal(w)
		}
		return
	}
	if !s.agent.Enabled {
		writeError(w, http.StatusServiceUnavailable, "AI filter is not configured")
		return
	}
	fields := make([]string, 0, len(input.Fields))
	for field := range input.Fields {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	if len(fields) > 24 {
		fields = fields[:24]
	}
	viewer := authUser(r)
	known := map[string]map[string]string{}
	var vocabulary strings.Builder
	for _, field := range fields {
		options := input.Fields[field]
		if len(options) > 300 {
			options = options[:300]
		}
		known[field] = map[string]string{}
		parts := []string{}
		for _, option := range options {
			label := option.Label
			if runes := []rune(label); len(runes) > 120 {
				label = string(runes[:120])
			}
			if option.ID == "" && field != "assignee" && field != "project" && field != "cycle" {
				continue
			}
			known[field][option.ID] = label
			shown := label
			if viewer.ID != "" && option.ID == viewer.ID && !strings.HasSuffix(label, "(me)") {
				// "me", "my", "分配给我" resolve to the signed-in person even when the page did not mark them.
				shown += " (me)"
			}
			parts = append(parts, fmt.Sprintf("%q=%s", option.ID, strings.ReplaceAll(shown, "\n", " ")))
		}
		fmt.Fprintf(&vocabulary, "%s: %s\n", field, strings.Join(parts, "; "))
	}
	prompt := fmt.Sprintf("Current user: %s\nToday: %s\nVocabulary (field: \"id\"=label):\n%s\nRequest: %s", firstNonEmpty(input.ViewerName, viewer.DisplayName, viewer.Name, "unknown"), firstNonEmpty(input.Today, time.Now().UTC().Format("2006-01-02")), vocabulary.String(), input.Query)
	// Slower reasoning models routinely need more than 20s; follow the configured Agent timeout up to 60s.
	timeout := 20 * time.Second
	if s.agent.Timeout > timeout {
		timeout = min(s.agent.Timeout, 60*time.Second)
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	turn, err := s.requestAgentTurnWithoutTools(ctx, []agentProviderMessage{{Role: "system", Content: aiFilterSystemPrompt}, {Role: "user", Content: prompt}})
	if err != nil {
		writeErrorFor(w, r, http.StatusBadGateway, err)
		return
	}
	results, err := parseAIFilterReply(turn.Text, known)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"filters": results})
}

// parseAIFilterReply keeps only field/id pairs present in the vocabulary.
func parseAIFilterReply(text string, known map[string]map[string]string) ([]aiFilterResult, error) {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("AI filter reply was not JSON")
	}
	var reply struct {
		Filters []struct {
			Field string   `json:"field"`
			IDs   []string `json:"ids"`
		} `json:"filters"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &reply); err != nil {
		return nil, fmt.Errorf("AI filter reply was not valid JSON")
	}
	results := []aiFilterResult{}
	seen := map[string]bool{}
	for _, filter := range reply.Filters {
		options, ok := known[filter.Field]
		if !ok {
			continue
		}
		for _, id := range filter.IDs {
			label, ok := options[id]
			if !ok || seen[filter.Field+"\x00"+id] {
				continue
			}
			seen[filter.Field+"\x00"+id] = true
			results = append(results, aiFilterResult{Field: filter.Field, Option: aiFilterOption{ID: id, Label: label}})
		}
	}
	if keywords := strings.TrimSpace(reply.Text); keywords != "" && len([]rune(keywords)) <= 200 {
		results = append(results, aiFilterResult{Field: "content", Option: aiFilterOption{ID: "query:" + keywords, Label: keywords}})
	}
	return results, nil
}
