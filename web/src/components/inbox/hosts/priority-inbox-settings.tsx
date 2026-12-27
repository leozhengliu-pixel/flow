/**
 * LS-0466 PriorityInboxSettingsPage depth — customize which notification types
 * land in the Priority inbox tab (backed by LS-0715 metadata).
 */
import { useMemo, useRef } from 'react'

import {
  PRIORITY_INBOX_RULE_GROUPS,
  usePriorityInboxRules,
  readPriorityInboxRuleState,
  writePriorityInboxRuleState,
  type PriorityInboxRuleId,
  type PriorityInboxRuleState,
} from './priority-inbox-settings-metadata'

import './inbox-hosts.css'

export type PriorityInboxSettingsProps = {
  /** When false, show enable guidance matching the reference app copy. */
  priorityInboxEnabled: boolean
  onEnablePriorityInbox?: () => void
  onChange?: (state: PriorityInboxRuleState) => void
}

export function PriorityInboxSettings({
  priorityInboxEnabled,
  onEnablePriorityInbox,
  onChange,
}: PriorityInboxSettingsProps) {
  const [rules, setRules] = usePriorityInboxRules()
  const enabledCount = useMemo(() => Object.values(rules).filter(Boolean).length, [rules])

  const pending = useRef<Partial<PriorityInboxRuleState>>({})
  const toggle = (id: PriorityInboxRuleId) => {
    pending.current[id] = !rules[id]
    const next = { ...readPriorityInboxRuleState(), ...pending.current }
    if (writePriorityInboxRuleState(next)) pending.current = {}
    setRules(next)
    onChange?.(next)
  }

  return (
    <section className="flow-inbox-priority-settings" data-surface="LS-0466">
      <header>
        <div>
          <h2>Priority inbox</h2>
          <p>Choose which notifications appear in the Priority tab when Priority inbox is enabled.</p>
        </div>
        {!priorityInboxEnabled ? (
          <button className="flow-inbox-host__primary" onClick={onEnablePriorityInbox} type="button">
            Enable Priority inbox
          </button>
        ) : (
          <span className="flow-inbox-priority-settings__count">{`${enabledCount} active`}</span>
        )}
      </header>

      {!priorityInboxEnabled ? (
        <div className="flow-inbox-priority-settings__hint" role="status">
          Enable Priority inbox to customize priority types. You can also turn it on from the Inbox display menu.
        </div>
      ) : null}

      <ul className="flow-inbox-priority-settings__rules" data-surface="LS-0715">
        {PRIORITY_INBOX_RULE_GROUPS.map(group => (
          <li key={group.id}>
            <div>
              <strong>{group.title}</strong>
              <p>{group.description}</p>
            </div>
            <button
              aria-checked={rules[group.id]}
              aria-label={`${rules[group.id] ? 'Disable' : 'Enable'} ${group.title}`}
              className={`flow-inbox-priority-settings__toggle${rules[group.id] ? ' is-on' : ''}`}
              disabled={!priorityInboxEnabled}
              onClick={() => toggle(group.id)}
              role="switch"
              type="button"
            >
              <span />
            </button>
          </li>
        ))}
      </ul>
    </section>
  )
}
