# Delayed focus and menu updates

Locations refer to `0b7ee228e` under `web/src/components/` unless otherwise indicated. The likelihood estimates reflect the interaction required. No usage statistics were collected. “Fast” means two inputs can land in one frame. “Slow” means a busy device or delayed mount makes that overlap more likely.

## Reproduced and repaired

The tests hold animation frames while the user moves on, then release them. The opening and return frames still run at their original times in the app. A dialog that temporarily holds focus while replacing its field can pass focus to the new field.

| Location | What the person saw | When |
| --- | --- | --- |
| projects-page/project-target-date-picker.tsx:113 | The selected date precision changed but keyboard focus stayed behind. The event no longer held the tab list. | Every keyboard precision change |
| projects-page/project-dependency-picker.tsx:144 | The parent search closed the project list just opened by hovering a direction. | Fast mouse or slow opening |
| projects-page/project-dependency-picker.tsx:278 | The project search took focus back from a project row. | Fast keyboard or slow opening |
| property/use-property-command.ts:66 | The search took focus from an option already reached in a picker. | Fast Tab or slow opening |
| property/property-menu.tsx:333 | The group search took focus back from a label. | Fast navigation in a label group |
| property/property-menu.tsx:404 | The submenu search took focus back from a team choice. | Fast keyboard navigation |
| projects-page/projects-display-menu.tsx:210 | The first label group took focus from another group. | Fast Tab or slow opening |
| projects-page/projects-display-menu.tsx:252 | Focus jumped back to the selected display option. | Fast Tab or slow opening |
| web/src/hooks/use-dismissible-layer.ts:44 | After Escape the old trigger took focus from the next control. | Escape followed quickly by Tab or a click |
| inbox/notification-row.tsx:232 | The first snooze preset took focus while the person was entering a time. | Fast click after H or slow opening |
| inbox/notification-row.tsx:241 | The old notification took focus from the control used to dismiss snooze. | Ordinary outside click or fast navigation after Escape |
| ui/action-dialogs.tsx:145 | A prompt moved focus from Cancel back to the text field. | Fast keyboard navigation or slow opening |

## Other candidates from code review

These interactions are inferred from the code and still need reproduction. The timing of editor initialization and focus restoration needs separate testing.

| Location | Possible visible effect | When |
| --- | --- | --- |
| create-issue/create-issue-dialog.tsx:292,453 and issue/issue-title-editor.tsx:75 | The caret may return to the end of the title after moving into the description or opening a picker. | Fast navigation, wider window with a slow editor |
| customer-detail/customer-need-composer.tsx:205 | Selecting the whole title can replace a new caret position. | Fast click into the title |
| projects-page/project-creation-agent.tsx:125 and loops/loop-run-page.tsx:812 | Inserting a skill can move the caret back after another edit. | Fast typing or clicking during insertion |
| documents/inline-comments/inline-comment-gutter.tsx:332 | A comment editor still mounting can take focus from another field. | Slow editor mount, up to three seconds |
| editor/mention-text-field.tsx:47, customer/embedded-customer-need-form.tsx:152 and pulse/pulse-update-card.tsx:99 | A late editor focus can move the caret to the end. | Fast switching between fields |
| customer/customer-request-picker.tsx:51, issue/due-date-dialog.tsx:39 and releases/release-add-issues-dialog.tsx:25 | A second focus request can pull focus back into search or the date field. | Tab or a click in the first 60 ms |
| inbox/inbox-filter-builder.tsx:176,268–269,582,806 | Returning to a filter, expanding values or changing operator can move focus back into search. | Fast keyboard navigation |
| inbox/inbox-page.tsx:90 and inbox/notification-list.tsx:55,69 | Returning to a row can compete with moving to another row or panel. | Fast keys, especially with virtual rows |
| inbox/notification-row.tsx:489 and activity/activity-timeline.tsx:456 | Opening a list can put focus back on the first action. | Fast pointer or keyboard movement |
| issue/issue-options-menu.tsx:183,556, ui/menu-submenu.tsx:58 and ui/row-context-menu.tsx:237 | Entering or leaving a submenu can return focus to its filter or trigger. | Fast arrow keys or Back followed by another action |
| issue-explorer/insights-panel.tsx:437 and ui/searchable-menu-items.tsx:24 | The search can take focus from an option after entry. | Fast arrow keys |
| issue-explorer/insight-explorer.tsx:333,407 | The last pointer position can highlight a point after leaving the chart. | Fast mouse exit |
| issue-explorer/date-filter-dialog.tsx:136, my-issues/my-issues-filter-menu.tsx:520 and initiatives/initiative-resources.tsx:79 | A page-wide input lookup can focus a different open field. | Uncommon, overlapping or rapidly replaced dialogs |
| my-issues/issue-row-actions.tsx:89,94 and workspace/workspace-menu.tsx:84 | A shortcut may open a second level after moving to another action. | Fast shortcut followed by navigation |
| my-issues/my-issues-surface.tsx:201, pulse/pulse-menus.tsx:18, search/search-date-filter.tsx:27 and views/view-icon-picker.tsx:80,82–83 | The first item or search may take focus from the next choice. | Fast Tab or slow opening |
| settings/connector-dialog.tsx:118, settings/personal-settings.tsx:4250 and workspace-directory/directory-menus.tsx:326 | The opening search may take focus from another control. | Fast Tab or slow opening |
| agent/agent-message-actions.tsx:132, agent/agent-page.tsx:387,713, reviews/diff-view.tsx:155, reviews/pull-request-review-actions.tsx:97 and team-overview/team-documents.tsx:154 | A shortcut or newly opened field may take focus back after switching controls. | Fast input |
| documents/document-page.tsx:287 | Share may open after leaving the original action. | Uncommon, another action before the next timer |
| customer/issue-customer-requests.tsx:98, customer-detail/customer-page-requests.tsx:79, documents/inline-comments/inline-comment-gutter.tsx:225, project-detail/project-activity.tsx:350 and team-overview/team-overview-page.tsx:185 | A link can scroll the page back to the original target. | Fast navigation or manual scrolling before the target settles |
| coding-sessions/coding-session-diff.tsx:41, projects-page/new-project-dialog.tsx:371 and settings/project-template-settings.tsx:481 | An earlier scroll request can override a newer scroll. | Uncommon, rapid scrolling during layout |
| agent/agent-page.tsx:992,1007 and agent/entity-agent-thread.tsx:224 | Scrolling up as a reply arrives can be followed by a jump to the bottom. | Fast scrolling during updates |
| activity/activity-page.tsx:101, activity/activity-highlight.ts:49 and documents/document-history-dialog.tsx:107 | A pending reveal can scroll back to a selected item after a manual scroll. | Uncommon, scrolling during the first frame |
| settings/domain-settings.tsx:548,557 | The previous edit's delayed blur can remove focus from a reopened field. | Uncommon, immediate reopening after Escape |
| project-detail/project-overview.tsx:167 | The milestone name can enter edit mode after another choice. | Uncommon, a second action before the next frame |

The scan included timers and opening effects. Synchronous initialization, callbacks cancelled on the relevant state change, and pointer delays already cancelled on leave were excluded unless a separate interaction could still intervene.
