import { readdir, readFile } from 'node:fs/promises'
import { extname, join, relative } from 'node:path'

const root = new URL('../src/components/', import.meta.url)
const dedicated = new Set([
  'issue/due-date-picker.tsx',
  'issue/issue-options-menu.tsx',
  'issue/issue-release-picker.tsx',
  'issue/editor/selection-toolbar.tsx',
  'issue/editor/slash-command-menu.tsx',
  // Mentions are an inline editor interaction with caret-relative positioning,
  // so they cannot share the property picker trigger semantics.
  'issue/editor/mention-menu.tsx',
  // The agent composer's @-mention menu is the same inline, caret-driven interaction.
  'agent/agent-mention-input.tsx',
  // The composer's "/" menu (skills and commands) is the same inline, caret-driven interaction, with a hover card for the focused skill.
  'agent/agent-slash-menu.tsx',
  // Loop instructions use the same inline, caret-driven @-mention interaction.
  'loops/loop-instructions-editor.tsx',
  // Account security's team scope combobox owns filtering and multi-select
  // semantics rather than using an issue property picker.
  'settings/personal-settings.tsx',
  // Project labels render selected groups as actions, not selected leaf rows.
  // This is the shared hierarchical content used inside PropertyMenu and context menus.
  'property/project-label-menu-content.tsx',
  // Universal advanced filter panel owns its own catalog listbox contract.
  'filter/universal-custom-filter-panel.tsx',
  // Document history: arrow-key single-select list of dated versions (a version navigator, not a property picker).
  'documents/document-history-dialog.tsx',
  // OAuth app team access (consent page and Settings › Applications): the reference app's "Select teams…" multi-select combobox with chips.
  'auth/oauth-team-combobox.tsx',
  // Bottom-right chat history: a search field over time-grouped chats (aria-activedescendant listbox), opens a chat rather than picking a property value.
  'agent/agent-chat-history-popover.tsx',
  // Share popover: an "Add people" combobox whose listbox offers the people to invite (aria-activedescendant, chips, a role select), not a property value picker.
  'documents/document-share.tsx',
  // Chat rename: the reference app's command palette (a title field over "Rename chat to …" / "Cancel"), not a property value picker.
  'agent/agent-chat-actions.tsx',
])

const files = await collect(root)
const violations = []

for (const file of files) {
  const source = await readFile(file, 'utf8')
  if (!/role=["']listbox["']/.test(source)) continue
  const name = relative(root.pathname, file)
  if (dedicated.has(name)) continue
  if (source.includes('PropertyMenu') || source.includes('usePropertyCommand')) continue
  violations.push(name)
}

if (violations.length) {
  console.error('Picker architecture violations:')
  for (const file of violations) console.error(`- ${file}: reuse PropertyMenu/usePropertyCommand or register a dedicated interaction contract`)
  process.exit(1)
}

async function collect(directory) {
  const output = []
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    const path = join(directory.pathname ?? directory, entry.name)
    if (entry.isDirectory()) output.push(...await collect(path))
    else if (extname(entry.name) === '.tsx') output.push(path)
  }
  return output
}
