package store

import (
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

// Only the result of each filter matters for this locked issue. A rule
// outside its team can still retire a previous agreement by ID.
type priorityRule struct {
	id                                 string
	matches, removes, business, paused bool
	minutes                            int
}

func priorityRuleFor(rule domain.SLARule, issue domain.Issue, existing []string) (priorityRule, bool) {
	key := priorityRule{id: rule.ID, matches: rule.Matches(issue)}
	if !key.matches {
		return key, slices.Contains(existing, rule.ID)
	}
	key.removes = rule.Removes()
	if !key.removes {
		key.business = rule.BusinessHours
		key.minutes = rule.TargetMinutes
		key.paused = slices.Contains(rule.PauseStatuses, issue.State.ID) || slices.Contains(rule.PauseStatuses, issue.State.Type)
	}
	return key, true
}

func samePriorityAgreement(a, b domain.IssueSLA) bool {
	return a.ID == b.ID && a.IssueID == b.IssueID && a.RuleID == b.RuleID &&
		a.Status == b.Status && a.DueAt.Equal(b.DueAt) && a.PausedMinutes == b.PausedMinutes &&
		a.RemainingMinutes == b.RemainingMinutes && equalTimePointer(a.PausedAt, b.PausedAt) &&
		equalTimePointer(a.CompletedAt, b.CompletedAt) && equalTimePointer(a.BreachedAt, b.BreachedAt)
}

// Compare the two ordered subsequences without keeping the SQL bodies.
// A missing tail on either side is a change too.
type prioritySLACheck struct {
	existing   []string
	agreements []domain.IssueSLA
	rules      []priorityRule
	business   bool
}

func (c *prioritySLACheck) retain(data *domain.Bootstrap, issue domain.Issue) error {
	for _, row := range data.IssueSLAs {
		if row.IssueID != issue.ID {
			continue
		}
		if len(c.existing) == recordFenceBatch || !issueKeyUsable(RecordKey{"slaRules", row.RuleID}) || !issueKeyUsable(RecordKey{"issueSlas", row.ID}) {
			return errMutationCopyStale
		}
		c.existing = append(c.existing, row.RuleID)
		c.agreements = append(c.agreements, row)
	}
	for _, rule := range data.SLARules {
		if key, ok := priorityRuleFor(rule, issue, c.existing); ok {
			if len(c.rules)+len(c.agreements) >= recordFenceBatch {
				return errMutationCopyStale
			}
			c.rules = append(c.rules, key)
			c.business = c.business || key.business
		}
	}
	return nil
}

func (c *prioritySLACheck) agreementKeys() []string {
	keys := make([]string, len(c.agreements))
	for i, agreement := range c.agreements {
		keys[i] = agreement.ID
	}
	return keys
}

func (c *prioritySLACheck) compare(field string, raw []byte, issue domain.Issue) error {
	if field == "issueSlas" {
		var live domain.IssueSLA
		if json.Unmarshal(raw, &live) != nil || len(c.agreements) == 0 || !samePriorityAgreement(c.agreements[0], live) {
			return errMutationCopyStale
		}
		c.agreements = c.agreements[1:]
		return nil
	}
	var live domain.SLARule
	if json.Unmarshal(raw, &live) != nil {
		return errMutationCopyStale
	}
	if decision, ok := priorityRuleFor(live, issue, c.existing); ok {
		if len(c.rules) == 0 || c.rules[0] != decision {
			return errMutationCopyStale
		}
		c.rules = c.rules[1:]
	}
	return nil
}

// An unset team zone and the team default both use UTC.
func priorityTimezone(zone string) string {
	if zone == "" || zone == "Etc/UTC" {
		return "UTC"
	}
	return zone
}
