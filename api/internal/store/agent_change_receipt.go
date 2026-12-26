package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// An entity and its chat card are saved in separate transactions. Keep the
// changed card fields with the entity event until the chat incorporates them.
// Snapshots and tool arguments stay in the original conversation.
type AgentChangeStep struct {
	Workspace, UserID, SessionID, MessageID, PartID string
	Event                                           string
	Completed                                       []string
	Change                                          domain.AgentChange
}

type agentChangeStepKey struct{}

func WithAgentChangeStep(ctx context.Context, step AgentChangeStep) context.Context {
	return context.WithValue(ctx, agentChangeStepKey{}, step)
}

// WithAgentChangeResult stages the card after checking which fields to change.
func WithAgentChangeResult(ctx context.Context, change domain.AgentChange) context.Context {
	step, ok := ctx.Value(agentChangeStepKey{}).(AgentChangeStep)
	if !ok {
		return ctx
	}
	step.Change = change
	return WithAgentChangeStep(ctx, step)
}

func (step AgentChangeStep) sessionKey() string {
	return fmt.Sprintf("agent-change-%x", sha256.Sum256([]byte(step.Workspace+"\x00"+step.UserID+"\x00"+step.SessionID)))
}

func (step AgentChangeStep) partKey() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(step.MessageID+"\x00"+step.PartID)))
}

type agentChangeReceipt struct {
	EntityID, State, Note string
	Undoable              bool
	Skipped               []string
	UpdatedAt             *time.Time
}

func (receipt agentChangeReceipt) apply(change domain.AgentChange) domain.AgentChange {
	change.EntityID, change.State, change.Note = receipt.EntityID, receipt.State, receipt.Note
	change.Undoable, change.Skipped, change.UpdatedAt = receipt.Undoable, receipt.Skipped, receipt.UpdatedAt
	return change
}

func persistAgentChangeStep(ctx context.Context, tx *sqlTx, row domainEventRow) error {
	step, ok := ctx.Value(agentChangeStepKey{}).(AgentChangeStep)
	if !ok || row.Type != step.Event {
		return nil
	}
	if row.Type == "agent.message_changes" {
		keys := make([]string, 0, len(step.Completed))
		for _, part := range step.Completed {
			step.PartID = part
			keys = append(keys, step.partKey())
		}
		slices.Sort(keys)
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_run_keys WHERE run_id=? AND idem_key=?`, step.sessionKey(), key); err != nil {
				return err
			}
		}
		return nil
	}
	c := step.Change
	switch row.Type {
	case "view.created", "agent.skill_created":
		c.EntityID = row.AggregateID
	case "project.milestone_created", "project.update_created", "initiative.update_created":
		var child struct{ WebhookChild struct{ ID string } }
		if json.Unmarshal(row.Payload, &child) != nil || child.WebhookChild.ID == "" {
			return ErrAgentRunInput
		}
		c.EntityID = child.WebhookChild.ID
	}
	raw, err := json.Marshal(agentChangeReceipt{c.EntityID, c.State, c.Note, c.Undoable, c.Skipped, c.UpdatedAt})
	if err != nil {
		return err
	}
	return replaceAgentRunKey(ctx, tx, AgentRun{ID: step.sessionKey(), WorkspaceKey: step.Workspace}, step.partKey(), raw)
}

// AgentChangeResult checks the durable outcome after an interrupted tool call.
func (s *SQLiteStore) AgentChangeResult(ctx context.Context, step AgentChangeStep) (domain.AgentChange, bool, error) {
	raw, found, err := s.AgentRunKey(ctx, step.sessionKey(), step.partKey())
	if err != nil || !found {
		return domain.AgentChange{}, false, err
	}
	var receipt agentChangeReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return domain.AgentChange{}, false, err
	}
	return receipt.apply(step.Change), receipt.State != step.Change.State, nil
}

func readAgentChangeResults(ctx context.Context, tx *sqlTx, workspace string, session *domain.AgentSession) error {
	step := AgentChangeStep{Workspace: workspace, UserID: session.UserID, SessionID: session.ID}
	parts := map[string]*domain.AgentMessagePart{}
	for _, message := range session.Messages {
		for i, part := range message.Parts {
			if part.ToolCall != nil && part.ToolCall.Change != nil {
				step.MessageID, step.PartID = message.ID, part.ID
				parts[step.partKey()] = &message.Parts[i]
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT idem_key,result FROM agent_run_keys WHERE run_id=?`, step.sessionKey())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		if part := parts[key]; part != nil {
			var receipt agentChangeReceipt
			if err := json.Unmarshal(raw, &receipt); err != nil {
				return err
			}
			change := receipt.apply(*part.ToolCall.Change)
			part.ToolCall.Change = &change
		}
	}
	return rows.Err()
}
