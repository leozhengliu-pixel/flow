# Changelog

All notable changes to Flow will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

- You can edit other issues while Flow saves suggested actions for a comment.
- Creating an issue without a team now picks the first team where you can create, read and edit issues. If none is available, Flow asks for a team ID.
- On single-server installations, deleting or editing an issue comment now skips unrelated members’ notification settings and devices.
- On MySQL, search finds text with a single letter or digit between spaces or punctuation, such as “UTF-8”, “don’t”, “v2.0” or “add a button”.
- Team member batches and confirmed app access revocations continue in the original workspace when you switch workspaces. Signing out or changing accounts stops the next request. If you switch workspaces while moving a skill or converting a label or group, Flow tells you when it kept the original alongside the new copy.
- Flow checks the session and workspace between steps when uploading review attachments, pinning a new team document, changing email or automation settings, setting up or reconnecting a connector, or registering or verifying a passkey.
- Signing out stops queued issue edits, status moves and follow-up writes for document links, loop drafts, connection setup and replies. Discard all keeps loop deletions in the original workspace.
- Issue lists no longer show extra issues when you combine a label filter with another condition or miss matching sub-issues when you turn on nesting.
- Personal chat notifications retry when a newly saved review has yet to appear on the sending server.
- Editing an issue with many subscribers can now create new Inbox notifications and their deliveries in batches.
- In new background agent replies, Undo stays with the reply that made the change, even after approval. When a resumed reply replays a saved tool result from an earlier run, Flow keeps the result without its Undo card if it can’t decode the earlier change. Replies already saved by an older server during an upgrade keep their existing cards.
- Changing an issue’s status can reuse unread Inbox notifications and save them with their deliveries in batches. When memory is tight, Flow can release copies of related issues and read notifications individually.
- Local migrations sort project and initiative posts newest first. Flow identifies the health source by timestamp, falling back to the newest post. If you delete that post and its health still matches, Flow restores the newest remaining post’s health and date or clears health if none remain. Other deletions preserve health and post order.
- On MySQL, rule-based triage can search once per issue and reuse the matching IDs to load candidate summaries.
- Document and project searches can reuse ordered catalog matches across batches of visibility checks.
- On MySQL, issue lists and boards calculate the sort value once per query when sorting by customer count, important customer count or customer revenue. Nested pages run separate queries for top-level issues and their descendants.
- Loading more Inbox notifications skips the unread count. Refreshing still updates the badge.
- MySQL can use the label index for the first page of an ungrouped workspace list filtered by one label.
- Settings explains upload and transaction limits for issue imports and local migrations. Retry and Resume show the input count, including skipped rows, when the rows or a saved count are available.
- Issue replies respect thread mutes saved before Flow locks the issue. Direct mentions can still send a notification.
- When you post an issue comment, Flow can update unread notifications in batches if it verifies the saved rows and has enough memory. It can retry if someone marks a notification read or unread during the save.
- Posting an issue or document comment can create new notifications for several subscribers at once.
- If you edit only the text of an issue comment and nobody needs a notification, Flow can skip loading replies and notification history.
- Deleting a label or label group reads references in batches. Flow can also batch project index updates when more than ten eligible projects appear together and the write fits the limits.
- Chat history finds each page once and loads only the selected chats.
- Project start and target dates sort in calendar order. **Health updated** uses the creation time of the first stored post. Older imports can leave posts out of date order. Missing dates and posts come last in either direction.
- Archived projects stay out of active pages and totals. Choosing **No grouping** turns off hidden subgroups.
- If Undo stops, reopen the chat. On the original reply, Flow marks steps that may already be undone and blocks a second attempt. Older cards on other replies may lack this warning.
- Saving an SLA rule can fetch activity in one query when building a project’s first progress history for more than 500 issues.
- Even in long coding sessions, retries keep a single copy of each approval notice, repository prompt and failed check notice.
- Bulk edits can share a replacement label list across issues. Before replacing whole lists, Flow checks space for each issue’s label history, index entries and subscriber list.
- If the database reply is lost, Flow can publish an issue comment event after verifying its exact saved ID. The request can still return an error.
- When you delete a status, Flow checks which teams inherit it, even during team moves. It stops if it can’t verify the settings. If an affected issue uses the status, choose a replacement. The `workflow_state.deleted` event reports the number of issues moved in `affectedIssueCount`. A successful delete returns an empty `204` response.
- Batch edits can save 1,000 issues that already have hundreds of different creators and subscribers.
- Project connection pages can read just the signed-in member’s team memberships when the workspace copy is current.
- Project pages read the workspace revision and permission version fewer times. SQLite and PostgreSQL can count visible issues for up to 500 projects without opening a separate transaction.
- Flow checks up to five decoding passes before routing. Stored links can contain literal percent signs if every pass meets the [path rules](docs/configuration.md#request-paths). Invalid paths return HTTP 400 with `invalid_path`.
- Browser preflights for attachment downloads accept the same stored filenames as GET requests.
- By default, Flow logs a warning for high list volume and tries to record a workspace audit entry. Metrics require telemetry. Directory sync entries identify the connection.
- List counts use the effective ID search limit and exclude single trash entries.
- Administrators can enable list 429 responses with `server.listReads.refuse: true` in YAML or `config.file.server.listReads.refuse: true` in Helm. Hourly budgets are unchanged.
- After a list 429, an uninterrupted browser wait includes the full server delay plus up to five seconds of random delay. Hiding the Insights tab cancels the wait. Showing it can start a new read immediately.
- The TypeScript SDK exposes the list budget, remaining points and reset time on a list 429.
- REST connections return at most 100 rows and keep accepting their previous input ranges.
- Browser sessions can still load 500 issue records per page. API keys and OAuth tokens receive up to 100.
- Browser sessions keep 200-row project, initiative and document histories and 500-row notification pages. API keys and OAuth tokens receive up to 100 rows per page on these routes.
- `/related` checks the first 500 IDs. `/context` can return 500 related issues from up to 1,000 IDs.
- The plain audit list and loop run event list keep their 1,000-row ceilings. Issue ID search still defaults to 5,000 and returns up to 20,000 IDs with a truncation flag.
- Drafts and change lists return up to 100 rows per page. Domain events keep their 500-entry pages.
- One exception is the unpaged webhook failure list, which can exceed 100 entries.
- New REST cursors preserve repeated nodes in both directions. In the SDK, use `fetchPrevious()` to collect earlier pages.
- Directory provisioning and paged MCP tools return at most 100 results per page. `list_projects` keeps its limit of 50. New label cursors keep their place when a label is archived.
- Coding runners receive up to 100 inbox items per poll.
- If Flow refuses a new message before the reply starts, its text reappears unless you’re editing another message.
- Before the reply starts, a failed send or a click on Stop leaves your edit in place. Picking a file or skill while sending won’t replace your edited text. Once the reply starts, stopping it from another chat won’t reopen the edit.
- Press Stop during startup to type again immediately. Flow cancels an unsent message. If the message has gone out, Flow waits up to 30 seconds for the reply ID. If it arrives, Flow asks to stop that reply in the original workspace, even if you’ve switched chats.
- When an agent reply ends, focus returns to the message field if it’s still on Send or no control has focus. A tooltip won’t block this. Open menus, dialogs and other focused controls keep focus.
- Coding sessions remember your 512 most recent expand and collapse choices. Reloading the page, signing out or switching accounts clears these choices.
- Long issue conversations open faster. Older activity loads faster for plain and formatted comments. Comment menus, reaction pickers and timestamp hints load on first use.
- Triple-click a paragraph in a plain text comment to select just that paragraph. Copying it leaves out the extra blank line. Drag to extend the selection.
- Unsent replies and edits stay in place when you collapse a thread or load older comments.
- Saved comments and issue loading previews show tables, callouts and diagrams alongside the text. Invalid diagrams show their source. Wide comment tables fit the printed page.
- Opening a review loads saved tables and callouts without the editing controls.
- Click to expand or collapse a section in a saved comment. File and image menus close if someone replaces or removes the attachment.
- Search for reactions by Chinese name, alias or emoji. Search keeps focus when you switch pickers or open Add reaction as Comment options closes.
- Flow groups checks for suggested actions as comments arrive from other people. A slow check can finish while more comments arrive. Returning to the tab skips the check if you missed nothing.
- While composing Chinese, Japanese or Korean text, you can confirm a suggestion without sending a draft or choosing a menu item. This includes mentions, property menus, dropdown filters and Document options on phones.
- During text composition, Escape leaves dialogs open, including the editors for initiative views and cycles. The shortcut to save an initiative view waits until composition ends.
- Open a searchable dropdown with the keyboard to type straight into its filter. This includes Owner and Status in Customers.
- Escape returns focus to View actions or, in the phone Inbox, to Add filter. On phones, closing the notification or chat menu with Escape returns focus to the button you used.
- If you opened New issue from the header, Escape returns focus to the visible New issue button in that header, even after a layout change. If you used the shortcut, focus returns to the previous control if it’s still visible and focusable.
- Switching loops updates the title, details, Run now and Retry together. If a temporary error prevents both a refresh and its first retry, the loop list and details keep the last known data and offer Retry.
- Switching a loop from weeks to days, hours or months clears the weekday choices. You can still edit the interval. English and Chinese summaries show the saved weekdays, and Chinese loop and coding session menus adjust their width to fit the translated labels.
- In Settings → Import & export, use Edit mapping to reopen a waiting CSV import. The last mapping you open stays selected even if an earlier request finishes later. Check the saved team and row count. Replace an unavailable team and fix or clear missing columns before importing. Each import keeps its own unsaved choices until you reload the page.
- Workspace migration keeps your chosen bundle and team when older previews arrive late, even if server clocks differ. Flow shows an error if it can’t send the invitations.
- Saving an issue or project view shares only the settings you changed. Undoing a change before saving leaves the shared setting alone. Renaming a view keeps the saved columns even if you hide and restore a personal column in a different order. A teammate’s filter change leaves an empty description alone.
- In a shared issue view, only the columns you change are shared. Other column choices stay personal. Showing and hiding the same board column keeps your hidden columns personal. To follow later changes to shared columns, restore all columns to their shared settings and save.
- If you switch views or start a draft while creating or copying a view, you stay there when the request finishes. Copying an initiative view also keeps the project filter you’re typing in another view. Saving an issue or project view leaves a newer draft open.
- Saved issue and project views keep the label group you choose for grouping or subgrouping. Project views use their saved grouping and follow shared changes until you choose a personal display.
- After a reconnect, an issue picker can reopen with your search if the issue returns to the same list group, board column or cycle group and you haven’t moved focus. Board label search returns to the original label or overflow button, even if it moved. If it’s gone, the search stays closed. Once the picker reopens, removing the label leaves it open.
- Loading another board column leaves the current card menu open. In a cycle list, a picker can follow an issue between visible groups if the issue appears only once.
- In Projects, press F or click the plus beside a filter to open Add filter, including while creating or editing a view.
- Project lists highlight a heading only when it matches the current sort. The heading shows and announces the direction, including in Chinese. Click it once to reverse the sort.
- Collapsing a status on the project timeline leaves the same status under other teams open.
- In Chinese, lists, boards, filters and previews use consistent names for built-in statuses. Custom names and recorded status changes keep their wording. You can still search by the original workflow name.
- Team Overview keeps saved parent and sub-team names in Chinese, including the parent link tooltip. Inherited project statuses hide the add button in Chinese team settings.
- Initiative headers and sidebar controls keep the same layout in Chinese and English. Both Today buttons center the timeline when creating an initiative project view in Chinese.
- On phones, Chinese cycle pages keep Insights in the Display menu.
- Moving an issue between teams keeps the latest saved text and revision history of attached documents.
- Bulk status changes can check sub-issues together after locking their parents. Template checklists and automatic sub-issue closures can save issues and activity in batches. On MySQL, issue batches estimated at 128 KiB or less can proceed without reading the session packet limit. Larger batches check that limit.
- Opening a project through an old address takes fewer database reads when several projects have used it.
- Opening several documents together takes fewer database reads.
- Live updates for multiple issues fetch issue details and shared references together.
- Directory sync saves group additions and removals in batches when both change together.
- Invitations check shared parent memberships once, and application installations check selected teams together.
- Moving a document to trash checks people’s roles and team access in groups and checks each subscribed application individually.
- Directory group lists read team keys and small team records in pages.
- Automatic issue closing and archiving check current settings, keep older issues first across teams and process up to 100 candidates per team for each action. Conflicting updates wait for a later pass while other work continues.
- Deleting a project or initiative removes related drafts, favorites, subscriptions and relations in groups.
- Clearing many drafts avoids repeated writes to an existing catalog revision.
- Automatic cleanup now reads less data when closing or archiving small issues.
- Loops look up the issues named in their instructions together when preparing a run.
- Saving loop instructions with several issue references takes fewer database reads.
- Agent chats load mentioned people and projects in groups.
- Project and initiative pages use fewer database queries to load linked projects.
- When you edit several issues at once, Flow groups permission checks to save database queries and can finish them individually when memory is tight.
- Preparing notification emails and digests takes fewer database reads when many messages are due together.
- Moving an issue between teams takes fewer database requests when it has many linked documents.
- Triage checks for stalled suggestions with fewer database requests in workspaces with many teams.
- Saving a project or initiative with many linked projects checks their permissions together.
- Offline sync checks issue versions in bounded groups, keeping the same page and batch order even for long issue IDs.
- Permission checks are faster when opening documents, viewing issues and looking up issues in chat.
- Retrying a worker’s thread output with the same activity ID in the same run returns the original result and keeps one copy in the thread.
  If the database reply is lost, Flow checks the saved receipt for that run.
- Repeated merge deliveries update the Merged filter for the agent sessions linked at merge time.
- On MySQL, similar issues, semantic search and triage can share visibility checks across full-text phrases that fit in one piece. Phrases split into required parts get separate checks. On PostgreSQL, Flow groups terms of at least three characters for pattern matching.
- CSV imports save changes in batches and rebuild progress charts only when project data has changed or totals are out of date.
- Saving or discarding a draft takes less work in large workspaces.
- Switching to a parent team’s cycles can skip issues that have no links to the removed cycles.
- Automatic rollover checks that the destination cycle still exists before moving a group of issues and saves their activity in batches.
- When you change a project’s start date, Flow recalculates progress in one pass through each issue’s status and estimate history.
- Flow reuses the member directory when checking the people on a new or edited project.
- Team sync checks sub-team memberships in batches when previewing or applying removals.
- Issue lists can skip long project descriptions and member profiles they don’t display.
- You can page through larger lists of projects and initiatives within the same memory limit.
- You can’t select a suspended member as a new project lead or initiative owner.
- Triage keeps suggestions for issues and active projects restored before cleanup.
- Moving an issue from triage to another team takes less time in workspaces with many documents.
- Issue history fills in missing status types from the team or shared workflow when available.
- Comment edits and deletions load replies in groups. When needed, Flow checks unread notifications in batches while posting or editing a comment.
- Flow clears temporary sync records in batches after large updates.
- Deleting a project archives and unlinks its issues in batches. Flow saves their milestone links so it can restore them with the project.
- Deleting a workflow status moves issues to its replacement in batches, including on teams that inherit the workflow.
- Flow can refuse a project or status deletion earlier if it exceeds the transaction limit. The HTTP 413 response confirms nothing changed and suggests moving linked issues before retrying.
- The API can return HTTP 408 when you cancel a request to list loops or look up a loop by slug. For issue deletions and team membership changes, it returns 408 only when it confirms cancellation before commit.
- The API can return HTTP 503 with retry advice when it temporarily can’t read account settings, passkeys, loop details or loop run counts.
- Flow checks passkeys one workspace at a time and keeps only matching keys.
- Chat notifications skip unrelated teams and projects. When required data is temporarily unavailable, affected notifications and triage jobs stay queued for retry.
- Members who join by invitation can answer coding approvals right away. Flow checks membership again after saving the reply. Ordinary follow-ups skip the approval check.
- Chat checks for Stop during startup, after saving an approval and when a late reply arrives. A final reply that sees Stop is saved and announced once as canceled. Actions already underway can finish.
- When a worker takes over a thread, Flow checks that progress updates come from the current worker.
- Agent chat keeps completed tool results and answered connector questions even without a final message. It reports a missing answer if the agent delivered neither text nor results.
- Agent workers can retry temporary startup errors and report when they can’t start a session.
- Chat retries temporary errors loading a reply, including while waiting for approval. An unavailable reply no longer blocks recovery of other expired runs.
- Live project updates, including renames, keep newer milestone edits visible. Later milestone edits and removals still appear.
- When you save the default display for an issue view, Flow keeps any personal display changes you make in another tab while the save is pending.
- Project, initiative and milestone editors keep the latest confirmed text when replies arrive out of order, including after a project rename or lead change. Project and initiative overviews follow the latest edit even when two edits land in the same millisecond or a teammate restores the original text.
- After a directory refresh, keyboard focus can return to the same project link or control on a list, board or timeline. The project must still be in the same group and focus must not have moved.
- You and a teammate can change a saved view’s icon and color separately without losing either change. Renaming a project view keeps the latest icon and color unless you changed them.
- Return to a project or initiative overview in the same tab to retry a name, summary or description that failed to save. If the save fails after you return, newer typing stays intact. Reloading the page clears these drafts.
- Saved issue and project lists keep your draft names and descriptions through refreshes. Text fields stay read-only while you save a cycle or an issue, project or initiative view. Saving a view also locks icons, colors, the filter bar, display options and the shortcut to clear filters. In issue views, the lock extends to setting an Insights default, breakdown filters, the Clear Filters button and the filter and display shortcuts outside the editor. If saving fails, you can edit your draft and retry.
- Saved view breakdowns finish loading counts and estimates before refreshing for new edits. They combine teammate edits and batch updates into fewer refreshes. A list refresh that covers removals also updates the breakdown once. After three failed estimate requests, counts can refresh while estimates retry.
- The color picker keeps the HEX digits you’re typing through a teammate’s update. Canceling a drag restores the latest color from the editor. Returning to the starting HEX value clears the preview without saving.
- Cycle descriptions keep focus and selection while a teammate edits them. If you make no edits or undo them all, including formatting, the latest saved text appears when you leave the field or save.
- Saving an unchanged view or cycle closes the editor without sending an update, including after a teammate edits it.
- Label dots in issue row menus use the same theme-adjusted colors as other label pickers.
- A queued priority edit still checks the displayed priority after you select the current assignee again.
- Selected issues stay selected for retry when a second quick bulk edit fails.
- Undo and Redo in issue titles and overview descriptions start fresh when the editor adopts a teammate’s text.
- Milestone names keep your typing through refreshes until you save or cancel. Reopening a milestone on the same page brings back a pending or failed name or description edit.
- After a forced reload, sync reset or access change, keyboard focus returns to the same recurring issue or its actions button if the schedule is still visible and focus hasn’t moved.
- Paged issue lists and boards combine refreshes during teammate edits, removals and batch changes. They recheck group totals when issues leave a partially loaded view. Totals can take a few seconds to catch up.
- Cycle names and descriptions keep your edits through refreshes. A matching name from a teammate doesn’t clear your draft before you close the dialog.
- When a focused saved view breakdown item disappears, focus returns to the selected tab.
- Triage announces a selected issue leaving the queue once, including when it is snoozed.
- If the workspace changes while the issue count loads at sign-in, Flow checks your session again before requesting a fresh count.
- Cycle navigation follows renames and loads the latest filter choices on first open.
- Triage keeps its header in place while unrelated issues change.
- Initiative details follow owner changes without redrawing for unrelated issue edits.
- Cycle menus follow favorite changes without redrawing for unrelated issue edits.
- The My issues page keeps the create and details buttons in place during teammate edits.
- Project Overview reuses the add resource menu as issues change.
- Saved view menus follow permission changes while skipping unrelated issue edits.
- Project dependency menus stay ready while progress updates.
- Project tabs and panel buttons skip redraws during unrelated issue changes.
- Issue rows follow directory and estimate changes without reading unrelated issue updates.
- The chat buttons stay in place while teammates edit issues.
- Issue groups keep their headings and menus in place when row changes leave totals unchanged.
- Issue status pickers follow team workflows without redrawing for unrelated issue edits.
- The sidebar refreshes triage counts without redrawing unchanged navigation.
- The Team Documents page skips redrawing the list when a teammate edits an unrelated issue.
- The My issues page keeps the same relative date filter while grouped results load.
- Filtered lists and boards show matching issues or a loading error while the hidden issue count is still being fetched.
- Filtered lists and boards share a date cutoff for rows and totals. They refresh in place at local midnight and keep your page when you return to the tab.
- Escape closes the innermost issue filter menu and keeps the focused category available.
- Saved, project and initiative view names follow teammates’ renames until you start typing. Your edits stay in place until you save or cancel.
- Renaming a team preserves the destination you chose under Save to.
- Saved view descriptions keep your edits when the color or icon changes.
- Project names are required. You can clear an initiative summary.
- Initiative view edits keep your description and use the latest untouched fields.
- Saving an initiative view leaves a later edit open, even if you reopen the same view.
- Issue titles keep your selection while you edit and show teammates’ renames when you leave an untouched title.
- Team settings keep your name and description edits through refreshes, including the reload after a rename. Clearing a description while it saves keeps it empty.
- Project and initiative names, summaries and descriptions keep your edits during refreshes. So do milestone descriptions. If a save fails and the editor stays open, Flow tries again the next time you leave the field.
- Removing an initiative view closes its editor even if the view returns.
- Person previews open from the keyboard again after a cancelled touch.
- Project chat groups and settings follow the latest request when you refresh or switch providers.
- Project details and Overview show renamed statuses and leads, including their accessible names. Opening the lead picker keeps the same value when the previous lead leaves the directory.
- Inbox notification times update while the page stays open.
- “Time in status” updates each minute on visible rows in Assigned, Cycle and saved lists.
- Workspace issue lists and Insights keep the latest status name and color while a label change saves.
- Person previews open after one mouse move in development builds.
- When you select an Insights bar, issue details keep the status name returned with each issue until a newer workflow change arrives.
- Filtered issue lists refresh the hidden issue count once per local edit and share the list refresh during bursts of teammate edits.
- You can export a complete Insights table as CSV or copy it as Markdown during routine refreshes. When the date range changes, export waits for current results.
- The My issues page keeps an unavailable or removed preview closed when you leave Insights and restores your selection after a successful reconnect.
- The Team Updates page skips empty project histories when opening or reconnecting and refreshes reports when you reopen a team.
- In issue lists that load all rows at once, an open property picker can keep your search and keyboard focus when an issue moves to another visible group. The issue must appear only once. The highlighted choice follows it only if still visible and available.
- Choosing a status closes the picker even when the issue moves to a different group.
- Boards ignore drops on another copy of the same issue and skip labels already on the card. You can still reorder cards within a column.
- The label picker stays open when you remove the last label from a list row or board card.
- Hovering over an issue’s status shows the time in each status on the first try in development builds.
- Issue lists keep the new label name when a teammate renames a label while you’re adding it.
- Older issue activity shows other people’s changes even when you save or delete a comment during reconnect.
- Reconnecting keeps saved replies and their open edits with the older issue comments they answer.
- Tabbing back to an issue’s status restores the preview after a cancelled press or a switch to another window.
- If you click a label group and close it from the keyboard, it stays closed until you reopen it or hover over it again.
- After Tab, Enter activates the focused button in label and property menus and the focused option in issue filters. Arrow keys still let you choose a different row.
- In property menus and label groups, Enter activates the focused Create button even when matches remain or the last matching label disappears.
- Cycle lists redraw fewer rows and closed menus as teammates edit issues on desktop and phone.
- Assigned keeps unchanged rows in place when teammates edit other issues.
- Inbox skips unchanged header controls during live edits while keeping unread counts and menu actions current.
- People filters wait for hover or keyboard focus before preparing a profile preview.
- Project Overview skips unchanged fields and keeps description drafts in place during unrelated edits.
- Project Issues keeps the property pickers in place when unrelated issues change.
- If an issue comment fails to send, Flow restores its text without moving focus or the cursor in a newer comment.
- Retrying an unchanged issue comment reuses the original submission, even after you start another comment or reopen the issue in the same tab.
- Each failed issue comment keeps its own Retry action while the editor stays open, even as you send other comments.
- Issue, document and project comments keep edits you type during a save. The editor stays open and uses the confirmed version for your next save.
- Replies and comments on selected text keep later typing when an earlier send finishes.
- Returning from the status menu to the preview keeps the same history request. Leaving both starts a fresh request on your next visit.
- Back skips a full-page issue that closed automatically when it became unavailable.
- After reconnecting, Flow checks that you can still view older issue activity and refreshes it in place.
- Open project and initiative updates and visible project update indicators refresh after reconnecting.
- The document Share dialog follows membership changes, marks unavailable recipients and keeps your other choices and search text. You can retry a failed lookup.
- The Document Owner picker updates as membership changes, even while open in Team Documents. It offers people marked active in the available directory. You can remove an inactive owner.
- Document sharing and inline mentions respect workspace suspensions when opening a document directly.
- After a reorder, the list keeps rows visible at the page break if the last page comes back short while the previous page is loading.
- Saved views and other paged issue lists reuse unchanged visible rows during live refreshes.
- On lists and boards, keyboard focus and open property menus stay with the issue when rows reorder or overlap across pages in a group. A checked issue stays selected when it moves between adjacent visible pages in that group. Flow removes a row as soon as it receives a removal notice.
- In a two-page group, lists and boards refill the last page after repeated moves from that page to the front.
- Member bylines handle fresh lists, including empty ones, without getting stuck in a redraw loop.
- Adding or removing a rating changes only that chat reply. Chat keeps your latest choice as a new answer arrives and leaves later replies visible.
- Inline review comments keep their text and selection while the diff reloads or is unavailable. Sending waits for the current side and line to match. If the line disappears, you can copy or discard the draft.
- Returning from older issue activity shows live comments again and keeps the draft you were typing.
- Full issue pages and Triage close the discussion and clear its comments when you can no longer view current or older activity.
- Issue activity keeps saved edits, reactions, resolutions and deletions when new comments arrive at the same time.
- Returning to an initiative reuses unchanged project update indicators.
- Owner and subscriber menus and @mentions can reuse the complete workspace directory. If a directory search fails, these menus offer Retry.
- Closing a label group from the keyboard returns focus to the parent label search.
- When the highlighted label disappears, Enter selects the next highlighted match. Losing the last match does not create a label automatically.
- Cancelling a label rename returns focus to its menu button. If the row disappears, focus moves to the name filter.
- Long dashboard filters provide item positions while keeping each checkbox’s name and checked state.
- Hovering or receiving a live selection no longer scrolls a menu away from the pointer between picks.
- Dashboard and issue filters keep keyboard focus and unfinished submenu searches through live updates.
- Property menus and issue filters keep your place when a teammate adds or removes choices.
- Expanding a team’s documents or renaming one skips unchanged rows and their pickers.
- Typing in a document keeps unchanged comment cards in place as their anchors follow edits.
- Long label, project and milestone menus open with just the nearby choices. You can still search every name and reach every choice with the keyboard. The highlighted choice scrolls into view.
- Dashboard filters show long lists a screenful at a time and keep checked people and labels selected as you scroll.
- Long issue filter menus show a screenful of choices at a time while searching every name and keeping issue counts visible.
- Searching for teams in the workspace directory and Settings skips rows that stay the same.
- Label settings skip unchanged rows during search and editing, and keep focus in the name field when you choose Edit label name.
- Searching Settings keeps the issue template list in place as you type.
- Milestone badges in issue lists turn overdue at local midnight even when time in status is hidden.
- When loading a full set of issues, Flow requests up to 500 per page. That halves the requests for full pages.
- Issue lists size the identifier column when rows first appear after loading, an error or an empty result. Paged lists do this without redrawing the first page.
- Triage, Pulse and issue comments show members’ current names and profile pictures.
- When the focused Trash entry disappears, keyboard focus moves to the next action, the previous action or the active tab.
- Printing includes every entry in the current Trash list. You return to the same place after printing.
- A comment appears once when its saved copy reaches the timeline while the post is still sending.
- Switching previews keeps comments being sent and preserves activity dates and status changes in the list.
- Reopening a preview refreshes comments that changed while it was closed or opening.
- A delayed issue update keeps newer comments and activity visible in the preview.
- If you can no longer view an issue, its preview closes and Flow clears the local copy of its comments and activity.
- Split and quick issue previews with a discussion panel show comments and activity on the first visit. They show a loading message and offer Retry if loading fails.
- Insights shows Loading and pauses issue selection while a relative date filter updates.
- Insights clears removed issues immediately and lets a queued refresh finish during a burst of removals.
- Insights keeps the table sort when you select a bar and when you clear it. Clearing the selection reuses the issues already loaded.
- Insights checks the workspace and reads chart counts from the same snapshot.
- Insights applies the same filter limit as the issue list when a label narrows the search.
- When you select an Insights bar, the issue list and CSV stay limited to that selection while rows load or if loading fails.
- Insights regroups counts when workflow names or team order change.
- For supported charts, Insights gets counts by status, status type or priority in one request. Status charts get workflow names from the same snapshot. Selecting a bar can load all pages before showing the matches.
- Insights clears results you can no longer view and refreshes when related records change.
- Rolling Insights filters update on wake and let long reads finish across minute boundaries.
- Trash renders long lists a screenful at a time and keeps focused controls and open menus in place while you scroll.
- Triage keeps unchanged rows in place as you select, accept or snooze issues and updates their age while the queue is open.
- Keyboard navigation in search redraws only the results gaining or losing selection.
- Pulse skips unchanged posts while you scroll, receive updates or write a reply.
- Issue lists and boards show teammates’ changes to loaded rows and menus while group counts refresh.
- Issue activity skips unchanged threads and history rows when a comment or reaction arrives.
- Initiative rows show current owners, project leads and statuses. ArrowDown opens a focused roadmap status menu.
- Chat replies beginning with lettered or Roman numeral list markers display as ordered lists.
- Opening the agent panel on the same diff keeps your comment without a discard prompt.
- If a file leaves a review, you can copy or discard your unsent comment beside its original path.
- Chat time headers switch from Today to the date at local midnight without redrawing message bodies.
- Inbox keeps unsent line comments with their reviews across Inbox tabs and notifications in the same browser tab. It asks before you navigate away with drafts.
- Issue lists skip checking elapsed status minutes when the view neither shows nor sorts by time in status.
- Display options load on first interaction with the current view settings.
- Flow clears the previous rows in one update when it rechecks which issues you can view.
- Sidebar issue shortcuts load when you interact with the link.
- Breadcrumb hints load on first interaction and follow the current link.
- Confirmation dialogs wait for the first request before loading their controls.
- Refreshing the same theme leaves document colours in place.
- Team issue toolbar hints load when you interact with their controls.
- Issue labels load their previews when you interact with the badge.
- Issue rows load their context menus on first interaction.
- Issue lists skip redrawing unchanged rows when only their action handlers change.
- When you first connect to a workspace with no other viewers, Flow skips a redundant presence update.
- Issue lists keep the toolbar in place while waiting for the first page.
- Release and loop lists skip redrawing unchanged rows when fresh data arrives.
- Split view reuses cycle progress as you move between issues on the same team.
- Long chats display ordinary sentences without loading a rich text editor for each message.
- Chat messages load action tooltips when you hover over or focus a button.
- The Members page skips unchanged rows as you search and scroll.
- Typing an inline review comment no longer redraws every file.
- Long chats skip redrawing unchanged messages when you open a conversation, send a message or receive a reply.
- Customers and Views load row menus on first use, and choosing an owner keeps the directory open.
- Views reuses unchanged rows as you scroll. Better height estimates prevent unnecessary rows from loading.
- Scrolling Customers redraws only rows that enter the list or change.
- Initiative and project rows wait until you interact with a property before opening its menu controls.
- The initiatives list and overview keep unchanged rows in place while project health and selection update.
- Initiative roadmaps reuse unchanged project controls when you scroll, zoom or drag dates.
- Issue status previews refresh their history when the issue changes.
- Sub-issue previews and completion counts follow workflow changes on lists and boards.
- Triage refreshes the queue, title and sidebar count when snoozes expire or you return to the tab. Counts reflect team moves and finish updating during busy periods. Triage still groups teammate updates after your own edits.
- Hovering over an issue label shows its current description, including edits made while the preview is open.
- Issue lists load and scroll with less work by waiting until you open a picker or filter to prepare its choices.
- The My issues page updates the preview with the latest Insights result. If details temporarily fail to load, it shows the latest row. The preview closes if the issue leaves the results or you can no longer view it.
- Page Up follows the visible rows in short label menus.
- Cycle charts refresh promptly when you change the dates during live edits.
- When you start a second issue while the first is saving, the second issue and its attachments stay open.
- Inbox checks for changes to visible notifications when issue sharing changes.
- Presence checks catch up on pending changes when you return to the tab.
- Workspace guidance, label names and descriptions keep your edits when someone else saves a change.
- Team agent guidance keeps your unsaved edits and asks before leaving when someone else saves a change.
- Typing in Search keeps unchanged filter and display menus in place.
- Later presence checks skip a redraw when the viewer list stays empty.
- Moving through the Inbox with arrow keys redraws only the notifications that change.
- Rich text editors wait for the first text selection before rendering formatting controls.
- Opening a project, a new document from an issue or a new release pipeline skips an extra redraw of the previous page.
- Cycle charts combine other people’s edits and refresh when the tab becomes visible.
- Viewers stay present on an issue when its title changes.
- An open Inbox combines first-page checks during busy periods and keeps your own changes immediate.
- Project totals combine updates from other people and catch up when the tab becomes visible.
- Issue property tooltips follow quick focus changes and open promptly when you move between controls.
- “Time in status” updates every minute on visible board cards and catches up when you return to the tab.
- Issue boards and lists keep changes to names, avatars and colours that arrive while a page loads.
- Boards show the first card in fewer render passes. Loading another column skips redrawing existing card properties and the Display menu.
- Lists restored from this device use saved SLA deadlines and pause times for SLA and Focus groups. If required clock details are missing, the affected grouping stays off.
- In the label menu, the arrow keys follow the visible rows and Enter opens the highlighted group.
- The sidebar redraws less often during startup, presence updates and live issue edits.
- Issue lists update renamed cycles and open picker choices without redrawing unrelated rows.
- The Inbox badge combines checks during other people’s edits, catches up when the tab becomes visible and retries after a connection error.
- In My issues, split view opens the selected Insights result even when it is outside the loaded pages.
- The My activity date stays visible when you open issues from an Insights chart.
- Show hidden issues now reveals archived issues and issues awaiting triage in Insights results.
- Insights tells you when hidden groups leave matching issues out of the list.
- If a label or subscriber reply is lost, Flow checks the saved issues again when you reconnect and clears the selection for matching edits.
- Closing a tab after saving a label change no longer interrupts the confirmation or delays notification emails.
- Repeating a label or subscriber choice on an archived issue succeeds without recording an edit when the list already matches.
- Issue lists keep subscriber changes from newer summaries. Flow checks the saved issue when a label or subscriber reply times out or arrives incomplete.
- Issue menus and bulk edits can add or remove subscribers while keeping teammates’ concurrent choices.
- When a label edit reports a missing issue, Flow checks which issues are still available and keeps those selected for retry.
- Direct label requests, retries and separate edits share a 30-second deadline. Flow refreshes affected issues when it expires. Queued edits can keep waiting for a connection.
- Bulk label changes wait for earlier edits to the selected issues and keep the selection if they cannot start.
- Reordering cards within a board column updates only their order.
- Issue label pickers show pending choices and apply a shared change to selected issues together.
- Issue edits can add or remove individual labels while keeping concurrent choices, or explicitly clear all labels.
- Deleting one issue now reports the 1,000-record limit when its sub-issues and their links exceed it.
- Paged lists, boards and My issues remove rows as soon as a live update reports their removal.
- If an issue title save fails while you keep typing, the latest title stays visible when you leave the field and Retry saves that text.
- Opening an issue from a paged list keeps the workspace directory ready for Projects.
- Inbox lets you retry a failed issue description without leaving the open notification or closing the comment editor.
- Bulk edits that bring an issue back under an SLA rule restart its clock. Webhooks include the restarted clock's details only for events from that run.
- Cleared project and initiative comments and updates stay empty after reload, including drafts saved only on this device.
- Dismissing Save to drafts with the keyboard or by clicking outside returns focus to the previous issue control if it is still there.
- Cmd+K and Ctrl+K open the workspace command menu in Settings. Navigating away closes the old menu. A menu or picker opened while the next page loads keeps your search and focus.
- New issue keeps your edits and attachments through a Projects page retry, even when New project opens over it.
- Cycle progress shows a notice when the chart covers only 10,000 issues.
- Cycle charts filtered by release count only cycle members toward the issue limit.
- Cycle charts use the recorded status type at entry, including the initial status of newly created issues.
- Project progress history distinguishes an unset estimate from zero and follows each team's inherited setting for counting unestimated issues.
- Bulk actions, agent chat, the release editor and the PDF viewer appear as soon as their code loads.
- Pending comment and update drafts start saving as soon as the tab is hidden or closed.
- Flow opens with the default language when browser storage is unavailable.
- When the last label in an open group is removed, keyboard focus returns to the label search.
- Ask Flow focuses the message field when opened from New issue.
- Insights groups issue edits, project renames, list revisions and rolling filter updates into one refresh at a time. Retry starts one fresh read. Ending the session clears the chart.
- Printing stays light across system theme changes and restores screen colors when focus returns.
- Printed issue discussions omit empty reply prompts.
- Replies in an existing Agent chat keep the unsent text of a new chat.
- Commands opened from New issue return to the draft and its previous control when closed.
- A new issue opened from a customer dialog takes focus above the customer draft.
- Agent shortcuts follow keyboard focus and remain available while the pointer is over the message field.
- Agent Undo and Restore report a conflict when team settings would change the requested estimate or cycle.
- Issue boards, lists and details show the latest label, project, status and assignee names after a rename.
- Cmd+K waits for every selected issue before changing labels or subscribers and offers Retry if loading fails.
- Inbox keeps a separate draft and health choice for each project and initiative as you switch between notifications.
- Printing issue activity shows published comments and replies and keeps unsent text private.
- Project previews keep new comments and reactions visible while earlier updates load.
- Inbox shows posted project and initiative updates right away and lets you retry loading earlier updates.
- Start dates in project update previews use the full space beside the label.
- Printing an issue from its page or Inbox and printing a project overview or activity feed use the full page without the navigation sidebar.
- Escape cancels the command menu while it loads.
- The command menu focuses its search field when opened over another dialog and returns focus on dismissal.
- The chat message field keeps focus and stays read-only while a reply is running.
- Unsent chat text stays with the person and workspace that wrote it.
- The command menu opens as soon as its code finishes loading.
- Moving through the Inbox no longer recalculates the styles of the whole page at every step.
- Agent Undo and Restore keep later issue labels and report deleted labels and changed single-choice groups.
- Narrow notification and review pages include a Back to Inbox control.
- Open issue filters, including Subscribers, group live edits into one count refresh per second.
- Project member menus reflect departures and allow suspended members to be removed. Current suspended leads and initiative owners remain visible.
- Inbox links follow Back and Forward and retain the notification on reload after a failed lookup or deletion.
- Inbox keeps the order of opened notifications as read receipts arrive.
- Inbox keeps navigation available and queues row actions while read receipts are pending.
- Moving focus through Inbox leaves notifications unread. Row shortcuts follow focus and leave keys to open menus, dialogs and editors.
- Long Diary pages scroll to their last entry.
- Undo and Restore recognize same-team agent edits made with an issue’s former identifier.
- Issue lists read related records in fewer database queries and reuse records that already fit on the page.
- When a bulk deletion exceeds the content limit, the issue list shows the server’s explanation.
- Bulk issue deletion counts stored comments, trash entries and events toward its memory limit.
- Issue deletion events include viewers who inherit access through a grandparent issue.
- Typing in long agent chats and issue comments takes less work, including when a coding session is receiving replies.
- Initiatives load project update indicators together and fetch the full history when you open a project’s updates.
- The command menu waits for a direct choice before clearing labels, projects or assignees.
- Past chat groups follow local calendar days across clock changes.
- Release date suggestions keep the current year for dates entered late on a long day.
- Issue due date shortcuts and filters use the same local calendar dates across daylight saving changes.
- Show all notifications returns to the full Inbox from an empty tab.
- Priority notification settings and counts follow edits from other tabs.
- Project menus scroll to the highlighted option during keyboard navigation.
- Sub-issues keep their indentation in long project lists with grouping turned off.
- Copying or updating issues grouped by label includes each selected issue once.
- Choosing a label with Enter applies just the highlighted label in its group.
- Project, assignee and status pickers wait for another choice when the highlighted option disappears.
- The bulk deletion limit appears in Chinese when that language is selected.
- Inbox remembers display choices during a visit when browser storage is unavailable.
- My Issues shows a pending bulk deletion until the server responds.
- Issue pickers and Inbox snooze fields keep their text when lists change size.
- Settings lists keep the active editor or menu open when the number of rows changes.
- Editing a template issue keeps its saved estimate when the team scale has changed.
- Bulk menus keep your search and highlighted choice as options change. Clearing labels, projects or assignees requires an explicit choice.
- Long bulk command menus keep the keyboard selection in sync when you open a filtered action or clear a search.
- While the filter menu is open, list updates reuse choices for inactive fields.
- Project overviews keep the description editor in place and prepare lead and member choices when their pickers open.
- Splitting paragraphs, pasting and undoing edits take less time in long shared documents.
- Activity keeps rich comments in place and opens resolved replies when a thread is expanded or printed.
- Long review threads open faster while keeping comments searchable.
- The floating initiative updates panel opens faster with long lists.
- Opening updates from the initiative list keeps distant text available without starting every editor.
- Long document comment threads open faster while keeping all replies searchable.
- Project update previews open faster, including updates with long comment threads.
- Pulse opens faster and keeps post and comment text available while scrolling.
- Browsers can download smaller scripts and styles using Brotli or gzip files prepared at build time.
- Cycle pages and insights open faster by calculating each date filter's cutoff once for all issues.
- The status history of an issue includes the type of each status for members too.
- After somebody changes their name or picture, older project updates, initiative updates and replies show the new one. Pulse search finds it too.
- The Priority inbox switch stays in sync between Notifications settings and the Inbox across browser tabs. Each edited rule applies only to its own notification types.
- The Inbox loads more notifications when filters leave the list short.
- Deleting selected issues sends one request and checks the versions you saw. If an issue changed, nothing moves to trash and the selection stays available for review. If the issues contain too much data to delete together, Flow asks you to select fewer issues.
- Recents keeps the latest visit when two tabs open the same project.
- Agents can request the project milestone and active customer request count in issue lists. Issue details include the milestone when available.
- Sub-teams use the inherited estimate scale in menus, edits, project templates and cycle charts. A saved zero stays distinct from an unset estimate. Moving an issue to a team without estimates clears the estimate. Agent edits that move an issue to another team cannot be undone from chat.
- Large member, label and personal API key lists open faster in settings and keep the focused row available while you scroll.
- Large reviews open faster and keep unchanged lines in place while you type a comment.
- Project lists read large project descriptions in pages while a workspace refreshes.
- While a workspace refreshes, the project list compares record versions only for projects and the data used to display them.
- Project pages opened through a compatibility view use the same read budget and status data as the main project list.
- Changing an issue in a list redraws only the rows that changed. Pulse opens faster in workspaces with many people.
- A tab left open all day no longer grows by more than a gigabyte. Closed editors now release the workspace data they held.
- Sign-in keeps the linked page, query and comment. Older workspace links follow a rename when the former address still identifies one workspace.
- Links to saved views, profiles, reviews, issues, updates and milestones open the selected item. Mail, chat and desktop alerts link to the matching activity or Inbox entry.
- Dashboard sharing and export downloads use the open workspace. Agent links keep the selected draft and reply.
- Label favorites, team labels and label groups open the selected items. Profile and label names can end in a file extension.
- Chat previews keep the selected view or fragment. Inbox links can open a notification beyond the first page.
- Copying a branch name or prompt uses your chosen formats in lists, bulk actions, the options menu and Inbox. With the start preference on, it also starts the issue if you can edit it and it isn’t archived or in triage.
- The coding session and agent switches in settings show their real state and take effect right away. Coding sessions show as off until the workspace turns them on.
- Issue, milestone and release date pickers follow the chosen first day of the week.
- Numbered cycle links and issue breadcrumbs use the cycle from the team in the URL.
- Opening a copied issue template link selects the template’s team and workflow.
- Verification emails for invited accounts return to the pending invitation after sign-in.
- New accounts can accept a mailed workspace invitation before creating a workspace.
- Public links to issues and views return the shared content again; the copied address led nowhere.
- Joining a workspace with an invite link gives the person access right away. Anyone who joined earlier but could not open the workspace can use the link again.
- The Members page opens faster in workspaces with thousands of people.
- Opening an issue in a workspace with thousands of people no longer pauses while the closed subscriber menu searches the people list.
- Retrying an application manifest create with the same key returns the original signing warning.
- Migration results show a mapping save warning first, even when there are many other warnings.
- Saving an issue draft from an older tab keeps answers for the same form.
- Import progress, issue edit errors and chat history now use the selected language. Skipped runs explain when a bulk edit matches more than 25 issues.
- When an issue joins an open cycle, the list loads only that issue. If changes to more than 2,000 issues are pending, the list refreshes the cycle once.
- The OpenAPI document and the TypeScript SDK list the `releaseId` filter for issue queries.
- Coding session and agent task lists can load loops with long instructions.
- Document sharing in development mode and application session events for documents now handle larger user profiles and team settings.
- Document history and sync support documents linked to many projects. Older links can open a deleted document when many Trash entries match.
- Loop and coding settings, audit streams, app webhooks and chat disconnections can be saved with larger settings collections.
- Personal API keys can be restricted to larger sets of teams.
- Invitation links work in larger workspaces with an empty member list.
- Deleting a label or label group updates all references together, even when more than 50 projects or templates use it. A single reference that exceeds 256 KiB still stops the deletion.
- On coordinated servers, signed-in browsers can load more pages while the server applies changes from another server. Large project changes can still make some pages wait.
- Pulse uses less memory to load pages in workspaces with long update histories.
- In Pulse, Popular and For me append newly ranked updates below the cards you’ve loaded. Choose **New updates available** to catch up on up to 100 updates without losing open threads or unsent replies. Choose **Retry** if the next page fails.
- During a refresh, you can open document versions, comments and sharing settings, read initiative details, updates and history, and browse Trash.
- Pulse can load For me, Recent, Popular, saved views, filtered feeds and subscription menus during a refresh.
- During a refresh, browsers can show issue status history, filter lists and groups by release and find similar issues. Flow rechecks access before returning similar issues from a workspace snapshot.
- Issue suggestions can load during a refresh. Flow rechecks session duration, sign-in rules and Triage Intelligence before delivery. It can retry once after a team membership change and reload updated suggestions with their generation time and explanation.
- During a refresh, browsers can load project tasks, project coding sessions, their activity and artifact lists. They can also show activity from standalone sessions such as agent chats. Administrators can open environment setup sessions and see their activity.
- Coding settings, model choices, usage and AI credits can load during a refresh. Where coding is enabled, members can view environments, pending proposals and build history. Workspace administrators and environment owners can also read build logs.
- Agent chats and chat history, issue task activity, suggested comment actions, reviews, loop templates, team settings and recurring issues can load during a refresh.
- During a refresh, you can check account settings, connected accounts, sign-in methods, passkeys, sessions, signing key status, push subscriptions and export progress. Workspace preferences and the unfiltered people picker can also load.
- During a refresh, browsers can load integrations, webhooks and recent webhook deliveries. Administrators can also see installed apps and read the unfiltered audit log.
- After a disconnect, browsers can check for missed list updates during a refresh and catch up on locally stored issues. If permissions keep changing during a list check, Flow checks access again before asking the browser to retry.
- Retries of the initial workspace load and paged list sync stop if the address now belongs to a different workspace.
- Project and initiative pages can fetch sync manifests during a refresh. The default manifest reads both sets of revisions together.
- Issue reads that already have a database connection can finish while a new workspace waits for one.
- For MCP tool calls still running 30 seconds after the workspace check, server logs show the tool, stage and elapsed time. A later entry can report completion, failure or cancellation.
- Import settings check your running imports one at a time and refresh workspace data when an import finishes. During another person’s import, the page can still refresh the workspace every five seconds.
- After a workspace rename, Flow moves activity history to the new address even when it contains more than 65,000 entries.
- The project update editor stays open if you edit or reopen the update before a save finishes.
- Comments on project updates keep text you type while the previous comment is sending.
- Initiative comments and updates use the newest draft even when saves land in the same millisecond. If you opened a specific draft from Drafts, switching tabs keeps it selected.
- Discarding a comment or update leaves other local drafts and any edits made during deletion in place.
- Discarding a local draft also removes its unchanged copy if another tab moves it into the workspace during confirmation.
- Workers retry temporary connection failures while loading a task and its context at startup.
- Overdue duplicate SLA entries from imports no longer keep later issues from being checked.
- Project comments and updates keep text typed while you post, even if you switch tabs and the post fails. A successful post leaves matching text in the other tab alone and clears only the files you submitted.
- Agent chat keeps separate result cards when a provider repeats a call ID for different reads.
- If you type while Diary deletes an empty entry, Flow starts a new entry for the same day. Retries reuse the same request while the editor stays open.
- Shift-selecting a range of issues skips hidden groups.
- Paged issue lists keep newer edits and removals when a page arrives late and show the newest loaded version across groups. Refreshing totals keeps offscreen selections.
- **Select all in group** counts overlapping rows once and reaches the last issue. It skips issues known to have left the group or stopped matching the filter while pages loaded.
- Changing a status type also updates issues moved into that status during the edit.
- Milestone moves save in order. When the moves finish, the project shows the last confirmed order and keeps additions, renames and deletions made during the save.
- An open cycle list refreshes when Flow detects an issue joining or returning to the cycle.
- Switching between Comment and Update keeps a discarded project draft out of the editor while its first save finishes.
- If the server reports that a draft is missing, autosave can create a new draft with your latest edit.
- If Flow can’t parse the live update cursor and can’t read the current one, it returns HTTP 503 with `Retry-After`.
- Workflow retries skip notifications for removed issues and can continue with actions that do not need the issue.
- Restoring a project that already exists returns HTTP 409. The current project, its updates and the older Trash entry stay unchanged.
- The scheduler starts a team’s first cycle on its next configured weekday. When many cycles end together, Flow can advance teams in smaller groups, even if one team exceeds the work budget on its own.
- When project reminders exceed the memory budget, Flow tries once to check due SLAs separately. Expired Trash cleanup can run independently and logs failed reads.
- Username changes check the complete member directory even when it spans several pages.
- Bulk issue edits can trigger loops. Each loop checks the selected issues that changed in a saved batch. If more than 25 match, that loop skips the whole batch. Run history shows the count in one skipped entry, which does not count toward usage.
- Team channels can receive status notifications even without another chat connection, webhook or loop. For bulk edits, each channel gets up to 10 individual messages per request. Above 10, it gets one summary with the count and links to the first three issues.
- Audit log streams check for stops, address changes and delivery progress before sending each entry.
- Creating an issue in a project can take fewer database reads in large workspaces.
- Chat saves your workspace choice before updating the card, skips linked integrations it can’t read and acknowledges unusable card and reaction callbacks.
- Application webhooks can update known installations while the list is incomplete and issue a first signing key when the count is unavailable. A warning tells you when to repeat the update to confirm the save.
- Restoring an issue keeps a child’s new parent and a customer request’s new issue or project.
- Removing an old issue relation leaves the current parent in place.
- Workspace refreshes pick up names and preferences saved while the page was loading.
- Live updates recheck issue filters, including searches for issues with no subscribers.
- After five minutes, Flow can send application webhooks for recent notifications with the available issue or comment details. This excludes assignments.
- Project lists keep tied results in order across pages and use current statuses during recovery. If a page fails to load, scroll to retry immediately.
- Queued coding messages retry with the same key in the original workspace. Press **Send** to skip a retry delay. After a permanent refusal, the message and files wait for you to press **Send**.
- The coding queue keeps messages saved in other tabs. If browser storage is full, the next change to the queue tries to save waiting messages again.
- Loop settings, audit streams and release filters now work with more than 50 records.
- The sidebar loads drafts in pages of up to 1,000 drafts and 4 MiB each, including on direct links to documents and issues. It keeps earlier pages and retries temporary failures, including on the first background read. Draft changes update the count as you work.
- When initiative summaries are too large to load together, the browser loads the full workspace.
- Team membership changes in large workspaces keep their audit entries even when display names are unavailable.
- Agent chat history opens with the newest conversations and loads older ones as you scroll or search. Arrow Down keeps your place while the next page loads. Chats related to the page you’re on appear first. **Retry** continues from the failed page. Restored chats reappear while history is open.
- Project and document tasks look up the people named in each task so Flow can deliver prompts to apps and workers in large workspaces.
- Loops check existing document content, earlier appends and external sync status before making changes.
- Scheduled and event-triggered loops retry starts after temporary read failures. Scheduled loops first recheck the schedule.
- Workspace deletion checks the purge status before cancellation and retries when it cannot read the list of credentials to remove.
- Migration previews, review comments, status creation and coding prompts can reuse the same request key after an initial read fails.
- Reordering workflow statuses and updating inherited settings lock shared rows in the same order as issue creation.
- Coding session setup stops on temporary storage errors and starts a fresh conversation if the saved archive is damaged.
- Coding change requests keep screenshots even when Flow can’t sign their links.
- Stopping a chat dismisses queued questions. Missing reply text now produces a clear error.
- Agent chats keep saved text and tool results during temporary read failures and can retry when the server is busy.
- Loops and delegated tasks wait for saved run details before deciding whether work has stopped.
- Project reads count each decoded project once against the memory budget, even when readers share a snapshot.
- Managed webhooks stay in place while application details are unavailable.
- Chat commands can retry temporary read failures. Incoming chat and release webhooks can return HTTP 503 when a required lookup fails temporarily.
- Flow checks that migration downloads and personal archives are available before sending them.
- If a migration returns HTTP 207 with a save warning, keep the mappings and check invitations and destination records before retrying.
- Review imports and webhooks check linked accounts before updating reviewers.
- Retried chat replies discard text from interrupted attempts.
- Profile changes, email requests and chat stops report temporary read failures so you can retry.
- After a stop or timeout, workers have up to one minute to report remaining activity.
- Chat workers can reuse a saved tool result when replaying a turn. The same call on a later turn can require a new approval.
- If a worker disconnects after saving a complete answer, Flow can finish the chat run with that answer.
- Internal read retries count once toward the rate limit for the same caller and API key. Client retries count separately.
- Issue submenus keep focus on the control you choose while the menu opens.
- Recent items keep the latest visit when you reopen an item while its previous visit is saving.
- Finishing a bulk edit in an issue list keeps selections you made while the edit was saving.
- Graphs on cycle cards and the cycle detail page refresh when dates or team estimate settings change. The detail graph also refreshes after a confirmed status change. Changing only priority or order leaves it in place. Closing the panel stops new graph requests.
- Bulk estimates in Insights include issues beyond the current page in All issues, team views and My Issues. Flow counts failed updates and keeps those issues selected.
- Issue drafts save custom form answers locally and on the server, even without a title. Drafts keep answers when a field changes type. New issues use only answers that fit the current form.
- Starting another issue for the same team keeps earlier drafts separate. Discarding one keeps the others.
- After a save conflict, Diary keeps your draft. When it can show the newer version alongside it, your next edit saves against that version.
- Diary keeps open entries and drafts when loading fails. It retries when you reconnect, return to the page or change a document.
- Diary loads your entries and visible entries without a creator ID. After a successful load, unrelated document edits no longer trigger a reload.
- Cycle graphs use indexed activity history as soon as a workspace is created.
- Saving a streaming chat reply can update just that conversation.
- Recently deleted loads older items in pages and shows up to 2,000 characters of each title. Restoring an item keeps its full title.
- Agents can post, reply to and edit comments on documents, initiatives and status updates for projects and initiatives.
- On coordinated servers, other edits can proceed while Flow checks links before deleting an issue. Flow rechecks permissions and cancellation before saving.
- Deleting an issue and its sub-issues clears links to them from other issues without counting those issues toward the deletion limit. Flow reuses unchanged links in their original order.
- After a sync request stops unexpectedly, the server frees its reserved memory budget for the next request.
- Issue lists, group counts and Pulse mentions follow the current workspace when an address changes hands.
- Refreshing an issue template preserves your edited description.
- Rapid edits to one issue field stay in order when someone else changes another field.
- Bulk edits in issue lists and the command menu check versions when every selected issue has a usable version and no local edit is pending. Changes to different fields can merge. Queued edits to other fields keep their version checks.
- If a bulk edit conflicts, Flow cancels that request and refreshes the conflicting issues. Issues that no longer match the list leave the selection. Status and estimate edits can span requests, so other requests may still succeed.
- New draft events record the change without including the draft text or form answers.
- Priority changes within a status group can reuse point totals. Flat issue lists skip group totals entirely.
- On one server or several, bulk assignments cause fewer page reloads for people who receive no notification.
- Marking the Inbox as read clears journal entries in batches. Inbox saves no longer lock the in-memory workspace.
- Inbox changes survive simultaneous project replies, reactions and document updates. Read and unread actions apply in order.
- Bulk issue edits save activity and notifications in groups to reduce database calls.
- Large workspaces reuse project data when editing issue titles, searching team documents and updating presence.
- All issues and My Issues load project options when you open the picker and relation counts when you search.
- All issues and My Issues reuse rows after checkbox changes and select a group in one update.
- Issue discussions and Pulse summaries now fetch push devices only for potential recipients.
- On MySQL, issue lists and group counts load faster in large workspaces with shared issues and few sub-issues.
- Teams can reorder shared statuses once issue counts load. If loading times out, choose **Try again**. Moves save in order in the original workspace. A conflict stops the remaining moves and reloads the saved order.
- The first change to shared statuses updates issues in inheriting sub-teams. If the transaction exceeds the size limit, Flow rolls back the whole change and explains how to proceed.
- On PostgreSQL, Inbox pages can load recent notifications without sorting the full notification history.
- Customer merges keep both sets of external IDs and domains. The merge stops if either list would exceed 50 distinct entries. Restored requests follow the surviving customer.
- Cycle capacity, issue templates and notification delivery history report an error when workspace data cannot be loaded.
- Document pages filter by creator ID, icon and title before pagination. New cursors require matching filters. Older cursors still work with the filters they supported.
- During an outage, requests to list identity providers or check workspace access during a refresh can return HTTP 503.
- In large workspaces, you can create and reorder project milestones and comment on projects and initiatives.
- If the database is unavailable, workflow retries and dashboard counts can now return HTTP 503 where clients previously saw 404. You can reuse the request key if reading the previous run fails before the retry starts.
- Bulk copy from paged lists includes full descriptions in Markdown and prompts. On browsers that require it, copying starts during the click. A failed read leaves the clipboard and selection unchanged.
- Project issue lists keep selections across pages and check nested issues against the group shown for their top-level issue. An incomplete update can clear an offscreen selection.
- Adding a subscriber in bulk keeps existing subscribers, including on paged team lists, unless two additions to the same issue overlap. In project issue lists, adding a label keeps other labels except when it replaces a choice in a single-select group.
- Workspaces with paged issues check for local copy updates less often during bursts of remote issue edits.
- Open issues can combine history refreshes for repeated edits by other people. Comment events bypass this delay. If the history refresh fails, you can retry it.
- Meeting changes and joining a workspace by invitation usually skip unrelated issues and comments.
- When the issue’s access check covers a permission change, Flow skips loading unrelated issues and comments.
- Welcome messages, onboarding announcements and coding approval notices skip unrelated issues and comments.
- When an agent deletes a comment on a document, project update or initiative update, Flow skips unrelated issues. For updates, it may still load other visible comments.
- Project charts refresh after status changes with fewer requests. Project totals update after bulk changes outside the loaded pages. Changing an estimate updates the group’s point total.
- Workflow runs and retries usually skip unrelated issue details. An issue ID or identifier conflict can require a full workspace read. Once all workflow workers are upgraded, new workflow issues follow the workspace numbering sequence after deletions.
- Dashboards count each issue and its estimate once per label.
- Dashboards with only issue counts can now calculate totals in the database without loading issue descriptions or discussions.
- Team edits skip unrelated issues and comments. Making a team private checks only its issues for nonmember assignees and subscribers.
- Customer merges within the record limits skip unrelated issues and comments when customer requests cover the project links.
- Coding sessions started with a team-limited API key recognize edit access inherited from a parent issue on another team.
- Webhook tests and redeliveries report delivery lookup failures.
- Developer token requests stop on database read errors and can replace an unreadable saved token.
- Workspace, identity provider, integration, OAuth app and webhook settings load less issue and comment data.
- Reopening a comment or update draft shows the latest saved text unless you have unsaved edits. This also applies when you return to a linked project draft.
- When you save SLA rules, Flow checks current label names and statuses and can use the priority index for priority-only filters. An enabled rule without filters can require checking every issue.
- Coding session starts and availability checks usually skip unrelated issue details. Before filtering by team, Flow can load issues for up to 30 recent sessions.
- Starting a coding session from a review follows the review page’s lookup order, checking the exact ID before the slug.
- Looking up an issue by a previous identifier now reads the current record from storage.
- When project progress changes during issue creation, Flow can refresh the workspace again before checking access and saving the issue.
- During a refresh, browsers can load issue context, related issues, unfiltered semantic search pages, project updates and history, and coding status.
- Selected public MCP read tools, including issue lists and issue details, share one minute for queueing and execution after the workspace freshness check. Logs distinguish a busy queue from a timeout during execution. In either case, the client can retry.
- MCP tools now load less workspace data when listing issues or opening an issue.
- Flow can check project details and visibility together during a refresh. A project detail request can retry once if permissions change. A busy response after that retry keeps the original rate limit headers and tells the caller how long to wait.
- Browsers can open or resume live updates for paged issue lists during a refresh, including live summaries. Flow checks the workspace and access before replay from a numeric cursor. Older event IDs still wait.
- Replaying a workspace preferences update starts a refresh when the server is behind.
- During a refresh, signed-in browsers can load Inbox and its unread badge, Pulse counts and capabilities, drafts, project lists and summaries, issue details and visibility, issue tasks, coding sessions and agent status.
- Presence, Recents, viewer details, API keys and workspace access checks can also continue during a refresh.
- Some chat connection updates and audit entries for linked code hosting accounts are less likely to delay issue edits.
- When you open a workspace with paged issues, Flow scans the review and release lists fewer times to check favorites and subscriptions.
- After a successful reconnect refresh, Inbox resumes an interrupted request for the next page if one is available.
- Shared dashboards check the link before loading widgets. Sign-in discovery, incoming email and integration callbacks now look up only the workspace details they need.
- Opening an invite link no longer loads workspace issues, comments, projects or documents for the preview.
- Agent tasks on projects, documents and coding environments skip unrelated issue details and report a busy server when read capacity runs out.
- Syncing a review or reporting a deploy preview skips unrelated issues and comments.
- Flow skips unrelated issues and comments when you open, edit or submit a review, post a comment or resolve a thread. Edits count each linked issue once. Many distinct links can still require a full workspace read.
- Capacity estimates for a visible cycle use its team’s history.
- Template lists and notification history load fewer records for signed-in browser users.
- Posting a comment clears its unchanged local draft even when the last save reply was lost.
- Draft cards show the newer copy even for saves within one millisecond.
- Create Issue checks the saved draft revision on Discard and keeps your edits open if the draft has changed.
- Discard and Discard all check that each loop is still a draft when the server deletes it.
- Creating document, project or initiative reminders and attaching files to initiative comments now skip unrelated issues. Notification retries also skip them when the delivery is found by its row ID.
- Desktop notifications are less likely to delay other edits in large workspaces. Flow also acknowledges desktop notifications whose delivery IDs changed during migration.
- Restoring a project or initiative keeps its remaining labels and skips labels deleted or changed to another type while it was in Trash.
- Chat retries reading saved changes for Undo and keeps the tool result if the changes remain unavailable.
- Importing the same bundle twice keeps each initiative’s comments and replies together.
- Flow checks for cancellation before accepting a worker’s final answer for a loop run.
- A loop keeps its final answer when an earlier request finishes late.
- After you archive or delete the last overdue project update reminder, Flow stops reloading the workspace for it every minute.
- If a project update moves to another overdue date, you get a new reminder even if a teammate kept the previous one.
- A loop no longer shows a provider error when confirmation of a saved answer is lost.
- On the Drafts page, Discard and Discard all check the displayed revisions of saved drafts, excluding loops.
- The Team submenu keeps focus on a team you move to after the first row.
- If you move to another field while Create Issue opens, focus stays there.
- When SQLite stays busy, writes return a temporary error after one lock wait. You can retry once the server confirms the change was not saved.
- Bundle imports preserve the order of each sub-initiative’s parents and skip parents missing from the bundle.
- Bundle imports keep replies with their parent comments on projects, project updates and initiative updates.
- The paged Inbox and its unread badge refresh when the browser comes back online.
- Flow checks for archived project update reminders again before sending email or a digest.
- Before sending an immediate email, Flow checks that the notification still exists and that a newer email hasn’t replaced the queued one.
- The project update editor gets focus when it opens. Adding a source link to a customer request keeps focus in the URL field.
- On initiatives, switching between Comment and Update refreshes drafts you haven’t edited here. Posting in one tab keeps the text in the other, even if it matches.
- When Restore fails in an Agent chat, the card no longer repeats the earlier Undo message.
- More passkey, connector, upload, update and save conflict messages appear in Chinese.
- If one reply times out waiting for a worker, you can still approve another reply in the same chat.
- Workflow retries can run with less memory when the same workflow has a long history.
- Before erasing a member’s data, admins now see where written names can remain and who can still read them.
- For erasures made from this version onward, realtime notices refresh members’ pages and show the person’s ID only to workspace admins and owners.
- Create Issue keeps saving as you type, even in a team with an older draft. When you switch teams, Flow preserves the other team’s draft and remembers your choice. If storage fills up during the move, saving, submitting or discarding clears only the original draft.
- Create Issue stays open if you edit a draft while it saves or if discarding a saved draft fails.
- Discarding from an old Drafts card keeps newer local edits, including changes saved in another tab during confirmation.
- Refreshing a release pipeline keeps the name you’re typing. You can change it back while a rename is saving. Flow trims leading and trailing spaces on save.
- Loop workers retry streaming updates when the server temporarily cannot read a run.
- When a worker restarts a loop that made no changes, history records the restart. The new attempt starts with fresh steps, output, summary and tool count. Retrying a follow-up clears only that reply’s progress.
- If a batch stops early, the agent’s report and audit log count each requested sub-issue once when Flow confirms its deletion with the parent.
- On MySQL and PostgreSQL, Flow rechecks which documents are attached to an issue before moving it to a suggested team in triage.
- On MySQL and PostgreSQL, Flow waits for conflicting edits to the suggested project before locking the issue.
- If the workspace URL changes while you accept a project suggestion, Flow may ask you to retry.
- Direct chat now checks the destination workspace again when saving a conversation.
- Chat approvals now apply only to the reply and actions you reviewed, including after a worker restart.
- In worker mode, Flow saves the resumed chat run together with earlier tool results and the call count. Repeated attempts to resume the same reply reuse that run.
- Retries after approval preserve earlier results and count pre-approval calls toward the same limit. Chat also keeps earlier Undo cards.
- Stop targets the original agent reply by message ID, even across servers when coordination is available. If a stop request is sent without a reply ID, Stop can reach a later reply. Actions already in progress can finish.
- With bounded metadata, Flow can defer an email or digest entry when memory is short and prepare other mail. Deferral preserves the attempt count and retry time.
- While a server catches up, issue edits check current push subscriptions and SLA status before sending notifications.
- When you edit a comment, issue or document, mentions of people whose data was erased still say “Deleted user”.
- Changing issue properties while attachments upload no longer puts the created issue back in Drafts.
- Create Issue keeps edits made during upload. Sub-issue text and attachments lock while saving. If creating a sub-issue fails, an open picker keeps its search and focus. After creating an issue or sub-issue, Flow reports any failure to link the issue, upload attachments or discard the draft.
- Project update reminders follow each recipient and due date. Changing to a different overdue date gives you a new reminder even if you deleted the previous one. Switching back restores reminders Flow archived for the schedule change without resending them. Reminders you archived or deleted stay out of your inbox for that date. Deleted reminders also stay out of email. Some older reminders may stay until dismissed.
- Recents now checks your access to an archived document before recording a visit.
- Live document edits can continue while Flow clears updates for a different document on MySQL.
- Admin settings tell you when to refresh the invitation or member list. They highlight provider, domain or team key fields that need fixing and show errors when a webhook toggle fails.
- If an identity provider changes during verification, the API returns HTTP 409. Verify the provider again.
- Issue comments autosave even while the draft list loads. An earlier comment fills an untouched composer. If you start typing first, Flow saves your new comment separately. You can find both in Drafts.
- Before upgrading from a shared coding queue or going back to one, copy waiting messages and keep their files. The shared and per-account queues cannot send each other’s messages. Resend a message with its files only if it’s missing from both the conversation and the waiting queue.
- [Upgrade from an earlier version](docs/bounded-metadata-activation.md#upgrade-from-an-earlier-version) requires downtime. Pause traffic and scheduled jobs. Drain agent workers while the old API is available. Stop all servers and other writers, then back up the database, uploads and offloaded content together.
- With Helm, disable autoscaling, scale to zero and wait for all pods to exit. Use `Recreate` for both upgrades and rollbacks.
- A YAML null under `server.env` now leaves the variable unset in the file, so its usual default or environment value applies.
- Check MySQL triggers before startup. For application capture, [remove any old journal triggers](docs/bounded-metadata-activation.md#mysql-without-trigger-authority) first.
- On startup, Flow checks the PostgreSQL index for projects that link to documents. If Flow cannot create it, document saves still work and Flow logs a warning.
- From v0.1.0, check migrations 53–55 and, on MySQL, 58. PostgreSQL rebuilds search data once and resumes interrupted work.
- Start one server, wait for `/api/health` to return 200 and verify the data. Keep SQLite at one server. Start any remaining servers, then matching workers and jobs. In worker mode, check that an agent reply finishes before restoring traffic.
- [Rolling back](docs/bounded-metadata-activation.md#roll-back) loses changes made since the backup. Drain workers and stop all servers before restoring the matching backup. If you use Redis, give all servers the same unused [cache prefix](docs/bounded-metadata-activation.md#caches-after-a-restore) before startup. Copy unsent drafts and edits, close all Flow tabs and clear site data on each device before signing back in.

- After a reconnect or when opening an invite link, Flow now keeps loading new workspaces if another workspace is deleted during the refresh.
- Release edits and reorders now check shared issue links once per reader and use the server’s memory budget.
- Scheduled loops now start only after Flow saves the next run time for that occurrence.
- Coding sessions hold your answer until the turn that asked the question finishes.
- Coding sessions keep the current prompt available when the runner retries delivery.
- When several requests restart the same finished coding session, only one can change the queue. Start over uses the first prompt even if an earlier restart is queued.
- Queued coding messages stay on this device when your session expires or someone else signs in. Signing out clears your queues and older queues without a recorded owner. If Flow cannot identify the account signing out, it clears every coding queue on this device.
- SLA webhook retries now show erased issue creators and assignees as “Deleted user”.
- Older issue webhooks now omit deleted labels and workspace label counts from issues embedded in comment actions.
- Scheduled webhook checks retry on the next minute’s pass.
- Deleting several documents now stops if you sign out or switch accounts.
- Moving a document removes its link from the previous project even if that project was renamed more recently. Open project overviews show documents as they move in or out.
- When you reopen a document and start saving a new title, Flow skips a late retry of the earlier title.
- The workspace shows the last saved document title. If your next edit fails, the editor keeps your draft and warning so you can retry.
- Leaving an untouched document title field shows the latest rename. If someone else renames the document after a failed save, your draft stays visible until you edit it again or leave the page.
- Your own later rename or version restore replaces a document title that failed to save. After a refused save, leave the title field to retry.
- Documents keep oversized edits locally and show a size warning until you undo the edit or remove enough text to resume saving.
- Restoring a document from Trash resumes saving acknowledged text edits. Some may appear after the document reopens. Earlier edits preserve newer revisions. If the author’s data was erased before Flow applies an edit, the revision credits “Deleted user”.
- New labels, customers and batch issue edits update lists only in the workspace and account that started the action.
- Release pipeline settings keep the latest edit when you sign out.
- Create Issue closes and clears its prefilled fields when you change accounts or workspaces.
- For new issues and sub-issues, Flow uploads attachments, adds links, updates lists and clears drafts only in the original workspace and session.
- Project and initiative updates and customer requests now upload files and refresh lists only in the workspace and session where you submitted them.
- Retrying an upload in the same customer request form keeps the saved customer, request and linked issue or project. Only remaining files upload again. When editing a request, Flow uploads attachments before closing the form.
- A failed attachment upload leaves a posted project or initiative update in place without duplicating it.
- Pulse keeps your new edits when a previous update finishes uploading attachments.
- Posting a comment or update clears the matching local draft even if server cleanup fails. If Flow knows the draft ID, it hides the sent draft when you reload the same tab.
- If the first save of a draft goes unconfirmed, Flow retries temporary errors while looking up the draft to delete.
- Local issue drafts keep titles, descriptions and custom form answers across account switches and session expiry. Edits to server drafts are excluded.
- Signing out cancels local issue draft saves across tabs and clears that account’s local issue drafts, or all of them if the account is unknown.
- Local issue, comment and update drafts stay with their author and workspace through renames. Older drafts stay on this device until Flow identifies the workspace. Saving, sending or discarding a draft clears unchanged older copies.
- Retrying a comment edit after reconnecting a chat group now reuses the original reply ID in the same thread.
- Chat counts each batch as one tool step. Each recorded issue deletion has its own Undo and Restore results, including in batches the server runs directly.
- In worker mode, chat replies show Undo cards even for changes made after the first 1,000 in a run.
- After a partial Undo, Restore reapplies only the fields Undo changed. If Restore recreates an item, check for later edits from the same reply. The card can group edits that Restore does not reapply.
- On a shared device, sign in first with the account that wrote the drafts. The first verified account can receive older drafts without an author. If copying fails, that account can still read unchanged originals when the browser can record which copies remain. Flow retries at that account’s next startup.
- Chat explains each Undo or Restore conflict beside the affected step, even when other steps succeed. If the workspace is temporarily unavailable, the step shows “Not saved” and you can retry.
- Chat retries the destination check for pending approval cards after a temporary lookup failure.
- Editing or retrying a chat message now requests a stop for any saved streaming reply it replaces. That reply stays out of the chat when it finishes.
- Flow removes a chat’s runs and change history after purging the chat. If cleanup stops early, records can remain until personal data erasure. Erasure also covers previously purged chats.
- Personal chat notifications wait longer between retries when sending cannot start. They use a shorter delay if a longer one would miss the deadline. Oversized notifications follow the usual retry limit.
- Replacing a large issue description now leaves more memory for saving the previous text in issue history.
- Issue attachments now show “Deleted user” after the creator’s personal data is erased. Leaving the workspace keeps the original credit.
- Cleanup continues through expired personal data archives and retries failed deletions on the next pass.
- Labels inside issues omit workspace-wide counts. Shared issue links skip those counts. Label previews use the label directory and show zero when the count is known.
- Flow checks for workspace changes before caching chat settings, issue counts and workspace size estimates.
- If email verification fails to save, you can reuse the link until it expires.
- Triage retries recalculate suggestions from the original candidates.
- A replacement worker’s reply keeps its progress while the previous attempt finishes recovery.
- Chat waits for the worker to finish when the server is temporarily unable to check a reply.
- Chat can resume from a saved approval after a restart or when you answer as the worker pauses. Each run checks only its own approvals.
- Agent runs now report when access to the session ends while the worker is loading it.
- The online list now removes people whose connections expired while someone was joining.
- Search fields in the project dependency picker, label menus and Inbox snooze menu keep focus on the field or option you move to, even outside a menu.
- Opening Time in status or Release quickly no longer closes the submenu.
- Large scheduled notification workflows can now save their last run and advance to the next scheduled time. Retrying a scheduled workflow leaves the last and next regular run times unchanged, even if the next run is due.
- After a workflow creates a follow-up issue, later steps still update the original issue’s priority, assignee and labels.
- Each manual or scheduled workflow run gets its own retry allowance. If you lower the limit to two attempts, older runs keep their pending first retry. For older retries without a separate count, Flow uses the attempt number shown in Run history.
- If issue creation triggered a workflow, the first retry is manual. Retries skip matching completed actions even after reordering. Retrying a run that already succeeded returns HTTP 409.
- For runs without an occurrence ID, Flow automatically retries only the workflow’s latest run and checks that it targets the same issue.
- If an older run recorded only action types and positions, Flow stops for review when it cannot confirm the workflow is unchanged. Runs without completion records may repeat actions.
- Sign-out finishes any required account check before saving queued edits or retrying drafts. If sign-out fails, Flow shows an error so you can try again.
- Sign-out tries to save open issue titles and descriptions in this tab. Save edits in other tabs first. Flow also tries to send queued issue edits from this browser and retries drafts that failed offline.
- Sign-out waits for draft cleanup when you empty an issue comment or post a comment or update on a project or initiative.
- Flow asks before discarding unsaved changes, including offline edits it cannot check. Signing out also signs you out of other tabs.
- After an issue title conflict, leaving the field shows the saved title and offers your edit for download. If you edit the title while the sign-out request is pending, you can download it when you return. If storage is full, download the recovered title before closing or reloading this tab.
- This device keeps up to 500 characters per issue for the 20 most recent title recoveries, even after sign-out. Saving a title clears its stored copy across tabs. Copies held only in memory stay in their own tab. Deleting your account clears your copies.
- If the sign-out request times out, saves resume and you can retry or cancel. Canceling sign-out resumes workspace loading, including after a timeout.
- Switching workspaces keeps queued favorites, issue edits, team pins, integration authorization, document actions and release-note deletions in the original workspace. Each workspace tracks issue versions separately. Coding attachments upload to the workspace where you picked them, even if you switch while an image resizes.
- Signing out stops pending follow-up changes to team pins and release notes.
- Create loop waits up to five seconds for a draft save. During that wait, Cancel saves the latest edits as a draft.
- When you leave a page, Flow tries to save the latest loop draft, submitted pipeline stages, release notes template and document title. Flow retries release notes with the original creation key and keeps local issue and agent drafts.
- On busy servers, opening drafts, deleting many items at once, and repeating a save after a conflict are less likely to stall while requests wait for each other.
- Choosing System preference now takes precedence over a cached light or dark theme on another device.
- When saving a theme change, clients can use the saved value `Follow system` as `expectedInterfaceTheme`.
- Retrying an interrupted connector registration keeps its ID if you leave the settings unchanged or correct only a header value. Changing registration details, such as the address, or retrying after an explicit refusal can start a new registration.
- Flow confirms that connector headers were saved before closing the dialog. If you remove the last custom header before retrying, Flow clears it.
- Notification emails check whether to hide details as each message is composed, including in older workspaces.
- Digests skip entries removed or refreshed during delivery without charging an extra attempt.
- Digests retry missing reviews separately so other notifications can go out on time.
- Long mail server replies no longer delay later notifications. Delivery errors keep the beginning of the message.
- You can delete a document by a unique title starting with `document_` unless it matches a document ID in the workspace. Flow checks live and deleted documents, including those outside your teams. Restoring by ID selects the deleted document even if a live title matches.
- Agent Undo and Restore now check for newer edits before saving changes to a saved view.
- Agent Undo and Restore are available after the reply finishes. They check recorded IDs and report each requested step. Undoing issue creation keeps sub-issues as separate issues. Restore asks you to check an unconfirmed creation before trying again.
- New sessions honor the 90-day setting from sign-in. Shorter workspace limits still apply. The first sign-in that creates an account through an identity provider lasts 30 days, later ones follow the setting.
- You can set a dismissed issue reminder again for the same time.
- Newly queued chat replies stop if the destination address no longer belongs to the original workspace. Older replies without a workspace ID keep their previous delivery behavior.
- When a worker resumes a chat reply, the card shows the answer to the original message or says “Stopped” if an edit removed it.
- After an interrupted round, personal messages, direct replies and other chat jobs take turns going first.
- Personal chat notifications allow up to eight send attempts. If a temporary database error occurs before sending and Flow can save a new delivery time, the delay does not count as an attempt.
- Personal chat notifications check the account link before each send and leave disconnected accounts unlinked.
- Issue filters use the creator ID for exact matches and to check whether the creator is set, even when a display name remains.
- Agents check the current run attempt and record possible writes before calling tools.
- Agents retry brief startup failures and report when they cannot start a run.
- Waiting for a queued run no longer cuts short the time an agent has to start it.
- Running agents can keep working through brief heartbeat interruptions.
- Before accepting tool calls or saving or clearing session state, the server checks that the worker still owns the run and verifies the attempt number if supplied. Older workers omit it.
- Flow reports temporary database failures when you add or edit an email intake address.
- New comments continue in the same issue thread after a group reconnects to the team.
- Chat cards and queued replies check for comment edits and deletions before sending. Queued replies use the latest text and skip issues the group can no longer see.
- Webhook deliveries follow the workspace when its URL changes and keep the same delivery ID when retrying temporary database failures.
- When Flow removes a revoked application’s webhook, it cancels pending and retrying events except lifecycle notices and queues the revocation notice in the same transaction. A new installation keeps its own queued events.
- Review imports check the workspace before claiming work or saving results after a URL change.
- Application webhooks follow the original workspace when its URL changes, even if another workspace takes the old URL. They also refresh after an unconfirmed member role change.
- Deleting a project clears its dependencies and relations. In paged lists, deleting an active project reduces its label counts once. Deleting an archived project leaves counts unchanged. A late deletion notice carrying a restored project reloads the list and counts.
- Issue filters and loop output analysis distinguish temporary role lookup failures from policy refusals.
- Invitation preview, acceptance and resend report temporary database lookup failures.
- Provider linking distinguishes unavailable account checks and unconfirmed writes from invalid sessions.
- If Flow temporarily can’t check access to a saved create result, it returns 503 with `Retry-After`. Wait that many seconds and retry with the same `Idempotency-Key`.
- Creating a child issue reports a temporary failure when Flow cannot check its parent.
- Issue edits, reactions, attachments and deletions report temporary membership lookup failures separately from access refusals.
- A keyed issue creation can be retried if the database connection fails before the transaction starts.
- Provider sign-in waits for a directory ownership check before applying a workspace role.
- First sign-in saves the new account and its provider identity together, including when the provider supplies no email.
- If Flow cannot load your workspace memberships during sign-in, try again. For a new account, this lets Flow apply your identity provider’s role.
- Slow MCP request logs and traces show the call count and the longest call’s tool and error category. Queue waits, workspace waits and execution have separate timings.
- The `mcp request failed` warning gives the tool and cause for some authenticated requests that fail before the tool runs.
- Agent run logs now record a count of new connector notices. You can read the full text in the run.
- Creating a coding environment saves all its secrets in the same transaction. If a lock timeout rolls it back, you can retry with the same repository and idempotency key.
- Signing in again while a workspace is being renamed is less likely to stall.
- In `GET /api/workspace/audit-log`, a deletion in an agent’s batch can have `result` and `metadata.status` set to `unconfirmed`. Check the item before trying again.
- For API keys limited to selected teams, `GET /api/releases` lists and counts only issues the key can read. This applies to both the array and paginated responses. If Flow is too busy to check, it can return 503.
- `POST /api/initiatives` and `PATCH /api/initiatives/{id}` keep only the first occurrence of each project ID in `projectIds`.
- Release edits keep unseen project and issue links and show only the links you can read. Initiatives keep links to deleted projects that still name them while at least one live project remains.
- On a single SQLite server, Flow can skip a second check for webhooks, team notifications and loops if none were set up when a comment was saved. In that case, any you add afterward won’t receive that comment.
- On busy SQLite servers, posting a comment takes fewer retries when someone edits a different issue.
- Scheduled workflows stay enabled between leap days and retry failed runs as usual. Reminders that already ran for a date are not sent again.
- On PostgreSQL, projects with a legacy lead or creator ID containing a null character keep the saved display name and open normally.
- Labels and label groups whose IDs contain a slash can be deleted through the API, including labels ending in `/default-favorites`.
- With sign-in disabled, live document edits continue after unrelated workspace changes.
- When a workspace takes a previously used URL, Flow refreshes its issue counts and chat settings.
- Agent runs and triage suggestions can retry when Flow temporarily cannot check workspace roles.
- Saved changes, workspace renames and confirmed issue and document deletions show as successful even if releasing the workspace lock fails.
- Open editors catch up on changes from other servers after a connection interruption.
- Open editors keep unsent edits during database shutdowns. Checkpoint failures report the outage.
- If a connection drops during a save, Flow tells you when the change may already be saved.
- If Flow cannot confirm an earlier document edit, document tools tell you when your save, deletion or restore did not run. You can retry the save with the same key.
- Flow checks for interrupted imports at startup and every ten minutes. Longer checks continue one page per minute, revisiting older jobs even as new imports arrive. Flow waits longer between retries if a check fails. After 35 minutes without an update, the next check marks a running import as failed. You can retry with the original upload.
- Retries for a final chat reply stop after a permanent refusal or the eighth delivery attempt. Streaming updates share a delivery attempt. When a reply fails permanently, the next message can use the thread immediately.
- A replacement issue thread keeps waiting comments while the original link between the group and the team is active and the delivery window is open.
- Immediate email stops retrying when Flow confirms the notification is gone.
- You can reuse an idempotency key after a temporary failure during access checks, document decoding or upload and signing setup.
- Notification emails and digests wait for manual retry when the mail server explicitly reports a permanent recipient or content error.
- Notification emails and digests make up to eight attempts per update, including access checks and temporary mail failures. A manual retry starts a fresh set of up to eight attempts.
- Forced sign-in stops if Flow cannot end the previous sessions.
- When you remove the last item in a list, items added at the same time on another server stay visible.
- If a workspace has [duplicate team IDs](docs/bounded-metadata-activation.md#duplicate-team-ids), Flow stops before changing data at startup. The log gives the workspace key, repeated ID and count on startup or reload.
- Agent chat shows which fields Undo or Restore left unchanged. If Flow can’t confirm a change, it asks you to check it first. Repeating the whole reply stops at the same saved warning.
- Opening a document just as someone saves it no longer fails to add it to your recently viewed items.
- Password sign-in checks that the password is still current when the session starts.
- If two password changes overlap, only the first to update the current password succeeds.
- Sign-in checks that the account is still active when the session starts.
- Busy servers can now pick up changes from other servers between local saves. Servers that refresh workspaces locally can also catch up in the background after overlapping saves.
- When an app creates a project or changes a project link, Flow checks that the workspace where you registered the app still exists. If the registration changes during the check, Flow checks again.
- Batch issue edits check the full chain of parents before moving an issue.
- Saving a release checks that it still exists before recording the edit.
- Deletes retry when a listed record disappears before the final check.
- When deleting a workflow status moves issues to a different status type, Flow refreshes progress for the affected projects.
- Project history now refreshes when a workflow status changes type or a team’s issues are permanently deleted.
- Release and pipeline saves check current positions, and reordering returns each item once even after a retry.
- If a parent issue changes or disappears while Flow reads it for a comment, Flow can retry the save.
- When you delete a label, Flow checks again for new projects and initiatives that use it and removes it from them too.
- When you reuse a deleted workspace’s URL, project label counts reflect only the new workspace.
- Releases still appear in search after a linked project is deleted.
- When you edit a recurring issue’s schedule, Flow uses the team’s latest time zone even if the server missed the change.
- Priority changes use the latest cycle settings, deadline rules and triage settings. Changes to unrelated projects or other teams’ rules no longer force a retry.
- In older workspaces, you can save changes to projects or cycles alongside changes to label counts or team defaults without a false conflict.
- Chat reuses the issue’s existing Ask even while the server catches up on workspace changes.
- If a server misses a workspace update, Flow reloads the workspace even if it appears up to date. This also works on SQLite.
- On standalone SQLite servers, Flow can start saving comments, projects and documents even when searches use every available search connection.
- On standalone SQLite servers, Flow gives edits priority over waiting background tasks. If an edit waits too long, Flow tells you when to retry.
- If the database is busy, Flow retries requests to prepare or start uploads and, on SQLite, to create issues or comments. If it stays busy, the API tells you when to retry.
- When favorite changes overlap, Flow retries a change the database rolled back. If Flow can't confirm the save, the API returns 503 without asking you to retry.
- When a database lock interrupts a save, the API returns 503. It tells you when to retry only if it can confirm the whole change was refused or rolled back.
- When you delete several items at once, Flow reports each result separately. If Flow can’t confirm a deletion, the agent asks you to check the item before trying again.
- When a request for account settings stops early, Flow frees the memory it reserved for that request.
- If Flow can’t confirm that an upload finished, the API now returns 503 instead of 409. Flow keeps the file.
- Each server checks the workspace’s Loops setting and the latest loop definition before an event starts a run. For project and cycle changes, Flow uses the current team assignments.
- When you create an issue, Flow can report an unknown status without waiting for other saves. It still reports a missing title or an archived team first.
- You can unsubscribe from a comment thread even if someone else changes their subscription at the same time.
- When you list issues or projects, the API returns 404 if the workspace key doesn’t match the saved capitalization.
- Open documents keep their last confirmed sharing details while you reconnect. The editor applies any new restrictions as soon as it refreshes.
- If permissions change during a refresh, Flow retries interrupted updates and uses the latest successful refresh for your navigation menu.
- After Flow issues an OAuth access token, you can keep using the workspace while the server loads the new token.
- Flow checks that your session is still valid before saving your personal settings.
- Saving personal settings no longer moves your reading position backward in Pulse.
- Flow checks your settings again if a save finishes during a refresh. Account settings show saved values and the usual defaults while the server catches up.
- Before retrying a Pulse summary, Flow checks your latest notification preferences and which updates the summary already covered.
- Sending a new digest leaves the delivery status of earlier digests unchanged.
- When you undo an import, Flow keeps issues you added later. It clears their links to projects, milestones and cycles removed in the process.
- When you create or edit an issue, Flow checks that the cycle an automation chose is still available.
- If someone deleted the project, Flow reports a validation error when you create an issue from a template or accept a triage suggestion.
- A new unread entry for the same activity now appears live after you read or archive the previous entry.
- Live Inbox updates stay connected when other notifications change. Flow checks your access before each delivery.
- Flow applies pending changes before saving a document’s title or text. If another edit arrives while Flow retries the save, it reports a conflict.
- When an app uses a tool on your behalf, Flow checks both your access and the teams the app can currently access.
- If the database is busy during external sign-in, Flow asks you to retry and leaves the attempt out of the failed sign-in log.
- Flow rechecks access if permissions change while you search, open your Inbox or update an issue discussion. If permissions keep changing and you still have access, the API can return 503 with `Retry-After`.
- Live updates for issue comments include the comment ID if you can read the issue.
- You can run a loop again as soon as its previous run shows as finished.
- Saving your time zone on a first visit keeps the Members page open and preserves what you typed in search.
- Updating an initiative’s project list takes less time in large workspaces when its labels stay the same.
- Account settings, profiles and notifications use your last active workspace when you haven’t selected one.
- Suspended members stay suspended at sign-in and when using invite links. Suspended applications cannot get new tokens with client credentials.
- Signing in through a workspace’s identity provider only enrols you in that workspace.
- Directory sync now processes large group additions and removals in batches.
- Project lists count the active issues you can open in each project.
- You can load your account and create a workspace while the server catches up on changes to your current workspace.
- Tool calls stop waiting when the server is busy. If a change was refused before it was saved, you can retry with the same key.
- Uploaded files stay available when saving finishes but the server misses the confirmation.
- Open editors retry at different times when the server is busy and keep unsent edits until they reconnect.
- Agent chats can refer to documents with a long history or a large body.
- Issues whose agent session is finished no longer appear under “Agents waiting for input” in large workspaces.
- Requests that wait for new work no longer count as slow. The time they spend working still does.
- When a Pulse summary is due, Flow checks for updates and time zone changes saved on other servers. If the check fails, scheduled loops still run.
- The API now recognizes personal settings and workspace preferences regardless of capitalization, including nested fields. It rejects updates that use two spellings of the same field.
- When team permissions change in quick succession, Flow pauses briefly before checking access again so team requests are less likely to fail.
- The server checks for interrupted notification emails once a minute and marks them failed for manual retry. Check whether the message arrived before retrying. The server limits each SMTP send to 45 seconds.
- While sending mail, the server queues requests for immediate email from other workspaces and handles them in order.
- When a notification changes during an email send, the latest update keeps its own delivery result and retry time.
- A new update set for immediate email no longer waits for an earlier digest or retry.
- Issue and comment edits preserve your Inbox changes and delivery progress on notifications they leave untouched. If you read, archive or delete a notification, a later edit in the same activity can appear as unread again.
- Workspace permissions on a document now check both the teams the reader can see and the access rules of its linked teams.
- If a document links to an archived team through a project or issue, restore the team first, even if the document also links to it directly. Separate grants still apply.
- Administrators outside an archived private team need a separate grant to read its documents, including in the trash. Membership in an archived team no longer grants editing rights.
- For team-scoped keys, only team grants in scope count toward the editing role. Reads are unchanged. When owners save a workspace document without edits, the receipt confirms that nothing changed.
- Administrators outside a private team need the appropriate permission to edit, comment on, share, restore or delete its documents. A view grant stays view-only.
- Project lists load faster while the server catches up with recent workspace changes.

- Workspace exports resume after an interruption. If an export still fails, you can retry it.
- A password reset link works until the new password is saved and can be used only once.
- Workspace deletion expires existing personal exports and keeps requests made after the workspace leaves the catalog.
- You can retry an interrupted erasure to finish removing personal data.
- Searches that finish after account deletion leave no new history. Storage maintenance removes archives from exports that finish during deletion.
- Directory suspensions and removals check that the directory’s workspace keeps an active owner or admin. Account deletion checks every workspace.
- Guests can accept a higher role. Suspended members who return by invitation get the invited role.
- Suspending, removing or deleting someone cancels their pending invitations in that workspace. Admins can invite suspended members back once directory management is turned off.
- The directory waits for activation before inviting an existing account. It saves the account, profile, membership and any invitation together before sending email.
- Directory updates check that the workspace still exists and that people added to a group still belong to its directory.
- Directory group updates now match the same account IDs as directory user lookups. External IDs still require an exact match.
- Directory group audits show the members and roles each update actually changed, including changes made after a role mapping is edited.
- When you accept an invitation, you join the workspace. Of the invited teams, you join only those the sender can still add you to. A guest invitation from a person stays pending if none of its teams are available. Guests invited by the directory can join before their teams sync.
- Only active workspace owners and admins can send or resend invitations for either role. We check the sender’s role again when the invitation is accepted. Resends also follow current team, guest and email domain rules.
- For team-limited API keys, Flow applies the same document permissions to links in projects and initiatives.
- Live updates and local issue sync keep their place when a workspace changes its address.
- Live editors stay connected when permissions change on another document. If a save takes too long or the workspace is temporarily unavailable, the editor reconnects and resumes syncing.
- Issue edits now start sending immediate notification emails as soon as the edit is saved.
- Directory group sync adds members to parent teams. Leaving the group keeps those parent memberships.
- Re-adding someone to a sub-team checks its current parents. When a guest becomes a member or a suspended member returns, they also join the current parents of their existing teams.
- On MySQL, removing someone from a workspace no longer blocks updates to other people’s Inbox items.
- Flow checks the exact document address when saving a document or loading its contents.
- Flow retries workspace renames and bulk Inbox updates after conflicting edits. It also retries issue deletions if workspace access changes.
- Flow retries sign-in and sign-out when workspace changes briefly block them. It also retries sign-out after a database conflict.
- After you switch teams or filters, the Projects list ignores results and errors from your previous selection.
- The Projects list keeps your saved summary during a refresh and checks for newer edits if the text differs. Removing a linked document no longer interrupts the summary or access checks.
- A sole workspace owner can switch to the administrator role.
- Erasing a workspace member checks that another active administrator will remain.
- New members managed by the directory join with their current directory role, including group assignments. Existing managed members keep their role.
- A recorded suspension takes precedence over an earlier invitation.
- Invitations can be accepted once. Flow checks that the invitation is still open and has not expired before saving changes.
- When a team is moving, accepting an invitation can ask you to try again and leaves the invitation available.
- Directory changes apply group roles to profiles and assign new administrators before changing the last administrator’s role. Once provisioning is off or all directory tokens are revoked, adding or restoring another administrator leaves manually assigned roles in place.
- Issue views offer Try again when loading fails and show progress while a new read runs.
- Workspaces and issue lists load in background tabs. After a failure they wait for a visible tab and follow the server’s retry delay. Retry shows loading progress again.
- During an outage, issue reads retry after 30 seconds and then once a minute. They keep completed pages and respect longer server delays.
- Signing out cancels pending reads and clears workspace retry counts.
- Issue lists and totals clear immediately when access changes or the workspace resets.
- Realtime connections allow 90 seconds for the first event and resume from the last applied change after sleep.
- Realtime connections send streaming headers only when the first event is ready.
- Issue lists and summaries show the existing error after three failed attempts and keep trying while the tab is visible.
- When the server shuts down during a realtime connection attempt, it tells the client when to try again.
- Issue lists and counts keep their current results and retry when the server is temporarily busy.
- Workspaces keep trying to load after a temporary outage and try again when you return to the tab or reconnect.
- Tabs reconnect together if the realtime stream goes quiet before the first keepalive.
- If sign-in expires or access ends while live updates are connecting, the server returns a 401 or 403 error. If the server cannot read the latest change, it returns 503 with a retry delay and a JSON error.
- A team’s project list includes projects from its active sub-teams that you can see. It starts over when that set of teams changes. Other team changes keep your place in the list.
- Projects keeps the current rows after a temporary refresh failure and tries again when another edit arrives. If your session expires, the list clears or the workspace reloads.
- Project lists that load more as you scroll now refresh issue counts and hide deleted projects even when the refresh fails.
- A tab still opening when you sign out elsewhere checks your session again before showing your workspace.
- After a refresh, live updates resume from the current workspace position even when the page remembers a later one. Open issue history and the inbox badge also refresh on pages that store issues locally.
- When a reconnecting page has missed more changes than the live stream can replay, the server now asks it to refresh right away.
- Deleting an issue keeps sub-issues you can’t edit, along with everything below them. The confirmation excludes only sub-issues known to be read-only and explains when they will stay. Undo puts detached sub-issues back unless they have a new parent. Recently deleted checks current access when listing, restoring or permanently deleting an item. Document rules stay the same.

- Removing a relation between two issues now needs read access to both, as adding one does. For someone who cannot see the other issue the relation is not shown, and removing it answers 404.
- Check the current group and issue before sending issue cards and comments. A newly linked group receives no earlier comments.
- Keep waiting replies in order when a thread is replaced, retry if the new thread disappears, and indicate when comments are missing.
- Retry personal chat account lookups once a minute for up to an hour and check the other linked account when available.
- Keep queued personal chat notices when the workspace URL changes.
- Show personal chat messages as delivered when accepted, even if the card controls could not be attached.
- Send the latest update to a grouped personal chat notice, skip superseded messages and respect the chat platform’s retry time.
- Keep a personal chat delivery unconfirmed after a timeout or interrupted send until receipt is confirmed. Check for receipt before retrying.
- Preserve chat connection health when the server stops during delivery.
- Pulse keeps the latest summary schedule when an older update arrives late. After a settings change, team lookups check the database when the local copy is incomplete. An OAuth revocation that changes nothing leaves the local workspace copy alone.
- Show a loop’s outputs after you undo an edit made while the editor was reading the instructions.
- Finish opening an issue in the Inbox when an update reaches the list before the issue details arrive.
- Show the linked issue titles on a customer’s requests even when the list changes while the issues are loading.
- Keep Issues and Projects up to date when they are open in separate tabs.
- Open project lists now show teammates’ new projects, edits, health updates, archives, restores and deletions. Lists that load more as you scroll keep your place when a teammate deletes a project off screen. Projects you lose access to disappear immediately.
- Projects keeps updating counts when issues are deleted or their service targets or triage suggestions change. If edits interrupt a page change, Projects retries that page. Closing a list or picker cancels pending requests.
- Changing a team's parent loads the workspace if the server hasn't seen it yet. If the workspace disappears during the change, the server asks the client to retry.
- Concurrent additions of the same person to a team record one addition. If the second request changes the role, the audit log records that change separately.
- Team joins, invitations and parent changes now check current memberships and parent teams in the transaction that adds people.
- Directory role changes now check that another active administrator remains in the workspace.
- Show the issue identifier, title and state in the Inbox even when notifications refresh while the issue is loading.
- When a workspace changed its address and another workspace took the old one, an open page could start showing updates from the other workspace, but now live updates stop on that page.
- Security: adding or removing the relation between an issue and its parent now needs edit access to the sub-issue, whichever of the two issues the relation is added to, as changing the parent of an issue already does. **Someone who can edit the parent but only read the sub-issue can no longer add it or take it out; the API answers 403**, and the web app leaves out issues that it knows you cannot edit under "Parent of".
- An issue that a workflow creates on its schedule starts without subscribers, because nobody started that run. A person who runs the workflow still follows the issue it creates.
- Take a person off a team's issues when directory sync removes them from the team, as removing them by hand already does: they are unassigned and stop following. Deleting a person in the directory now always takes them out of every linked team and ends their access to the workspace: a failure in one team is reported at the end instead of stopping the rest, and the audit log records every step.
- Ask only people who can open the issue, or its team when there is no issue, to approve a coding session. Someone who was removed from the team is no longer asked, and people who joined by invitation are.
- Tell only people who can open an issue about it. Notifications for comments, mentions, changes, moves, agent replies, triage and workflows now check every recipient when they are created, so someone who left a private team, followed or created the issue before it moved there, or never had access is not notified. Triage rotations pass over people without access, and automatic assignment skips them.
- Make Triage Intelligence suggestions for an issue that arrives by email only from its own team. No person is signed in for such an issue, so suggestions now compare it with that team's issues and with the projects and labels its members can see, and never propose another team. The model is used while the built-in agent is active and has access to the team; otherwise suggestions come from the built-in comparison. The issue no longer subscribes anyone on arrival. Suggestions made up after a restart also stay within the team.
- Projects and Initiatives stay open when teammates edit or comment on issues, and the inbox badge updates in place. On Projects, numbers that come from issues (issue counts, milestone progress, customers) follow within 30 seconds; an edit of a project itself shows at once.
- Update `github.com/yuin/goldmark` to v1.7.17.
- Flow checks each archived team again before deleting it permanently. If the server lacks resources for one team, it continues with the others and retries that team at the next cleanup.
- Flow refreshes the affected workspaces if the database can’t confirm a save, including on SQLite.
- If Flow can’t confirm a save, the API returns 503 with `write_unconfirmed` and no `Retry-After`. The change may have gone through, so check the item before trying again.
- Flow makes fewer database requests when checking sign-in settings or reloading live issue updates. Standalone servers also make fewer requests for issues with no individual access grants.
- Show in the Inbox only notifications about what the person can open at that moment: in the list, the unread number, the realtime updates, the MCP tool that lists notifications and the chat command "inbox". The others are neither counted nor changed by "Mark all as read", and are back when the person has access again. A Pulse summary is listed while the person can open everything it names; its link opens a summary of the updates they can see. A notification left over from a deleted issue is no longer listed. An open Inbox follows a change of team membership or permissions without a reload of the page.
- Check access again when a notification email, email digest or personal chat message is sent. One about an issue, document, review, project, initiative or update thread goes only to active members who can open it at that moment, a Pulse summary only to those who can open everything it names, a notice about a disabled webhook only to administrators who can open the webhook, a request to approve a coding session only to people who can open the session, and a digest lists and counts only what its recipient can open. If access cannot be checked, nothing is sent. For emails and digest entries, access checks and delivery failures share a limit of eight attempts. Unreadable digest entries retry separately until they reach that limit. Personal chat has separate retry rules. An agent's reply creates a notification only for people who can open the issue or project of its thread. Invitations, sign-in links and password mail are unchanged.
- Send reminders about project updates by email, email digest and personal chat message with the project's name, a link to the project and the line the Inbox shows. A reminder that was archived or deleted meanwhile, or is older than three days, is not sent. Desktop notifications show the same line.
- Send a team-restricted API key only the realtime notification events that its Inbox lists.
- Keep the workspace viewer stable when people take turns editing. Check current membership again before an editor takes over as viewer. If that person leaves, is suspended or becomes a guest, the active owner or longest-serving active admin takes over. Email triage notifies the designated readers even when one is the workspace viewer. Code review notices go to the named reviewers, or to the linked author when none match. Integration messages go to the person who connected the integration when they are still a member.
- Return 503 with `Retry-After` when the last policy read before a save reaches its own deadline and the transaction rolls back.
- Apply the workspace's session duration to open document and issue editing connections. A connection closes when its session is older than the workspace allows; the session stays valid for other workspaces.
- A realtime issue event holds only the projected issue and the ids of issues its viewer can read. Someone who loses an issue is still told to drop it.
- Send progress of a workflow run only to people and API keys that can open the workflow.
- Keep an initiative's contributing teams and parent initiatives that the editor cannot see when they change its teams or parents. The answer to an initiative edit names only the teams, projects and parent initiatives its caller can see, as reading the initiative does; an application that sends the answer's projects back with its next edit is no longer refused because of a project it cannot see. An edit that an agent makes for a person also keeps, and does not name, what that person cannot see. The answer to a project or initiative edit leaves its team and link lists out when they cannot be read again after the change was stored.
- Undoing an agent's edit of a project or initiative now restores only the fields that the edit named. A change that somebody else made to another field at the same moment stays.
- Deliver realtime events to applications that act as themselves (`actor=app`) while they share the server's event delivery with other streams. They also find missed events when they reconnect. A stream that cannot continue with the access it opened with, or that finds no room to prepare a change, asks its client to reconnect.
- The last use of an API key or an authorized application is recorded also when the client closes the connection right after the answer. It could be missing for tools that disconnect quickly.
- Public issue links follow the sharing setting of the issue's present team. When issue sharing is switched off for that team, or the issue moves to a team without it, its link stops at once and answers 404 like an unknown link; when sharing is switched on again, the same link works again.
- Flow keeps an app’s webhooks if it cannot check the registration during a workspace rename. If the server is too busy, event-driven webhook checks retry once after five seconds. Membership changes during that wait get their own update. Scheduled checks retry on the next minute’s pass.
- The webhook of an application that people authorized for themselves follows their access. It delivers events of the public teams these people may read now: a guest's own teams, and no members-only team. An existing webhook loses its members-only teams. It stops when the last of them leaves the workspace or is suspended, and starts again when a suspended member is resumed. It follows a new team member, a changed role and an erased person at once instead of within a minute. A queued delivery stops as soon as these people lose its team.
- Application webhooks use the application's present teams for every delivery attempt, as other webhooks do. Notifications carry issue and comment content only for a team the application was given, and a queued, retried or repeated delivery stops when that team was taken away. An agent session event needs the session's team and access to its issue, document or project, as the API grants it: one of the teams is enough for a project or a document that names several. A failed read is tried again and never cancels a delivery.
- An installed application with access to all public teams reads a team that takes members only by invitation only when that team is selected for it, as people without membership cannot read it either. This holds for the API, realtime events and webhooks. The team can be selected beside "All public teams" on the consent screen and in the settings, where it is shown like a private team. An installation that selected such a team keeps it. The application cannot be delegated to in a team it cannot read, and a mention there starts no task.
- A team-limited API key can mention an application in a public sub-team even when the key omits its parent. Applications with access to all teams can work in newly created teams. The consent screen handles large team settings and recognizes access rules regardless of capitalization.
- A task given to an application or to the Flow Agent is canceled for missing access only when the access is really gone. When it cannot be read at that moment, the task runs at its next attempt.
- If Flow cannot deliver a task to your application, it tries again after one minute, then one hour, then six hours. After the fourth failure, the task ends with a message asking you to check the endpoint and select Retry. Waiting for a worker or retrying an access check does not count as a failed delivery.
- The content feed shows posts, meetings and dashboards as they are now, to the people who may read them. An entry whose source was removed is left out, and an entry names only the teams its reader can see. When a read fails, the feed and the meeting list answer with an error instead of a list with gaps.
- List a meeting without teams for everyone who can read all the issues it names. The meeting list left such meetings out for all people, because it looked for their issues in a list that is not loaded there. An API key limited to teams lists a meeting when it can read all its issues, and a meeting that names a removed issue stays hidden, both as before in the complete workspace data.
- Keep the error from a failed manual retry of an integration delivery older than two days.
- Expire queued integration messages older than two days without sending them.
- Mark interrupted integration deliveries as failed after a minute. Check whether the message arrived before retrying it manually.
- Show interrupted and expired integration deliveries and their status in the selected language.
- Start a new chat thread with a fresh card and comment replies when the previous root was deleted.
- Retry chat notifications when a read fails or times out.
- Retry timed-out chat messages and sends still in progress with the same message ID for up to 55 minutes per message.
- Continue sending newer chat comments while an earlier card edit waits for a retry.
- Retry temporary failures when updating a chat card in place.
- Show unconfirmed chat deliveries in integration settings.
- Use the current worker’s acknowledgement time and retry schedule for application deliveries after a change of worker.
- Keep the current worker’s result in webhook delivery history when another server takes over an expired delivery.
- Keep looking up a document's linked projects quickly after many edits. Older copies of the project list no longer hold the memory set aside for this lookup, so later saves do not have to search all projects again.
- Send missed changes without a delay of several seconds when many tabs open again at the same moment, for example after a restart. A change too large to send at that moment asks the client to load everything again instead of ending the stream without a word.
- Open realtime event streams reliably when many tabs connect at the same moment. Each stream pays its queue and its first frame from the memory it reserved for opening, so it does not depend on what other openings hold. A stream that still cannot send its first frame is answered with 503 and `Retry-After`.
- Deliver missed changes to every tab when many tabs return at the same moment and use all memory reserved for realtime streams. Before, some of these streams ended without a word. A stream whose queue has no room for a change now asks the client to reconnect.
- Spread the reconnects of open tabs after the server closed their realtime event streams at the same moment. A tab waits a random time between half and all of its retry delay; the first retry still comes within one second.
- Apply the workspace's sign-in rules to open realtime event streams: single sign-on, allowed sign-in methods, second factor and session duration. A stream whose session does not satisfy them is closed at once, or within 15 seconds when no other server announced the change.
- Check the session or API key of an open realtime event stream before anything is sent on it. The stream closes when the session ends, the key is revoked or expires, or the member is suspended or removed. Nothing is sent on an answer that is older than one second, or than three seconds while the database is slow, and idle streams close within 15 seconds even when no other server announced the change. When the check gets no answer because the server is busy, nothing is sent and the client is asked to come back; a new stream is then answered with 503 and `Retry-After`.
- Milestone, issue, review and comment tools recheck access during writes. Sub-issue comments honor inherited access.
- Applications can save the requester's drafts and edit status updates for authors and workspace admins. Only recipients can set reminders.
- Stored application keys need `initiative:write` to post or edit initiative updates for someone else.
- Coding tools check issue edit access and workspace AI settings. Editors join the delegation's session under their own names. Guest requests need separate approval.
- The API and tools keep hidden release links. An application key without `release:read` gets a 403 when adding a release to an issue. Adding or removing a release preserves concurrent additions. Empty lists do nothing except `setReleases: []`, which clears visible links and requires write access and the releases feature.
- Review tools check visibility and the requester's permissions. Guests can still submit comments.
- Tell SCIM and OAuth clients to try again when a write conflicts with another change.
- Keep loop task history readable by the creator and workspace administrators and owners with unrestricted access when workspace rename cleanup combines duplicate coding sessions.
- Keep the Light or Dark theme you chose in another tab or on another device when a page saves its cached theme.
- An owner of a team, or of a team above it, can create teams below it, as the dialog for a new team offers. The stored team memberships decide this at the moment of the creation.
- Security: moving a team below another now needs what creating a team there needs: to own the new parent team or a team above it, or to be a workspace administrator. Joining a team, adding a person to one and naming a team in an invitation also check each parent team that gains the person: whoever joins must be able to join it, whoever adds someone must be allowed to add people to it, and an API key limited to teams must include it. The same holds for each team above the new parent team that gains a member when a team moves or is created. An agent that adds people for a person needs that person's rights, and must work in each team that gains a member. An invitation that is refused because of a team the inviter is not shown answers as for a team that does not exist. A call that changes a member list reports such people as `skipped` with the reason `not_allowed`. Workspace administrators, directory sync and SCIM work as before. **Memberships gained earlier stay: administrators should look through the members of teams with restricted access.**
- Taking a person out of a team no longer fails when another change of the team is stored at the same moment. The tool `save_team` does the rest of a call when one of the people it names is refused, and names them under `unresolved`.
- Security: the MCP and agent tools that edit or delete a comment now need the same permission as the API: to be the author or, where the API allows it, a workspace administrator. `save_comment` needs comment access to the issue. An agent acting for a person has that person's rights and can still change its own comments.
- Security: only its author can now change the text of an issue comment, and only its author or a workspace administrator can delete it, through the API as through the tools. Resolving and reopening a thread needs what it needed before. **Integrations that edit or delete comments of other people on issues are refused with 403**; an app can still change and delete the comments it wrote.
- Workspace administrators can delete other people's comments and replies on an issue from the comment's menu, as they can on projects and documents.
- Security: changing the password now signs the person out of every other session, as a password reset does. The session that changed it, the person's API keys and linked chat accounts stay.
- Security: the MCP and agent tools `save_status_update`, `create_reminder`, `create_issue_label` and `create_initiative_label` now need the same permission as the API when they are called with a key: the workspace permissions for initiatives and labels, the label permission of a team, and edit access to the issue of a reminder. An agent that creates a label in a team needs the label permission of the person it acts for. **Integrations that call these tools with an app's own key, not for a person, need more than before:** the `initiative:write` scope (`write` alone is no longer enough) to post or edit an update of an initiative or to set a reminder on one; membership of the team, with that team's label permission, to create a label in it; and where the workspace lets only administrators edit initiatives or manage labels, an app is refused. The API already required all of this. `create_issue_label` with `isGroup` and a team now creates the group in that team instead of the workspace.
- Security: attachment tools check edit access before storing a file. Document attachments respect the key's teams and the documents feature. Both the application and the requester need edit access.
- **Security fix.** Scoped API keys and eligible user OAuth tokens now need the `admin` scope to manage SCIM tokens (`/api/scim/tokens`), upload a workspace logo (`POST /api/workspaces/{workspaceKey}/logo`), manage repository app installations on routes ending in `/install`, `/available-installations`, `/installations` or `/installations/{id}`, create a coding environment (`POST /api/coding/environments`) or change coding settings (`PATCH /api/coding/settings`). These routes return 401 for scoped keys and tokens without `admin`. Full-access personal keys retain access. App-only tokens cannot request `admin`. Signed-in administrators need no changes.
- Security: an API key or an app limited to selected teams now reaches the releases of a pipeline only if one of the pipeline's teams is among them: to read a release, its notes, its history and the pipeline, and to create, change, order or delete releases and notes. Changing or deleting the pipeline itself, its stages, its teams and its access key needs a key with every team of the pipeline, new teams included. Keys without a team limit, and pipelines without a team, work as before. **Integrations with a limited key are refused with 403 where they reached a pipeline outside its teams.**
- Security: the MCP tools `save_project` and `save_initiative` now need the same access as the API when they are called with a key: access to every team that the call names, and the right to create or edit initiatives. `save_project` keeps a project in the teams that the caller cannot see.
- Agent activities follow the access of the agent chat they belong to. `/api/agent/activities` and the activities in the workspace data are limited to the chat's owner, as the chat itself is; an activity of any other chat answers like one that does not exist.
- Keep each tab up to date after a workspace reload without reloading it again on every reconnect.
- Open a newly created document or follow a link even while the previous page's address is being corrected.
- Read less project data when linking a new document. The server now checks the collection index before reading ahead, so adding 600 unrelated projects to the test workspace adds no extra reads for the link.
- Record a delete on MySQL with application capture also when another server stores the row again at the same moment. The write is now repeated with the current row; before, the row could be deleted without an entry in the change history, and other servers went on showing it.
- Check document access when adding a cycle resource and when displaying it. Readers keep seeing links and the documents they can open.
- Pause a cycle’s calendar link while its team is closed. The same link works again when the team reopens.
- Limit public dashboards and shared views to open, active teams. Dashboard cycle progress, projects and issue counts follow the same team rules.
- Save the first edit to team settings, an account profile or a project status when the workspace still uses the built-in defaults. Teams imported from a Flow bundle start with the usual team settings.
- Keep coding session history readable after loop deletion for the session creator and workspace administrators and owners with unrestricted access.
- Report when Flow cannot check access to a loop's coding sessions, including their tasks, messages and artifacts.
- Check project and initiative names in update comparisons when showing the Pulse feed, previews, update history and live events.
- Check the source updates before reusing a Pulse summary or its audio. Rebuild the summary when an update is no longer visible.
- Show coding sessions started by a team loop without an issue, including their messages and artifacts, to readers who can see the loop.
- Keep a project's teams that the editor cannot see when they change its teams. The answer to a project edit now names only the teams, initiatives and dependencies its caller can see, as reading the project does.
- Require the permission to edit initiatives for changing a project's initiative links from the project, as for an edit of the initiative. Adding or removing a link on a project, or creating a project with one, now follows Settings › Security (and the `initiative:write` scope of an application's key) and answers 403 otherwise; such an edit stores nothing. Sending the unchanged list back needs no permission (a link that another edit has removed in the meantime counts as a new one), and a project created from a template leaves out the template's initiatives instead.
- Limit the API key list, edits and secret rotation in Settings to personal API keys.
- Check a new API key name against the owner's other keys when an administrator renames it.
- Apply the team list sent when editing an API key and check that the person making the edit can use each newly added team.
- Show a project's initiatives read-only on the project page to a member who may not edit initiatives, and leave a template's initiatives out of that member's new project.
- Check the workspace permission for initiatives in the `save_initiative` tool when it is called with a member's own key, as the same request over the API does.
- Store a link between a project and an initiative on both records, whichever of the two is edited. A link added from the project (also at creation, from a template, by a tool or an import) was stored on the project alone and disappeared at the next edit of the initiative. Links stored on the project only are completed when the server starts and by the hourly maintenance; a link that only the initiative still names stays as it is, because it can be one that was removed from the project. Editing a project's initiatives or an initiative's projects now leaves the links the caller is not shown.
- Issue and resource reads now return 503 with `Retry-After` when another member’s access changes repeatedly during the read. A confirmed loss of access still returns a denial.
- Open documents, people and trash pages in workspaces whose summary data is too large for one bounded read. The server answered 503 with "The workspace is busy loading for other people" although it was idle, so the page tried again a few times and then failed. It now answers at once with the compatibility manifest, and the page loads through the workspace bootstrap. A server that really is busy still answers 503 with `Retry-After`.
- Show a team's cycles again on pages that open from the paged workspace directories (a document opened by direct link, team documents, Recently deleted and Members). The server left the team out of each cycle there and then hid every cycle for having no readable team, so the sidebar lost its Current and Upcoming cycle links and cycle favorites, and documents grouped by cycle all landed under "No cycle". The cycles directory now carries each cycle's team, number and dates, and still leaves out cycles of teams the viewer or API key cannot read.
- List projects much faster in a workspace with many projects and long progress histories when a replica reads them from the database. Each project is checked in one pass, and the slow request log names the step that took the time.
- Keep an issue list that was opened by direct link or rebuilt up to date. Adding the sidebar's drafts to the loaded page made it lose its place in the workspace's change history, so it no longer refreshed from that history and did not rebuild after an access change.
- You can open a workspace while other servers keep saving changes. Flow shows changes saved before your request and still checks that you have access.
- Flow checks current sharing permissions for shared dashboards and cycle calendars, and current sign-in rules for file downloads.
- If Flow can’t reach the database to check access to a file, shared dashboard or cycle calendar, the API returns 503.
- While a server catches up, you can edit issue fields, comments, replies, reactions, resolutions and thread subscriptions. You can also create, save, move, archive and unarchive documents in the browser.
- On MySQL and PostgreSQL with multiple servers, an agent can edit a sub-issue while you edit its parent. It can also change an issue’s status or parent while you edit its sub-issues.
- If someone deletes an issue while you edit it, the API returns 404.
- Issue edits now return 400 instead of 500 when Flow needs to check too many related issues or too many levels of parent issues.
- If the database becomes unavailable before Flow saves an issue edit, creates or edits a project, or changes a project link, the API returns 503 with `Retry-After`. This also applies when you change an issue’s parent.
- If the server ran short of memory after saving workspace settings, it reloads them before answering the next request. If it can’t, it returns 503 so you can retry.
- Flow records failed webhook deliveries even while other servers keep changing the workspace.
- If Flow can’t load your teams when you create a project, it reports a server error. It no longer asks you to join a team in that case.
- Flow uses the latest destinations for webhooks, chat notifications and loop events, even when another server just added, disabled or removed one.
- If workspace permissions change while you upload a file to a document, Flow checks your access again before attaching it.
- Overlapping changes to projects, documents, members and apps are less likely to interrupt a save.
- When you delete a project, cycle, milestone or label, Flow waits for issue edits that use it. This keeps issues from linking to deleted items.
- For a plain text issue comment, the API returns 408 if cancellation stops the save. It returns 201 if Flow already saved the comment.
- While a server catches up on changes, Flow can check your access and return the project list without waiting. Requests with team-limited API keys or app tokens still wait.
- After you edit an issue, the project chart may briefly show the previous progress. Open charts update automatically, and the Projects list still refreshes issue counts on its usual 30-second schedule.
- Other workspace edits can proceed while Flow records chat delivery results.
- Flow needs to read less of the workspace when you delete an issue.
- On MySQL, Flow can count issues shared from private teams without scanning other teams’ issues. This reduces database work when you group a large list by status or priority.
- Flow can prepare live updates without searching the whole workspace for the item you changed.
- Search PostgreSQL workspaces without lowercasing every candidate document on each search. PostgreSQL now keeps its issue and record search copies in lowercase (a trigger on both search tables stores `lower(content)` for every writer) and matches them with `LIKE lower(term)`, which finds exactly what the previous `ILIKE` found: PostgreSQL defines `ILIKE` as `LIKE` over `lower()` of both sides. With a term that most documents contain, the trigram index cannot narrow the candidates and `ILIKE` lowered each of them again on every search. On the small PostgreSQL workspace (1,000 issues, 2,465 records) the issue match statement went from about 19 ms to 2 ms and a broad record match from 121 ms to 7 ms; with 50 users searching on two replicas, search p50 went from 5.5 s to 1.5 s, p95 from 7.9 s to 3.4 s and throughput from 6.9 to 22 searches per second. MySQL and SQLite are unchanged. Flow skips the rebuild if the lowercase search indexes are already complete.
- Keep a loaded issue list on screen while it refreshes after a related change. A change to a project, label, favorite, saved view, customer or setting (alone or together with a document) made every open Issues, team issues and board view swap its rows for skeleton rows, mark the list busy and close an open filter sub-menu until the issue workspace loaded again. The list now keeps its rows and open menus while the same requests run, and the new rows replace the old ones in one step. A change of access (a new authorization epoch, which creating a project or renaming a workflow state also advance), a write that may remove an issue the viewer can no longer see, a team rename (it also writes the workspace record), any other kind of change, or a change the journal page does not fully show still resets the list as before. If the refresh keeps failing, the rows stay loaded behind the usual error state and Retry replaces them; a refusal from the server still drops them.
- Keep open issue lists in place when someone creates or edits a document. Each document write made every open Issues, team issues and board view drop its rows for skeletons, close an open filter sub-menu and download the issue workspace again (the manifest, the bootstrap and every issue page, about 0.8 MB for 400 issues), about every 12 seconds while someone typed in a document. Issue rows, filters and counts read no document data, so the browser's issue store now skips a change that only touches documents and makes one journal request. The sidebar, command menu and issue Resources keep following document changes live. A change to a document's access, or a write that also changes issues or projects, still refreshes the list, and a page opened later reloads the documents it stored.
- Security: upgrade Vite to 8.3.7 in the web app, the TypeScript SDK and the sandbox runner (GHSA-p4f5-76q4-ffq7: a network-exposed dev server allowed remote code execution). Only development and build tooling used Vite; the shipped bundle and the server are unaffected.
- Load issues promptly while teammates, integrations or OAuth apps save changes to the same workspace. When the server's copy of the workspace was behind the database, the issue bootstrap tried again for newer data, rebuilt its decoded copy of the workspace on each try, waited up to 2 s behind the writers and then read every record from the database: with 20 concurrent OAuth sign-ins it took about 12 s and answered 503 at its 12 s bound, so the web client had to retry. It now reads the data of its own database snapshot from the records changed since the server last loaded the workspace, decodes again only the changed parts of its copy and never waits for writers: 3-4 s in the same test, without the 503.
- Keep a person's first project edit after their account profile changed (name, avatar, title) bounded by the edited project. That edit also writes their updated workspace user record, and it re-read and compared every record that shows a person (projects, members, updates, comments, activity, notifications): about 70 MB of reads under the write lock for 2,000 projects. It now refreshes only the edited records, as other project edits do (about 83 KB).
- Run each due scheduled workflow from one replica. Every replica's scheduler ran every due workflow every 15 seconds; all but one then waited for the workspace write lock (up to 5 s, or failed as busy), reloaded the first replica's run under the lock and found the workflow no longer due. With Redis enabled, the replica that takes the `workflow-scheduler` leader lock runs the due workflows and keeps the lock until just before its next check; if it stops, another replica takes over when the lock expires (`redis.lockTtl`). A single replica without Redis runs them as before.
- Stop the first scheduled workflow run (or other background writer) after a replica starts or loads a workspace from the database from walking the whole workspace while it holds the write lock. Its snapshot check read every record to look for values the database never stores (2.3-4.4 s for the 111 MB of projects in the benchmark workspace); loading now records the answer as it writes each record, so for 200 loaded projects the check reads 902 bytes instead of 223,111.
- Shorten how long scheduled workflow runs and other background writers hold the workspace write lock after edits that copy unchanged records into a new version of the replica's workspace data. The writer's snapshot check walked every copied record again, about 0.4-0.7 s for the projects of the benchmark workspace; it now reuses the check made on the original records (21-210 ms).
- Fetch project records larger than 8 KiB in batches when the project list is read from the database. Each such record took its own query, so a page of 30 large projects ran 33 statements; it now runs 5.
- Spend less CPU checking project and credential records read from the database. Each field name in a record started a new JSON decoder, at 6 allocations a name. Plain ASCII names are now matched in place with at most one allocation, and escaped or non-ASCII names still go through the decoder.
- Read each project record once when listing projects from a replica's loaded workspace data. The list walked every record three times: once to check its size, once to decode the listed fields, and once more for status, lead and milestones. A page of 40 projects took 15,929 reads through the shared block cache and now takes 7,769.
- Load the project list faster when its records are read from the database. Each nested value of a project record was read through a 16 KiB buffer (plus 4 KiB for each text and date field), so validating a 3 KB project record allocated 6.75 MB; buffers now follow the value's size. With 50 people on PostgreSQL, the project list stopped timing out after 30 seconds in the mixed API benchmark (p95 about 14 seconds, down from 30).
- Turn off PostgreSQL JIT compilation on Flow's database connections unless the database URL sets `jit` itself. The access checks behind project issue counts passed the planner's JIT threshold, and compiling took about 30 ms of CPU for about 2 ms of work per statement. With 50 people, the project list's p95 fell from 3.5 to 2.0 seconds and its throughput rose from 19 to 33 requests per second.
- Stop scheduled and retried workflow runs that name no issue from recounting the workspace's issues while they hold the write lock. Only runs that can create an issue still update the counters. In a 60-second PostgreSQL write benchmark, the write lock time of these runs fell from 4 to 12 seconds to under 1.5 seconds.
- Select each PostgreSQL search result page once. When the planner's row estimates were low (for example a freshly restored database before statistics were collected), it ran the page's sort and limit over every match again for each catalog record of the field: 0.7-2.9 s per page for a term matching 2,300 projects, 5-11 ms now.
- Search a term that matches most projects or documents without parsing every match. Search result pages now leave out archived records and sort by the timestamps the record catalog already stores; each 64-row page used to read `updatedAt` and `archivedAt` from the JSON of every matching record (200-800 ms per page for a term matching 2,300 projects on PostgreSQL).
- Let same-origin sign-in redirects and sibling apps reach the server when Flow's service worker is installed. Flow pages still open from the cached shell offline (#342).
- Show the custom due date picker above the Create issue dialog. Opened from the More menu or the due date menu it rendered behind the dialog (z-index 700/701 against 980/981 and 1000 for the menus) and could not be used; the picker now sits on the shared nested dialog layer (`--layer-nested-dialog-overlay` / `--layer-nested-dialog`), and the menus close when it opens (#341).
- Give an interactive write that lost a concurrent update a fresh, bounded wait for the write lock, even when its first attempt took longer than 12 seconds. The request deadline still applies (#336).
- Creating an issue through the API or MCP now plans progress updates only for the linked project records, even when another replica has advanced the workspace. Preparing the initial snapshot no longer holds up other writers (#335).
- Mark an agent conversation read without searching unrelated workspace records to publish its read event (#337).
- Record a recent visit on a replica behind the database by checking the visited record and its access rules without rebuilding whole collections (#339).
- Reduce work on application-authenticated Agent Tasks polls by sharing the live installation between the actor and credential checks and looking up team grants and OAuth registrations in the installed metadata indexes (#338).
- When Feishu or Lark refuses a group help DM because the bot is unavailable to the member, Flow now sends the same help card to the originating group (#340).
- Keep every action in the document version history footer visible on a phone in light mode. The light footer pill stayed on one row and the panel clipped it, so Restore version was cut off at 390px; the pill now wraps inside the panel at 375 and 390px. Desktop and dark mode are unchanged (#221).
- Page document history from revision metadata before reading version bodies, so large documents and long histories do not require loading every version to serve a bounded history page. History read-budget refusals remain retryable busy responses (503 with `Retry-After`), while authorization denials remain 403 (#278, #293).
- Save the title or body of a document whose body is stored in chunks (after a document checkpoint packed it) on MySQL and PostgreSQL. The point writer for editor saves cannot rewrite a chunked body on these databases and answered every such save, renames included, with 503 "The workspace is busy loading for other people" (`database_busy`), however often the client retried; the save now goes to the scoped writer, as other document edits do.
- Revive a record that a release writing outside the record journal re-created after a journaled delete. Its canonical row existed while its record version stayed a tombstone, so journal repair removed the live record's catalog entry and bounded startup gave up after three repair rounds with `coverage_incomplete`. The canonical table is authoritative: journal repair now records the revival as a journaled write does (the next version, live), catalogues the record and publishes the change, and bounded startup queues such records for that repair before it admits the workspace (#333).
- Open Projects on the workspace data the app already has. Going from a workspace page to Projects and back, or into a project and back, no longer reloads the workspace (`GET /api/issue-records/bootstrap` or the projects sync manifest), clears the loaded workspace, or shows the startup screen: the page reads its rows from the paged project directory as before. A route that does need another snapshot of the same workspace keeps the sidebar and frame on screen while it loads. When the projects query window cannot be served (an unsupported or rejected read, a busy server, a cursor that keeps changing, a page over the browser's budget), only the Projects page switches to the paged project directory, in place; it no longer tears down the workspace and reloads it in compatibility mode. Project updates that change while loading retry a few times with backoff and then show the panel's error. A sync reset that keeps coming back for the same page backs off and, after more than six within five minutes, switches that page to its compatibility reads instead of reloading in a loop. A projects sync manifest (`GET /api/sync/manifest?surface=projects-page`) for a workspace with more project headers than the manifest budget now keeps the projects its favorites, subscriptions, saved views, initiatives, documents, releases and team default favorites refer to, instead of answering the compatibility manifest without capabilities (#334).
- Let record journal repair finish when a release that wrote outside the record journal deleted canonical metadata records (such as API keys and OAuth authorizations) while their last journaled version stayed live. Repair failed the workspace with `journal summary ...: sql: no rows in result set` and never drained the dirty key, so `metadata-prepare` reported `ready=false` and new pods failed startup with `coverage_incomplete`. The canonical table is now authoritative: repair records the deletion in the record versions, removes the record's catalog entry and relations, keeps the collection's omission count, drains the key and goes on with the rest of the batch (#332).
- Repair, at bounded startup, the record version and catalog rows a writer outside the record journal left out of step with the canonical records, then admit the workspace. Startup preparation checked only that every catalog collection was complete and no journal key was pending, so it reported ready while admission refused a workspace with a canonical record that had no record version or catalog row, or with catalog rows for records that no longer exist, and the replica restarted in a loop until `metadata-prepare` was run by hand. When admission now refuses a workspace for coverage, startup audits each workspace with admission's check, drains its journal gap and revisits only the collections whose rows drifted, in the bounded, checkpointed batches `metadata-prepare` uses, and admits again. A workspace without drift gets no extra work. If a writer that is still running keeps drifting the workspace, startup gives up after three repair rounds and says so. A store-wide reload that admission refused runs the same repair (#333).
- Serve the paged workspace data (`GET /api/issue-records/bootstrap`) from the replica's decoded image when the complete image, project descriptions and document bodies included, does not fit the decode cache budget: such a workspace previously read and decoded every collection from disk on each request, about 3 s per request at four concurrent readers on a two-core replica. The image built for these requests keeps each project and document already reduced to the omission marker and preview the response sends, and is reused record by record across generations; responses are unchanged. In bounded metadata mode, `GET /api/projects` and `GET /api/documents` pages no longer read every project, initiative, label and document header from disk per request: the visibility headers are kept per stored collection and shared by concurrent reads until that collection changes. MCP project pages and single-project name, ID and slug lookups now read only project headers and requested records, without projecting the full project collection or loading the member directory. A workflow run (scheduled runs fire every minute) no longer re-encodes every label and project to store recounted issue counts that did not change: the decoded image rebuilt after each run now decodes only the records that changed instead of every project, and the run no longer holds the workspace write lock for seconds comparing every project (#329).
- Log every "workspace is busy" refusal of the paged workspace data (`GET /api/issue-records/bootstrap`) and the other bounded reads with its cause (`work_budget`, `page_budget` or `access_changed`) and request id. A metadata work or page budget refusal, or authorization that kept changing during the read, used to answer 503 without a log line. The 503 keeps its message, `Retry-After` and the `requestId` in its body, which matches the `X-Request-ID` header and the logged `request_id` when the client sends no request id of its own (#328).
- Stop a cancelled or timed-out metadata read on MySQL instead of leaving it running on the server: every SELECT of a read-only transaction carries a tag and, when the request has a deadline, a `MAX_EXECUTION_TIME` bound one second past it, and a cancelled transaction's running statement is stopped with `KILL QUERY` from the separate control pool. Concurrent and retried reads of one stale workspace generation (such as `GET /api/issue-records/bootstrap` retries after the 12 s first-byte deadline) now share one snapshot recovery, each still within its own deadline, so one stale generation no longer leaks an executing statement and a server session per retry until `max_connections` is exhausted (#330).
- Run the canonical record and catalog coverage audit only when a workspace is admitted (startup, `ReloadAllWorkspaces` and the first install of a created workspace); request snapshot recoveries, journaled peer applies and COLD publications rely on the indexed record journal and catalog collection checks. The audit now checks each canonical row by primary-key lookups and compares the catalog and canonical row counts, instead of joining the catalog into the canonical table, which MySQL planned as a scan of the canonical table per catalog row (#331).
- Serialize triage suggestion run completion and failure state transitions with a striped completion sequence and re-read stale suggestion snapshots on `GET /api/issue-records/{id}/suggestions` and `GET /api/issues/{id}/suggestions`, preventing a concurrent background refresh from returning `pending: false, failed: false` with pre-commit suggestions.
- Refresh viewer-scoped project issue counts on projects window pages (`GET /api/sync/records` with `kind=projects`), preserve filter input focus when Radix menu items blur on leave, and keep single-argument `upload(file)` calls intact when upload progress tracking is disabled.
- Keep pasted and dropped file or image uploads updating their cards even when concurrent baseline sync refreshes or editor remounts happen while the upload request is still in flight, and ride through concurrent head-advance baseline refreshes on open documents within the same authorization epoch.
- Open the issue composer again when V, C, Q or a create command arrives right after a create, before the app has finished closing the previous composer. Since the composer started closing at the create receipt, a quick reopen was dropped as "already open" and no composer appeared.
- Upgrade `github.com/crewjam/saml` to v0.5.2 and `github.com/beevik/etree` to v1.8.1 (the SAML library now uses `github.com/golang-jwt/jwt/v5` instead of v4), which fixes GO-2026-6909, and remove its review entry from the Go vulnerability scans. The library itself now refuses SAML assertions without a Subject, Conditions, a bearer confirmation or an AudienceRestriction naming Flow's SP entity ID, reads only elements in the SAML assertion namespace, and no longer decrypts assertions whose key uses RSA PKCS#1 v1.5 transport or whose data uses `tripledes-cbc`. An IdP that omits the audience restriction or encrypts that way must be switched to an audience restriction and RSA-OAEP with AES. Flow's own SAML response checks stay in place.
- Build the API with Go 1.26.12 and upgrade `github.com/beevik/etree` to v1.7.1, `github.com/russellhaering/goxmldsig` to v1.6.1 and `golang.org/x/net` to v0.64.0 (with `golang.org/x/crypto` v0.60.0, `golang.org/x/sys` v0.50.0, `golang.org/x/text` v0.44.0, `golang.org/x/sync` v0.25.0 and `golang.org/x/term` v0.48.0). This fixes XML injection, deeply nested XML and quadratic text handling in SAML response parsing (GO-2026-6814, GO-2026-6815, GO-2026-6816, GO-2026-6817), memory use in SAML signature canonicalization (GO-2026-6821), CPU use in IDNA processing and in reverse-proxy trailer forwarding (GO-2026-7051, GO-2026-7052), memory use in media type and multipart header parsing (GO-2026-7037, GO-2026-7039), and the pooling of HTTP/2 connections opened through an HTTPS proxy under the target host (GO-2026-7049). The API and egress proxy images now build with `golang:1.26.12-alpine`.
- Close the issue composer as soon as the create is confirmed, without its exit animation, and close it before the app redraws for the new issue. A desktop create kept the composer on screen for about half a second after the confirmation.
- Open the snapshot in the outline and body consistency test as COLD work and write the concurrent issue edit through the issue point writer, and check that an unscoped whole-workspace read is still refused. The test failed on every run since the flags-off path was retired; reads are unchanged.
- Run the inline metadata record writer test on the bounded writers that the team, project and personal settings routes use (team creation records, the scoped project edit, the project image writer and the personal settings writer) instead of the retired flags-off writers, and check that the generic workspace writer still refuses these writes before running them. The test failed on every run since the flags-off path was retired; the writers themselves are unchanged.
- End a `descriptionPreview` or `contentPreview` in the paged workspace data (`GET /api/issue-records/bootstrap`) before a link that the 400-character cut would split. A cut upload link such as `/uploads/diagr` (of `/uploads/diagram.png`) names no file, so with signed file URLs requested it was sent unsigned; whole links before the cut are kept and signed as before.
- Let a request for the paged workspace data that arrives while a shared read for the same person is already running take that read's response when nothing in the workspace has changed since the read began (same authorization epoch, cache revisions, change log and record journal heads), instead of waiting for it and then building the data again. Requests that arrive after any change still read again. With 24 people opening a large workspace at once, the few requests that came in just after the shared read started no longer took twice as long (#309).
- Build the paged workspace data (`GET /api/issue-records/bootstrap`) in bounded metadata mode without touching the project descriptions, description revisions and document bodies it no longer sends: the projection now checks only whether each body is set and reads the first 400 characters for the preview, instead of tracking every body for the encoder and dropping it afterwards. The project-list and issue-detail projections and in-process reads are unchanged (#309).
- Leave project descriptions and document bodies out of the paged workspace data (`GET /api/issue-records/bootstrap`): each project and document now carries `descriptionOmitted` / `contentOmitted` and a 400-character `descriptionPreview` (only when the project has no summary) or `contentPreview`, and the web app reads the full text from `GET /api/projects/{id}` and `GET /api/documents/{id}` when a project overview or document opens, or as soon as the pointer or focus reaches a link to one. Bodies already read are kept across metadata refreshes. The `project-list` and `issue-detail` projections are unchanged (#309).
- Wait for queued API key use writes to finish, rather than for each replica to show its own timestamp, before the permission and OAuth route differentials compare responses. A use already recorded by another replica no longer stalls the check.
- Keep the combined project edit refusal check meaningful now that queued writes have their own share of the work reserve: the check lowers the budget to 236 MiB, where the edit's 232 MiB of queued work fits the budget but not a queued write's room, so it is still refused as retryable with the workspace unchanged.
- Let a Reviews page whose policy falls back to the canonical team rows use the part of the metadata work reserve that queued writes are not holding while no work waits for room, so it is no longer refused with "work budget exceeded" while other reads hold their whole share; bulk reads still never enter the reserve (#312).
- Let reads waiting on a shared recovery of a project's updates run their own recovery at once if the shared one panics, instead of waiting until their requests end (#327).
- Let concurrent reads of one project's updates after a workspace write share one recovery of that project's updates, instead of each read recovering and normalizing them again during authorization; 20 concurrent reads now take about 0.3 s instead of up to 2 s (#327).
- Load the first page of a large team's nested issue list in milliseconds on MySQL: the sub-issue lookup reads each row's children through the parent index again, instead of scanning the team's issues once per row after table statistics were updated (#308, #309).
- Keep newly created documents available for sharing when API key activity commits at the same time.
- Refresh a cached workspace from the database before authorizing access when a concurrent write skipped one of its committed changes, so a document that exists is never refused.
- Pin the clock in the Agent history, Inbox snooze, Loop run and Team Documents recency tests so they pass at any time of day.
- Pin the clock in the Pulse date-grouping test to local noon so it no longer fails when CI runs just after midnight. Pulse still groups updates by the viewer's calendar day.
- Log the refusing stage and budget (`budget_scope`, including `projection_gate` for read gate refusals) on directory, team resource and sync manifest refusals (#327, #300).
- Let a page read refused room in the metadata work budget while other reads hold it wait for the room (up to 5 seconds) and run again instead of answering 503, for document lists, project updates, sync manifests, team resources and directory reads (#327, #315).
- Log the refusing budget (`budget_scope`), the refusal kind and the stage when an authorization, document history or issue query read is refused for work budget (#327).
- Charge each project update a listing keeps its measured size instead of the decode estimate of its fields, so 20 concurrent project update lists fit the read share instead of answering 503 (#327).
- Charge each document header a document directory keeps its measured size instead of its decode estimate, so 20 concurrent document lists of a large workspace fit the read share instead of answering 503 (#327).
- Keep a loading issue list from restarting a second time when a realtime resync it already restarted for is applied together with later events (#308).
- Restart a loading issue list once for a realtime resync or permission change, instead of again when the same event is applied (#308).
- Let a team issue list finish loading while issues are being written, then apply the writes that arrived meanwhile in one refresh, instead of restarting the load on every change (#308).
- Keep an open document on screen when a background snapshot refresh meets a temporary server outage: the document is revalidated in place and the snapshot refresh is retried on the next update, instead of the page being replaced by a workspace reload.
- Give Reviews policy reads and issue creation preparation separate shares of the existing metadata work reserve, and keep the workspace member directory out of simple issue creation.
- Skip unrelated workspace records when creating a standalone document (#300).
- Publish document writes before numbering their events so concurrent writers can reuse the committed workspace generation (#300).
- Keep the Share popover open while a document's access change refreshes the authorized snapshot.
- Keep the open document Template menu mounted while the startup timezone update refreshes the workspace snapshot.
- Show Document not found when the document read is refused, and keep the Deleted view available for documents in the trash.
- Show the project document canvas during creation and return to the project overview when creation is refused.
- Wait for the project Activity composer to render before checking its controls in browser acceptance.
- Check that pasted file cards finish uploading after a peer renames the open document.
- Release cold workspace write locks when metadata installation panics, so later writes can proceed.
- Wait for all request traces in the project detail SQL budget test before shutting down the exporter.
- Bound authorization SQL and use indexed project and team lookups for stale project updates, project history and document lists. Slow request logs identify the authorization statements and their row counts (#327).
- Use certified team headers to authorize paged Projects reads, and skip full Pulse feed preparation for the sidebar unread badge (#315).
- Share paged issue bootstrap projection and compression across concurrent browser reads (#309).
- Restore documents using their selected trash records in bounded workspaces. Keep the document menu focused during refreshes and show progress while create, trash, and restore are pending (#300).
- Count unread Pulse updates in workspaces with empty feeds without loading their project directories.
- Hide labels as soon as bulk deletion starts and restore any refused rows with an error.
- Show the Reviews loading state promptly, render only nearby rows in large lists, and reuse matching team policy for paged review requests.
- Show issue creation in progress immediately and keep the draft available if the request is refused.
- Dismiss the issue composer and show the workspace waiting notice when a create is held for confirmation.
- Reuse verified project progress between full issue writes so each update reads only its linked project history after warm-up.
- Exercise worker chat sweep outcomes with transcript fixtures accepted by PostgreSQL journal capture.
- Keep the project detail SQL budget test stable across OAuth key activity updates and check that growing the workspace adds no statements.
- Keep unrelated project progress history out of issue deletion and suggestion inputs.
- Retry issue release edits when a peer changes the workspace generation.
- Replace old metadata records whose stored keys contain NUL bytes.
- Preserve native NUL bytes in MySQL and SQLite metadata record keys when an edit retains the record.
- Keep unrelated issue bodies and history out of project and initiative planning bootstraps, and preserve issue directory order when selected bodies arrive out of order.
- Keep the installed OAuth credential view current after token exchange and revocation.
- Keep OAuth token exchange from scanning the project directory after throttled credential usage updates.
- Repair metadata left under old workspace keys during startup migrations.
- Fix the issue breadcrumb ancestor order: opening a parent from its sub-issue no longer puts the sub-issue before it, and board cards list parent issues outermost first.
- Batch the team and settings records in MySQL application journal capture and check the team settings PATCH SQL budget in CI for that mode.
- Measure project resource and workspace picker feedback from browser input. Retain both samples when browser acceptance repeats an over-budget Board selection.
- Every server requires bounded metadata, journal capture and a complete catalog. Startup repairs gaps automatically.
- Workspace mutations always use their declared record inputs. The writer fixtures verify warm and reloaded state.
- Scoped reads and writes always load their selected metadata records.
- Remove [retired metadata and sync settings](docs/configuration.md#metadata-and-sync) before upgrading.
- For a full check, follow the [upgrade steps](docs/bounded-metadata-activation.md#upgrade-from-an-earlier-version) before running `/app/flow-api metadata-prepare` with the server configuration.
- Existing databases always reopen through journal and catalog admission. Remove the retired overrides even from environments used for load and activation checks. Run the preparation and recovery commands with the same configuration as the server.
- [Compare load reports](docs/bounded-metadata.md#pre-production-check-the-load-rig) on isolated copies of the same data.
- Workspace reload and document detail use the journal-backed image.
- PostgreSQL journal capture parses each historical workspace root once per authorization comparison. Startup updates the trigger.
- Reloads install the stored project progress. Let startup finish its project history backfill before routing traffic to the upgraded replica.
- Workflow ticks read the installed journal-backed metadata.
- Workflow execution uses the selected record writer.
- Integration delivery retries use the selected record writer.
- Mixed-source mutations run their selected callback once. Check the saved rows and journal after upgrading.
- Preserve event and journal output when deleting project labels and project-only label groups.
- Return the committed issue PATCH receipt when the request context ends during publication.
- Preserve project detail responses when reading from SQL.
- Show a confirmed project link once when realtime delivers it before the create response.
- Preserve legacy team identities in project details.
- Scope journal version batching to issue label cascades.
- Measure the issue view editor from browser input and open desktop team Issues through the mounted app before timing the workspace menu in browser acceptance.
- Keep Team Issues open when a background preload of the issue detail view fails.
- Save authorized issue edits when API key activity on another replica leaves the local metadata stale.
- Declare a safe media type for untyped streamed responses and derive reply subscription lookup keys in MySQL with the existing index format.
- Reduce project detail latency on PostgreSQL when the installed authorization snapshot is stale.
- Scope issue creation's project progress work to affected projects and report target preparation, receipt, response, and publication timings separately.
- Recover stale project detail from the project's own policy records and check live access again at delivery.
- Reduce project detail credential queries and duplicate access checks while checking live credentials and access before delivery. Report separate timings for browser sessions, bearer keys, and project authorization.
- Hide deleted labels immediately and remove issue references in durable background batches so label deletes finish without waiting for issue rewrites (#294).
- Hide triage label suggestions whose targets are missing or outside the viewer's scope.
- Keep MySQL label tombstone upgrades compatible with restricted database accounts (#294).
- Reduce MySQL projection parsing during issue label deletion while committing both issue projections and field history together (#294).
- Batch issue reference cleanup when deleting labels and keep label directories available during concurrent deletions.
- Page review list reads and check linked issue access only for reviews on the requested page.
- Provide a writable temporary directory for metadata spooling in the production image.
- Send paged issue bootstrap and saved create responses with explicit JSON and no-sniff headers.
- Reduce SQLite persistence work for integration delivery claims and retries on large inline payloads.
- Open large project directories in List, Board, and Timeline using ordered pages after a bounded startup read.
- Reuse paged issue bootstrap images across concurrent writes to unrelated fields, and deliver the first JSON page while the rest of the response encodes (#309).
- Restore the issue title editor when its view resumes after a background refresh.
- Show when a team move is in progress and confirm it after the server saves the issue.
- Save authorized issue edits when a new document is created in the background.
- Discard an incomplete local issue baseline when its checkpoint changes during paging.
- Keep an open issue's label picker mounted while its authorized local records rebuild.
- Rebuild the browser's local issue store after an authorization change and discard edits queued under the previous grant.
- Create team-restricted personal API keys in workspaces with large team directories. Return a retryable `503` when the selection exceeds the metadata page budget (#313).
- Create the private-team key in the issue write golden test while its owner belongs to that team.
- Open Projects through the paged directory when its startup manifest exceeds the snapshot budget or returns 503.
- Save fresh issue edits through the server while the browser replaces an expired local authorization.
- Keep Board layout responsive on populated views and start loading an issue's details as soon as its row is selected.
- Keep Display and the workspace switcher open while team Issues reloads its authorized records.
- Keep the workspace Issues filter available while authorized issue records reload after a permission change.
- Return a sync reset on MySQL when a concurrent document write advances the authorization epoch without changing workspace or team access.
- Reuse written team settings records for catalog maintenance on PostgreSQL and MySQL.
- Create issue comments using the target issue and thread, and log where slow comment writes spend their load time. The thread subscription index uses migration 49.
- Cover the runtime-only document subscriber lookup in the Bootstrap field guard.
- Show the restored document version while the background refresh is still loading.
- Show a document template once in every open tab when it is applied, using the saved collaboration state.
- Preserve the admitted bearer identity for MCP team settings writes and recheck project and initiative reads when unrelated metadata changes.
- Apply the current API key scope to queued MCP calls and reject calls when the key loses the required access.
- Save issue edits while the browser rebuilds an authorized local issue cache.
- Save requested document subscribers using active workspace membership and return a `400` that names IDs that cannot be added.
- Keep browser sync manifests available to workspace members when a concurrent permission change advances the journal epoch.
- Keep authorized project and initiative details available when API key usage updates race a read, and refuse delivery when key permissions change.
- Keep the document and its Template menu open while a startup timezone save refreshes the workspace's resource windows.
- Drain credential activity before shared API test fixtures erase their workspaces and accounts.
- Keep SQLite document trash within its SQL budget when membership activity overlaps the write.
- Keep prepared SQLite projects through concurrent session activity and recheck authorization before saving.
- Queue session activity updates after document saves so authentication can proceed without a session write.
- Let the agent attach conversation files to documents the requester can edit and report the actual upload rejection reason.
- Keep project list issue counts scoped to the page, including checks for inherited issue access.
- Recover point authorization from SQL during concurrent metadata writes, and recheck live policy and credentials after loading protected content.
- Keep project detail retries on the bounded point reader and release discarded reads before checking credentials again.
- Keep pending file cards through attachment events and expired sync baselines, and preserve the selected card when pasting without an active text caret.
- Open the project composer with the keyboard while a directory refresh is pending.
- Check the current resource window when a tab joins the shared stream.
- Load large inline document editor snapshots with their revision and access epoch.
- Read wide project rows from a stale directory's SQL snapshot in larger bounded pages.
- Preserve project relation fields, default workflow states in sync manifests, and visible issue counts on project lists across metadata recovery and upgrades.
- Resolve legacy document references from the SQL snapshot during concurrent writes, and recheck document and resource-window access before returning content.
- Accept follow-up replies as soon as a loop run or its previous reply finishes.
- Keep member and resource windows available when unrelated writes advance the metadata revision. Bind recovered windows to their SQL snapshot and check the policy epoch before returning them.
- Shorten project creation and link writes under concurrent traffic, and keep bootstrap, attachment downloads, and label lists available while workspace changes are being committed.
- Keep public saved views available during concurrent edits and recheck the share token and privacy before returning the definition.
- Check that document point authorization skips retries for API key usage updates and that the legacy document migration persists creator owner grants.
- Keep project filters, page rows, and sync versions consistent during concurrent edits. Recheck access after loading project, milestone, and customer data before returning a page.
- Keep measuring team document creation when a directory refresh replaces the New document button.
- Check that the issue composer opens during a cached workspace switch, shows a waiting notice after submit, and sends one create to the destination after account confirmation.
- Keep the Issues header and new issue composer mounted while team favorites refresh.
- Complete project page navigation when a concurrent workspace write expires its cursor.
- Keep timeline rows visible during fast wheel, keyboard, and scrollbar scrolling.
- Keep the invite form and its draft open when the Members directory finishes loading.
- Read document detail and history from their SQL policy snapshot when a concurrent commit leaves the installed copy behind. Keep the selected versions available across content edits and check live access before delivery.
- Exercise phone document metadata with the negotiated detail response and saved account preferences.
- Keep Projects and Initiatives available in workspaces with many milestones by removing redundant snapshot copies from their read budget.
- Read directory pages from their SQL policy snapshot when a concurrent metadata write leaves the installed source behind.
- Keep SQL connections available while paged bootstrap readers wait for a shared metadata image.
- Exercise issue PATCH by a canonical identifier on SQLite, MySQL, and PostgreSQL.
- Keep paged issue bootstrap available during concurrent workspace writes by reading current metadata under the same snapshot as its access policy.
- Keep the phone sub-issue composer's body inside the form as it grows.
- Keep member names and email addresses in the directory when a background document save follows a profile edit with authentication disabled.
- Translate the team settings load error into Simplified Chinese.
- Apply the bootstrap private-team visibility rules to paged membership reads.
- Add and remove project links without decoding progress histories, and preserve template milestones.
- Classify project resource creation as a bounded metadata route.
- Refresh stale issue bootstrap and document metadata from changed records, including attachment authorization. Shorten document-write authorization locks and retry document writes after revision races or MySQL editor saves after pre-commit timeouts.
- Keep earlier file cards when pasting into the next paragraph of a collaborative document.
- Reread legacy label lists from a current snapshot after concurrent metadata writes and recheck authorization before returning them.
- Measure browser journey feedback against the production build and give the workspace picker check a two-workspace fixture.
- Give the private-team settings browser check time for all seven page loads on CI.
- Match the phone project activity composer tab row to the measured layout: a borderless 28px track in a 40px header, with the Update tab at x 100.22 and the editor at x 16.5, in light and dark. Pin the phone document header buttons at 32px, which is their size under touch input.
- Keep label directories available after deleting a label or group, and resolve current team keys when a request retains valid authorization across a rename.
- Verify the pending document canvas with stale team data and seed a current cycle explicitly for the phone drawer check.
- Exercise stale issue deletion authorization in CI with a team privacy change between the policy snapshot and live check.
- Keep triage recovery indexes current on bounded issue writes and rebuild missing entries on startup.
- Seed initial journal coverage on MySQL and PostgreSQL in primary-key batches. Interrupted starts resume from the last committed batch.
- Preserve long inline team settings keys in MySQL authorization triggers and upgrade existing triggers on startup.
- Keep MySQL journal coverage and metadata catalog checkpoints during trigger upgrades, so startup skips a full rebuild.
- Scale the commit deadline for large inline document saves with the bytes rewritten in the record and search index and stored in the event.
- Time document attachment transfer, document write selection and trash cleanup, and SQL lock acquisition and hold for project and label writes.
- Record why a bounded label list returns a busy response.
- Run SLA deadlines, project update reminders, and triage suggestion recovery in the background for every workspace. Automatically archive completed projects with bounded metadata enabled.
- New teams default to the creator’s time zone. Adding a Backlog issue to a cycle without choosing another status moves it to the first available unstarted status. Choosing Backlog in the issue composer clears the selected cycle.
- Return HTTP 408 when a team creation request is canceled during the creator's timezone lookup.
- Keep a newly created document open when its realtime update lands before the workspace refresh finishes.
- Refresh open documents after edits, sharing changes, and account settings updates while keeping the editor and popovers mounted. Confirm workspace access before sending writes from a cached Documents page.
- Recheck API keys when document authorization races with a metadata write so usage updates no longer interrupt document sharing and MCP saves.
- Rebuild project progress history when older issues enter or leave a project so trashing and restoring it preserves its history.
- Keep issue edits from failing on malformed activity that is too old to affect project progress.
- Check that Projects and Initiatives use compatibility reads when the sync manifest advertises no query windows.
- Load sidebar triage counts in one grouped request so they do not delay issue, document, project, or chat writes in large workspaces.
- Start attachment uploads before rendering the pending file card so editor work does not hold up the request.
- Open newly created team and project documents from their save response without reloading workspace metadata.
- Confirm project creation before updating project lists, and read back dependencies only when the create may have added them.
- Preserve project draft edits while workspace defaults and templates load.
- Clear the project creation shortcut from the URL when the dialog closes.
- Restore the 16px side gutters on the phone document options sheet.
- Let team-scoped MCP credentials list and save inherited issue statuses by exact name or ID (#307). When setting a status by alias or type, use the first non-reserved status by workflow position, then by name and ID.

- Exercise the negotiated Projects startup and cursor pager in browser CI.
- Normalize notification delivery timestamps in CI's document-trash goldens and keep session activity writes consistent across project edit budget cases.
- Typed issue edits, including conflict retries, and issue discussion writes use selected callback inputs.
- **Webhook security upgrade.** Existing and new user-created webhooks scoped to all teams now receive public-team and workspace-wide events only. Flow recovers the team scope of events queued before the upgrade so eligible deliveries can retry or be redelivered from history. The delivery history records why an event was canceled if it falls outside the webhook's scope or the team cannot be determined. To receive private-team events, select the team explicitly as a member of that team.
- Let a team's last owner leave with a warning. Workspace admins can appoint a new owner. Team directories hide private teams the viewer has left, including for workspace admins.
- Keep document edits and other content or activity writes from invalidating workspace authorization. Retry directory and member-window reads when their authorization changes during the request.
- Give webhook routing and policy-scoped authorization epochs separate schema versions. Startup applies both upgrades even when the database already has a version 43 entry.
- Open the project activity composer on Update, like the reference (a saved comment draft still opens on Comment). Clip the phone issue description's 2px overhang so the column never scrolls sideways. The create-issue description uses the composer text colour in dark too. The editor placeholder spec now covers the document inline thread, the pulse composer and the pulse comment.

- Match the reference's composer text colour (comment and reply composers, the create-issue description, the project update composer: light `lch(20 1 282)`, dark `lch(90.826 1.425 272)`), the create-issue title colour, the reply composer's dark placeholder, the initiative summary's ink colour and the phone issue description's 12px side inset. The project comment composer shows no placeholder, as in the reference. The editor placeholder spec now also covers reply composers, loop instructions and template, recurring-issue and agent-skill editors.

- Roll cycles over on schedule without anyone loading the workspace. The server checks every minute; when the current cycle's last day is over, it completes that cycle, makes the next one current on its start day and moves unfinished issues into it. Cycle days begin and end at midnight in the team's timezone. Cycles missed while the server was stopped complete on their planned dates.
- Leave canceled issues out of cycle scope, capacity and progress. The legend's Started now counts started work only, not completed work. A completed cycle keeps the figures it ended with. Breakdown rows count completed work plus a quarter of started work.
- Cycles list:
  - Cooldown rows are 48px tall.
  - The legend draws its rules above the Started and Completed rows.
  - A planned cycle's icon is a dotted ring.
  - The scope icon sits on the row's centre line.
  - The phone header shows the team breadcrumb.
  - The cycle details card uses a lighter border.
- Match the reference's placeholder colours in composers (comment and reply composers, the create-issue dialog title and description, the project update composer: light `lch(66 1 282)`, dark `lch(39.452 1.425 272)`), its 15px/24px initiative description, the dialog title's letter spacing and the project update composer's letter spacing. The editor placeholder spec now covers the create-issue title, project update composer and initiative description, and asserts placeholder colours.

- Offer "No team access" for an application's app user on the consent screen and in Settings › Applications. An application without team access reads no team and its webhook delivers no team's events (an application webhook whose installation lost every team used to receive events from all teams, private ones included).
- Draw the "Type / for commands…" hint on the caret's own line in issue, project, document and create-issue descriptions (it sat about 12px above the caret), with the same slash-key box size as the reference. A Playwright spec checks every editor's placeholder against the caret at desktop and phone widths in light and dark.
- Return a compatibility sync manifest when query or resource windows cannot be served, including on deployments without a shared cursor key. Rebuild from a fresh cursor after conflicts and use authorized compatibility reads if conflicts persist.
- Reauthorize issue edits when concurrent workspace writes invalidate their permission check, and retry an edit the server turned away before saving it.
- Align project read budget, retry ownership, and revocation tests with point authorization and live policy checks.
- Keep inherited workflow states and repeated team and label records from being skipped at directory page boundaries (#292).
- Keep CI coverage for project write outages, classic realtime project visibility, and field-scoped metadata writes aligned with the current server paths.
- Check that display-only team edits use scoped metadata and that mixed edits retain the full write path.
- Project and initiative detail requests use record authorization.
- Remove `FLOW_PRESENCE_MINIMAL` from server environments. Send `X-Flow-Presence: minimal` for an empty heartbeat response. Requests without that header continue to return the roster.
- Remove `FLOW_DOCUMENT_RECORDS`, `FLOW_TRASH_RECORDS`, and `FLOW_DOCUMENT_RECORD_VERIFY` from server environments. Document and trash operations use the current authorization and write paths. Keep the existing `server.documents.checkpoints` YAML or `documents.checkpoints` Helm value for the checkpoint rollout.
- Remove `VITE_DOCUMENT_WINDOWS` and `VITE_TRASH_WINDOWS` from web builds. The client negotiates resource windows with the server and retains canonical document and history reads.
- Bind the API listener before journal repair and metadata preparation. Use `/api/live` for liveness and `/api/health` for readiness. Readiness and application requests return `503` with `Retry-After` during startup. Repair and catalog preparation resume from committed checkpoints. Tune the 4 GiB metadata spool cap with `server.database.metadataSpoolBytes` in YAML or `database.metadataSpoolBytes` in Helm, and leave room on the spool filesystem for reloads. Startup phase durations are available in logs and telemetry.
- Include a writable `/tmp` for the required metadata spool in the production image. Mount writable temporary storage when running the image with a read-only root filesystem.
- Decode only the paged issue bootstrap projection when its resident image needs rebuilding. Scoped writes reuse cached record indexes without decoding unrelated collections.
- Load only the workspace metadata used by team workflow reads, team display edits, team resource pins, and project update writes.
- Show the document canvas immediately when creating a project document or opening a document from search. Editing starts once the server confirms the document.
- Open newly created team documents and the issue composer sooner, dismiss the composer while an issue saves, and update issue breadcrumbs on title commit. Project link pins, filter and workspace menus, and saved views give earlier feedback.
- Hide stored triage suggestions that point to their own issue and remove them when those suggestions are regenerated (#285).
- Keep model-backed triage available in large project directories by reading only the fields needed for routing and permission checks (#301).
- Report SQL connection acquisition and individual identity and policy read timings for presence heartbeats (#297). Time recent visit upserts separately from authorization (#298).
- Reuse the paged issue bootstrap's resident image when a workspace write changes only fields the response omits, such as reactions on project updates.
- Defer API key activity writes until short HTTP requests and MCP tool calls finish. Retry presence authorization when a preceding heartbeat is still recording activity.
- Keep the workspace revision usable for point writes when an API key activity update is the only intervening change.
- Let issue record reads retry when their authorization revision changes during the request.
- Remove thread subscriptions when project and initiative comments are deleted.
- Revoke all access tokens in an OAuth refresh chain, including tokens issued before the local cache catches up.
- Use the canonical project detail reader when the installed revision cannot be verified, preserving text normalization and current actor names.
- Give large document row writes and packed saves a size-appropriate transaction deadline. Queue editor saves per workspace and release expired document indexes to keep repeated saves on the point path.
- Stage suggestion cleanup in the same transaction as label deletion.
- Show failed conversation-file attachments as failed writes in the agent's work log.
- Keep the confirmed workspace directory when opening an issue from a project, so Back can reuse it.
- Reuse caller-supplied idempotency keys on TypeScript SDK POST retries. The SDK and web client can retry POSTs on HTTP 429 with or without a key and require a key to retry 5xx responses and network failures.
- Remove `FLOW_INTERNAL_CONVERSATION_RECORDS` from deployment environments. Flow ignores it and uses the retained conversation readers for agent reply recovery and session tools.
- Remove `FLOW_INTERNAL_CHAT_RECORDS` from deployment environments. Flow ignores it and checks chat consent through workspace policy without copying metadata.
- Remove `FLOW_MCP_PROJECT_RECORDS`, `FLOW_MCP_ISSUE_RECORDS`, `FLOW_MCP_AGENT_RECORDS`, and `FLOW_MCP_WRITE_RECORDS` from deployment environments. Flow ignores these overrides and checks both the acting and requesting principals on the retained MCP adapters.
- Remove `FLOW_PROJECT_RECORD_MUTATIONS` and `FLOW_INITIATIVE_RECORD_MUTATIONS` from deployment environments. Flow ignores both overrides and selects the required records, with bounded handling for larger edits.
- Remove `server.database.legacySmallWrites` from server YAML and `database.legacySmallWrites` from Helm values. The server logs a warning and ignores the old YAML key. Eligible small writes use their point writers.
- Clients negotiate Sync V2 according to journal readiness and access permissions.
- Keep `FLOW_RECORD_PEER_SYNC=off` during the upgrade. Switch every replica together to use `on` for compact journal hints.
- Sync manifests advertise capabilities according to workspace readiness and viewer access. Project and initiative reads check access and return pages.
- Record reads require current writer coverage. Project and initiative query windows also need a complete journal and a shared cursor key. Compatibility listings remain available.
- Drop `VITE_APPLIED_REALTIME_CURSOR` from web builds. Reconnects resume from the last applied event, and tabs without a baseline recover one before advancing their cursor.
- Drop `VITE_SYNC_V2` from web builds. Issue and document detail startup negotiates Sync V2 with the server. Deployments without the required capability still use the compatibility bootstrap.
- Drop `VITE_PROJECT_QUERY_WINDOWS` from web builds. Project lists negotiate bounded windows, with the compatibility directory available when the server cannot serve them.
- Drop `VITE_INITIATIVE_QUERY_WINDOWS` from web builds. Initiative lists use authorized windows when the journal covers the workspace and the server can sign window cursors.
- Drop `VITE_PEOPLE_WINDOWS` from web builds. Members settings load the authorized people directory through resource windows when the server supports them.
- Drop `VITE_PICKER_WINDOWS` from web builds. Pickers load authorized candidates and keep restricted assignee pools scoped to the control.
- Drop `VITE_BOUNDED_BROWSER_CACHE` from web builds. Navigation snapshots use a 2 MiB cache budget and retained issue details use a 32 MiB budget outside the open editor.
- Enable Private for team-filed documents by default. The document keeps its filing team and explicit shares. To block new team restrictions, use `server: {documents: {teamRestrictions: false}}` in YAML or `--set documents.teamRestrictions=false` with Helm. Saved restrictions continue to apply.
- Let the assistant attach files from the current conversation to documents you can edit and insert file cards in open editors (#290).
- Allow document owners to choose Private for team-filed documents when `server.documents.teamRestrictions` is enabled in YAML (`documents.teamRestrictions` in Helm). The document keeps its filing team and explicit shares. Turning the setting off blocks new team restrictions and continues to enforce saved ones.
- Update DOMPurify to 3.5.1 to fix GHSA-hrxw-jjj6-2g2j.
- Update DOMPurify to 3.4.18 to fix GHSA-qm7q-q8h9-jg8q and drop the withdrawn picomatch advisory from OSV's ignore lists.
- Fix validation of the scheduled and manually dispatched browser acceptance workflow by setting its artifact output path in a step.
- Give compatibility bootstrap and export downloads independent admission. A busy route returns HTTP 503 with `Retry-After` immediately. Compatibility bootstraps have a 24-second work deadline. Traces and histograms report admission, time to first byte, and body duration (#291).
- Bound paged bootstrap queue waits and return a service-time-based `Retry-After` when the read gate is busy (#289). Track gate wait and read service separately, include the wait in first-byte deadline diagnostics, and exclude streams from the rolling interactive latency percentiles.
- Flush slow-request warnings promptly and report queue and export losses in warning summaries, counters, and the performance dashboard (#304).
- Return committed issue records before triage and collaboration cleanup. A durable worker retries follow-up work after a restart and also handles cleanup for other writes (#305).
- Save collaborative document bodies over the WebSocket and keep unacknowledged edits on the device for retry. Leaving the editor no longer waits for a body save (#284).
- Reduce work on bounded team, user, workflow state, and issue label pages under concurrent reads. Directory telemetry reports SQL connection and transaction waits, projection time, rows examined, and refusal causes (#292).
- Authorize project detail, updates, and history using the named project's teams. Issue label lists use the viewer's own team memberships to compute visibility and counts (#289).
- Keep agent task polling responsive with live credential lookups and background session activity recording (#295).
- Check only the resources named by a presence update and its response roster (#297).
- Check the named resource directly when recording a recent visit (#298).
- Authorize document attachment uploads using the document header and its grants (#299).
- Authorize document trash using the document header and look up only its notification recipients (#300).
- Load triage suggestions using point authorization. Manual refresh runs in the background and the suggestions card shows progress until the run finishes (#301).
- Size bounded label deletion work to the label and affected records (#294).
- Mark an Agent conversation read by updating its read stamp in bounded workspaces (#296).
- Record file attachments on the owning document in bounded workspaces (#299).
- Create and trash documents without taking the workspace writer lock in bounded workspaces (#300).
- Exchange OAuth authorization codes and refresh tokens in a credential transaction with retryable storage-busy responses (#302).
- Create projects and remove project resources without taking the workspace writer lock in bounded workspaces. Projects created from templates retain the template writer (#303).
- Fix project start date edits returning a conflict when the project already has progress history. The edit rebuilds the project's history from its issues.
- Reduce memory used by agent chat follow-ups and history reads in large workspaces. A reply still saves after the browser leaves the stream (#288).
- Restore the Move to team keyboard shortcut in paged issue lists.
- Keep Escape from leaving Flow when a page was opened directly.
- Keep project creation controls reachable and waiting labels readable while writes wait for workspace confirmation.
- Refresh issue history and affected records after issue actions without reloading the workspace.
- Keep joined teams visible in the Projects sidebar when authentication is disabled.
- Show who last edited a document and when, under its title: the owner's and last editor's avatars and "Updated 2min ago", counting up on its own. It opens the owner and last-edit popover. The header's "Edited" button is gone; "Show author names" and the history stay in the "…" menu.
- Add a Share button to the document header. Its popover lists who can open the document, lets people be added with a role (Edit, Comment or View), changes general access, shows the document's location and copies the link, with loading, empty and error states. The button appears once the server reports the document's access.
- Offer templates for an empty document as a plain "Template" button in the title row instead of a chip beside the icon. It lists workspace and team templates without a search field and is hidden when there are none.

- Include the last editor's name and avatar on document saves, add a team-aware document template picker API, and add a Share API for document access and direct grants.
- Save document titles and collaborative bodies without queueing for the workspace write lock in bounded workspaces (#284). Saves preserve revisions, check the collaboration and authorization inputs they used, and write only the changed document, linked project resources, and notifications. Slow mutation logs and telemetry identify any point-write retry or fallback.
- Show issue estimate changes immediately and restore the previous estimate if the save is rejected. Other issue properties now reflect pending edits as well (#286).
- Require description overlap for heuristic duplicate suggestions in Intelligent Triage. Issues that only share a title can still appear as related, and stored suggestions pointing to the current issue are hidden (#285).
- Speed up document saves, comment requests and issue edits in bounded workspaces by limiting authorization to the viewer's own membership, relevant grants and named records.
- Fix small project edits returning 503 in workspaces with a large people directory. Project edits select only the inputs they need, and metadata budget refusals include `Retry-After` (#287).
- Reduce the work needed to open a page of document history. When an authorization read runs out of work budget, the API returns HTTP 503 with `Retry-After`. Permission denials return HTTP 403.
- Let the delivery scheduler handle pending email when no mailer is configured, so confirmed writes do not start an extra delivery sweep.
- Keep issue batch results and triage scoring within the active writer's metadata allowance.
- Return cancellation before checking membership for bounded issue discussion writes that were already cancelled.
- Account for retained issue outlines by their allocated size so large lean workspace bootstraps fit the read budget.
- Reuse the installed project index when linking or deleting documents so unrelated project records stay off the write path.
- Keep workspace member order consistent when multiple people have the same display name.
- Return cancellation before checking membership for bounded issue writes that are cancelled before they start. Test session activity failures on the active authentication pool and compare agent-reply delivery rows after email dispatch completes.
- Honor the requested workspace and route after sign-in.
- Keep team resource reloads scoped to the workspace where they started.
- Load issue details when reopening a saved split view. On phones, tapping a row opens the issue and Back returns to the view.
- Show pinned project links in Team resources for people with access to the project, and localize the project link dialog titles in Simplified Chinese.
- Keep confirmed project updates visible while earlier reads finish. On phones, Activity opens with the composer accessible and project details closed.
- Show progress immediately when creating a document from Team Documents.
- Replay the original result when a public MCP or HTTP create is retried with the same key within 24 hours. The web client and TypeScript SDK keep the key across their retries and generate a fresh one for each new create.
- Keep document edits from scanning unrelated project records in bounded workspaces. The store indexes project IDs and reciprocal document links with the installed metadata, so saves and link changes can find just the relevant project rows. The budget tests check spool reads and use median request times to resist runner noise.
- Speed up the document PATCH and store point-write budget tests by importing their project fixtures directly. Both tests cover workspaces with 1, 400 and 2,000 projects and enforce their SQL, decoded-byte and elapsed-time budgets.
- Return confirmed API and MCP edits from their write results. Project links, issue relations, trash expiry, chat settings and document restores no longer depend on a second workspace or history read. Email delivery, project suggestion cleanup and Redis event delivery can finish after the response. Agent-run MCP calls with an idempotency key can replay a saved result after a disconnect without repeating the write. Older revision bodies remain available from document history.
- Exchange a single-use email sign-in token only once, including when the browser replays the sign-in effect.
- Always load issues in pages in the web build so startup can open large workspaces without downloading every issue (#281, #283). Remove the retired `VITE_PAGED_ISSUES` setting from Vite and Compose environments, Docker build arguments, and build scripts.
- Eligible SQLite databases use separate read pools.
- Insert the issue count literally in the translated project deletion confirmation.
- Load the full issue before enabling description-based copy actions on rows from the local store.
- Verify the workflow and project SQL work limits on the configured database, including MySQL, using isolated test workspaces.
- Fix people's changes being refused or left waiting while the server is busy with reads and background work. With bounded metadata under load, a small change such as creating a document could be answered 503 "The workspace is busy loading for other people" because concurrent reads held the whole metadata work budget; a change could also wait for the write lock for as long as the browser waited (one pin to Team resources waited 62 seconds), a scheduled workflow run could keep that lock while dozens of changes queued behind it, and signing a request in, `GET /api/auth/session` and `GET /api/account/bootstrap` took 10 to 60 seconds. Now reads can no longer use the share of the work budget kept for changes and for the sign-in check every request makes (an eighth of it, between 16 and 64 MiB; the change holding the write lock may use all of it, changes still queued for the lock, such as their authorization, all of it together unless a change holding the lock waits for it), and a change the budget refused under its lock waits to run again ahead of new reads (holding back at most another eighth from them), instead of being answered 503 at once; changes are served the write lock before background writers, and a background writer that held it for 2.5 seconds while a change waits gives it back at its next checkpoint before it writes anything, and runs again (background writers still get their turn); a change's waits for a projection slot, the COLD slot, work budget room and the write lock (in the writers of documents, issues, comments, projects, teams and workspace records) end 12 seconds after it arrived with a retryable 503 (`Retry-After: 2`), and nothing is written. Saving a view under load no longer fails almost every time: a view write whose authorization changed while it waited for the write lock is now decided again under the lock instead of failing back to queue for the lock again. Changes to labels, API keys, loop settings and other workspace records take their whole-policy metadata allowance (up to 192 MiB) once they hold the write lock, instead of holding it from reads and other changes for as long as they queue for the lock. On MySQL and PostgreSQL, session and account statements run on a small connection pool of their own instead of queueing behind metadata reads and writes for a connection. The memory bound of the work budget, authorization and write consistency are unchanged. Slow-request telemetry reports the new `write.work_wait`, `write.lock_wait` and `write.refused` stages and names a refusal's stage and cause; the response carries `Server-Timing` entries `write-work`, `write-lock` and `write-refused`, the server log a `write refused` warning, and the periodic `bounded metadata: cold path` line counts lock refusals, background yields and database connection waits. [Telemetry](docs/telemetry.md)
- Add a real-browser acceptance harness for production Docker images, upgraded synthetic workspaces, and concurrent API traffic, with nightly and manual MySQL runs. See `docs/acceptance.md`.
- Finish confirmed sign-ins, push device removals, and durable issue edits while their follow-up reads run. A busy account read can be retried from the destination after sign-in, and a busy device or issue read no longer makes a saved change look unsuccessful.
- Skip workspace reloads when the Pulse scheduler advances a delivery cursor for an empty batch, keeping timelines and issue navigation responsive.
- Production and egress images use the Go version required by `api/go.mod`. The server stops at startup if the runtime cannot track metadata memory use.
- Keep project issue totals accurate after a reaction or recurrence timing edit on a reloaded workspace. Full issue writes also reuse progress history checks for unchanged projects, avoiding repeated reads of their stored histories.
- Include the measured runtime of the document save budget test when balancing SQLite API test shards so the bulk triage reorder comparison has time to finish.
- Fix CSV imports, workspace writes that move issues between projects, and other changes to a project's issue count failing with "this change conflicts with a change made at the same time; try again" after project progress history left the workspace snapshot. The in-memory snapshot no longer carries the stored history, so every such write saw its project row as changed by someone else, and retried until it gave up (about 20 seconds per import on MySQL). A write now compares and merges a project row with the stored history it keeps, so only real concurrent changes conflict and the stored history is preserved.
- Move project progress history from workspace bootstrap to `GET /api/projects/{id}/progress-history` (#283). Project detail's five deprecated history properties return empty arrays for this release. The project overview loads the chart separately. Opt-in storage compaction keeps recent weekly values, older monthly samples, and a single stored series. See `docs/project-progress-history.md` for rollout and rollback.
- Fix leaving a document while its edit is still being saved giving no feedback for as long as the save took (#284). Clicking a breadcrumb or navigation link now shows a "Saving…" notice at once, goes on to the new page when the latest edit (including text typed during the save) is acknowledged, and, if the save fails, stays on the page with Retry and Stay on page actions. The edit is never discarded and the page is never left before it is saved.
- Fix saving a document taking up to about 10 seconds in large workspaces with bounded metadata (#284). Before a body save, rename or project link change, the write waited (up to 2 seconds per attempt) for a decoded copy of the whole workspace (every project's history and every document's body) whenever another write had installed a new version of it, and then still wrote; with 2,000 projects a save took about 1.7 seconds on SQLite. A document save now reads only the document, its subscriptions, the projects it links or unlinks and the access data the save checks, and writes only the document's row and the changed project rows, so its time, SQL statements and decoded bytes no longer grow with the number of projects, issues and documents in the workspace (with 2,000 projects 20 to 55 ms on SQLite and 60 to 110 ms on MySQL, against 12 to 25 ms and 45 to 65 ms with one). Authorizing a save that adds a project link no longer reads every project's record either. Saves that change favorites, or that the fast path cannot make exactly, keep the complete write. Responses, stored records, journal entries, events and realtime updates are unchanged. A slow document save is now logged as one slow workspace mutation with the time of each stage from the request's arrival: authentication and authorization, the request body, the edit check, the write's own stages (point reads, display check, callback, publication, lock wait, records, commit) and what follows the write.
- Fix creating a document linked to a project taking about 10 seconds, and timing out in large workspaces, with bounded metadata (a team document took under half a second). Linking the document adds a resource to one project, but the write read the identity of every project in the workspace twice, then rewrote and compared the whole projects collection for a project progress rebuild that rebuilt nothing. The linked project's row is now written on its own, and only that project's ID is read to find it, so the cost no longer grows with the number of projects (with 2,000 projects a linked create now takes about as long as a team document). Deleting a linked document, linked document edits that fall back from the resident document write, and project edits that change teams or the update schedule use the same point write; an edit whose project progress is rebuilt (a new start date) keeps the complete write. Responses, stored records, journal entries, events, realtime updates and authorization are unchanged. Portfolio document and project writes now also appear in the slow workspace mutation log.
- Keep visible document details available when API key usage advances the stored metadata revision or an unrelated membership change advances the authorization epoch. Concurrent readers on a replica share the workspace refresh.
- Fix team members (not team owners or workspace admins) being refused with "Team membership required" when they added a link or a new document to Team resources. Teams created through the API never stored their pinned-resource permission, and the write check read the unset value as owners-only although team settings show it as "All members". An unset team permission now counts as its "All members" default, and new teams store it.
- Fix confirmed creates being reported as failed, or not opening, while the workspace refresh that follows them is slow or answers 503 (#282). Project Overview → Create new document opens the new document at once and adds its project link from the create response. Team, cycle, initiative, project, release, customer, inbox, settings and draft actions refresh the workspace behind the confirmed write instead of waiting for it. A change held for workspace confirmation also asks the account again (after 1, 2 and 4 seconds) while it waits, when an account read was busy or the cached view was still settling, instead of waiting for the bootstrap alone.
- Add a browser test of document creation and Team resources with authentication enabled against the real API (`npm run test:e2e:auth-creates`, run in CI): a non-owner member in a public and a private team, cold, after a cached reload, and with a slow or failing workspace refresh.
- Load the team Loops directory when visiting Loops so Overview and Documents can open while its code is still loading.
- Verify that writes after a cached workspace switch wait for live account confirmation and can proceed while the full workspace bootstrap is pending.
- Give SQLite route-sweep fixture connections the same write wait as the store so revision updates can run alongside API key usage writes.
- Round the weighted triage similarity terms consistently so the candidate index and scan agree in coverage builds.
- Finish confirmed saves, creates, and membership changes as soon as the server accepts them. Follow-up metadata and list refreshes run in the background, and dialogs and editors can finish while reads are slow or busy. CI tests the core write flows with authentication enabled and metadata reads held or returning retryable 503s.
- Fix the workspace bootstrap answering 503 again and again in workspaces whose decoded workspace image is larger than the decoded-image cache budget (#283), which kept a cached workspace from being confirmed and document creation from being sent. With bounded metadata, every `GET /api/issue-records/bootstrap` decoded the whole workspace image, found it too large to keep and threw it away, under a lock that queued the next request behind it; one decode took over 30 seconds. A workspace's image is now built at most once per version and budget, in the background and shared by every request that needs it; the build stops as soon as it passes the budget, and later requests go straight to the bounded projection, which answers the same bytes. A request waits for a build only up to halfway to its 12-second bound (2 seconds at most) and stops waiting when it is cancelled. Slow-request telemetry, traces, the server log and the deadline's `Server-Timing` now report the image lookup, the build role and wait, the decode time, the image size against the budget, the collections that dominate it, the refusal reason and the path that served the request, and the periodic `bounded metadata: cold path` line counts the skipped builds (see `docs/telemetry.md`).
- Fix document creation never being sent while a workspace shown from its cached copy could not finish loading (#281). A change held for workspace confirmation is now sent as soon as a fresh account read confirms that the signed-in person is the one the cached view belongs to and is still a member of that same workspace, without waiting for the full workspace load, which keeps loading or retrying in the background. Changes still wait (and still show Cancel) when that check cannot confirm access, and are dropped unsent when the workspace refuses access. On the server, `GET /api/issue-records/bootstrap` now sends its response status within 12 seconds of arrival or answers 503 with `Retry-After: 3`, instead of staying silent until the browser gave up at 30 seconds. Its waits for authorization, a metadata read slot, the projection budget and metadata work previously each had their own timeout (20 seconds for the read queue alone) and added up past the browser's deadline; with record hydration the status also waited until the whole response had been written to the disk spool, and now goes out first. Slow-request telemetry reports the new `metadata.read.queue`, `bootstrap.read`, `bootstrap.prepare`, `response.first_byte` and `response.first_byte_deadline` stages and names the stage that reached the bound. [Telemetry](docs/telemetry.md)
- Fix document reads authorizing from an outdated copy of a document's permissions (#278). With bounded metadata, when a replica's installed workspace copy was behind the database and the current permissions could not be loaded directly (a large workspace row), document comments, history, detail and reference checks could still answer from the older copy, so a viewer whose access had just been removed could still read the document. Such reads are now refused with a retryable 503 (`Retry-After`) until the replica catches up; an older copy can still deny access but never grants it.
- Fix `GET /api/teams`, `GET /api/users` and `GET /api/workflow-states` answering 503 "Workspace snapshot is busy" in development mode (authentication disabled) with bounded metadata enabled, once a workspace had more than 50 teams, team settings and workflow states (or users and members) together (#275). These directories now read whole collections instead of a record batch.
- Fix the "Waiting for the workspace to be confirmed" notice covering the Create project button. While the New project dialog is open it reports the wait itself, so the notice steps aside and the dialog's Create and Cancel buttons stay reachable by pointer and keyboard; the notice returns when the dialog closes and writes still wait. (#280)
- Speed up document comments, document history and the document list with bounded metadata (#278, #279). `GET /api/documents/{id}/comments` and `GET /api/documents/{id}/history` now authorize from the document's header (identity, links and grants, plus the version list for history) instead of loading its current body, skip the scan of every project for a signed-in session, and read only the requested comments or version bodies. History no longer opens a second read that projected the viewer again. Before answering, each checks once that the workspace's authorization has not changed since it was authorized; if it has, the request is authorized again, so a revocation during the request is honored. The plain `GET /api/documents` list builds the viewer's projection once, during authorization, instead of twice, and checks authorization once before sending instead of once per document, so its SQL statements no longer grow with the number of documents. Visibility, API-key team restrictions, filters, ordering and response bodies are unchanged.
- Fix slow project detail, updates and history under load in workspaces with many teams and projects (#277). Team visibility is now decided with lookup tables built once per access check instead of a scan per team, which took about 100 ms of CPU for 4,000 teams. With bounded metadata, `GET /api/projects/{id}/updates` reads only that project and its updates, without update snapshots, and windowed pages encode only their own updates. `GET /api/projects/{id}/history` and `GET /api/initiatives/{id}/history` reuse the access the request's authorization already resolved, checked again live, instead of resolving it a second time. Responses, redaction and authorization are unchanged.
- Speed up `GET /api/issue-labels` with bounded metadata in large workspaces. The label directory now builds only the visibility it needs: team access, labels, label groups and the projects and initiatives that count each label. It no longer loads the member directory, invitations or favorites. Candidates are selected from keys read in that single pass, with no second pass over every label. A page checks live authority once before and once after its items, so its SQL statements no longer grow with the page size. Visibility, ordering, filters, counts and cursors are unchanged. Slow-request telemetry reports the new `directory.projection`, `directory.select`, `directory.authority` and `directory.encode` stages. [Telemetry](docs/telemetry.md)
- Fix `GET /api/teams`, `GET /api/users` and `GET /api/workflow-states` answering 503 after about 15 seconds with bounded metadata enabled (#275). These directories no longer wait for a whole-workspace decode: they read the caller's teams, team settings, member directory and workflow states from the installed metadata, keeping team visibility, workflow inheritance, filters and pagination unchanged.
- Fix document and project creation waiting silently while a workspace shown from its cached copy retries its load. A change held for workspace confirmation now shows that it has not been sent yet, with Cancel and Retry now. It is sent once when the workspace is confirmed, and fails with a retryable error after 20 seconds instead of waiting forever. The Create project dialog shows the wait inline and lets you cancel it. (#274)
- Stabilize the workspace creation comparison by waiting for loop contract commits, and pin the acknowledgement times in the large document checkpoint fold test.
- Default document checkpoints to on for MySQL and PostgreSQL after writer rollout confirmation. SQLite stays off by default and retains large full-save packing when upgrading from migration 38. To disable checkpoints, use `server: {documents: {checkpoints: false}}` or Helm `--set documents.checkpoints=false`. Drain pending receipts before unpacking. [Document checkpoints](docs/document-checkpoints.md)
- Reduce idle scheduler CPU by reusing the OAuth client registry for webhooks, reading only Pulse scheduling member fields, and selecting chat workspaces by their replay cursors.
- Run the bounded metadata rollback comparison on PostgreSQL and wait for each Loop output contract to commit before the next test request.
- Fix duplicate releases in the response when linking an issue to a release retries after a concurrent database write.
- Account for bounded JSON response capture bookkeeping in all builds and temporary buffer allocations in race builds.
- Guard bounded JSON writes and publication against unsupported payload types. Cover milestone and update mutations on all three databases and check webhook and realtime wire bytes.
- Fix 503 responses when writing milestones, project updates, or initiative updates with bounded metadata enabled.
- Fix MySQL startup hanging with a one-connection pool when recording a full-text index rebuild.
- Sync V2 delivers an atomic collection invalidation when issue projection exceeds its work budget. Projected summaries stay charged to the realtime budget through delivery.
- Guard legacy Pulse and workflow schedule reads so bounded stores use their installed metadata source.
- Reduce memory allocated when bounded metadata writes large issues, documents, comments and projects. Large bodies are encoded into pre-sized buffers, and admission now accounts for the discarded buffers left by encoders that still grow.
- Reduce idle delivery scheduler work by selecting due notifications for each channel before loading email-rendering data. Email digests now back off when a recipient or a document access check is temporarily unavailable, and record successful sends even when the scheduler is shutting down.
- Add opt-in OTLP telemetry for API performance, browser health, and memory spikes. Flow keeps interval memory peaks and a rolling local snapshot for restarts, and can capture local profiles at memory thresholds. Existing telemetry environment variables remain supported during deprecation. The privacy allowlist now applies to all exports, including legacy deployments. [Telemetry](docs/telemetry.md)
- Require a signed-in session for browser telemetry and give it separate rate, queue, and series limits. Preserve HTTPS and the destinations of legacy metrics and traces, retain pending crash snapshots until the collector acknowledges them, and report memory pressure from the cgroup whose limit applies. [Telemetry](docs/telemetry.md)
- Fix bounded issue bootstrap returning a retryable 503 when canonical team policy spans several SQL pages. Team policy page transport now releases its per-page encoded and hydration budgets while the outer reader keeps the aggregate retained-policy limits, so authorized reads that fit the admitted work budget continue to serve after a normal metadata write.
- Deleting an issue moves editable sub-issues to the trash, deepest first. Read-only branches stay in place. Restoring the issue brings back the sub-issues deleted with it. A family of more than 1,000 issues, counted across every level, is still refused. `?subIssues=keep` still detaches the direct sub-issues instead.
- Fix issues with very long descriptions, such as one that escapes to about 13 MB of JSON, not getting triage suggestions and not being editable with bounded metadata on: rewriting such an issue reserved over 400 MB of metadata work and was refused. A rewrite now decodes the stored issue once for its comparisons and statistics, reserves each encoding while it is made, and charges the decode by what it can allocate, so it fits the default work budget with the same memory bounds.
- Fix large documents that could not be created or saved: document create and update requests (`POST /api/documents`, `PATCH /api/documents/{id}`, the MCP document tools and the editor's saves) accept bodies up to a new document request limit (`server.documents.requestBodyMaxBytes` in the config file, `documents.requestBodyMaxBytes` in the Helm chart; by default the largest document the metadata work budget admits, at least 16 MiB) instead of 16 MiB, and a signed-in caller's request over 1 MiB is no longer cut short by its authorization check. The body is decoded once, streaming the content into the document under the metadata work budget; a body over the limit gets `413`. Other JSON requests keep 16 MiB. [Document request size limit](docs/configuration.md#document-request-size-limit)
- Large collaborative documents can save compact edits with `server.documents.checkpoints` enabled. The database durably records each acknowledged edit, shares unchanged body chunks between revisions, and rejects stale full saves. The editor keeps one save in flight and backs up unsaved edits locally for reload recovery, including when checkpoints are disabled. [Document checkpoints](docs/document-checkpoints.md)
- Release reserved metadata work when a document checkpoint cannot read the former-member directory.
- Clarify the editor's local backup warning and its recovery instructions in Simplified Chinese.
- Add `/app/flow-api documents check` and `/app/flow-api documents unpack` to check and convert document storage after using checkpoints. Unpack restores full inline bodies and compatible history. Rolling back this release still requires the matching pre-upgrade backup. A server with checkpoints disabled warns at startup when it finds packed records. [Rollback guide](docs/document-checkpoints.md#downgrade-the-binary)
- Speed up saving large documents with bounded metadata on. Comparing, compacting and copying a stored record, measuring its encoding and encoding its strings walked the record one character at a time, so saving an edit to a document of 24 MB took over a minute where legacy reads took seconds; these steps now copy runs of characters that need no escaping at once, with the same output and the same memory bounds.
- Fix bounded metadata falling back to legacy reads at startup when one record, such as a document with tens of megabytes of content, needed more than a fixed share of a metadata operation's work, whatever `FLOW_METADATA_WORK_BYTES` allowed. One metadata operation, and one record in it, may now use the whole metadata work budget when that is larger than 256 MiB, reserved from it before the record is decoded, at startup and in requests alike: a document that bounded admission accepts can be opened, listed and edited as before. Bounded startup needs a work budget of at least 194 MiB. Reading a stored record of tens of megabytes no longer walks it from the start for every 16 KiB, which made editing such a document take minutes. A record that still does not fit is refused with a `record_work_limit` warning that names the collection, the record's measured cost and work, the per-record limit and the setting to raise, instead of the process budget.
- Reduce peak memory when opening workspaces with long project progress histories and bounded metadata enabled. Startup checks stored history headers, rebuilds missing histories one project at a time, and creates history indexes only when a reader needs them.
- Paint the document title before preparing the editor, and speed up opening documents with many mentions in large workspaces.
- A workspace larger than 1 GiB can use the full [metadata disk budget](docs/bounded-metadata.md#tuning).
- Fix Sync V2 answering 403 "You don't have access to this workspace" to an authorized session when an unrelated metadata write, such as recording an API key's first use, committed while the request resolved access. The server now resolves access again against current authority (up to three times) and answers 503 with `Retry-After` if metadata keeps moving; removed members, revoked keys and other real access changes still answer 403. Sync streams send a reconnect hint instead of closing silently in the same case.
- Fix slow startup with bounded metadata on for workspaces with many projects that have long progress histories. Each spool write looked at every remembered frame of the workspace source, so a start took quadratic time and 2,300 such projects did not finish opening within minutes; startup now finds the affected frames directly.
- Merging, deleting or moving labels to teams updates workflow actions and Loop triggers and filters. Workflows limited to one team use its available copy, and required filters that lose their label stop matching.
- Batch triage suggestion writes and their catalog updates to reduce database work when many issues enter triage together.
- Fix bounded workflow runs on issues with large editor state by validating borrowed frames against the issue collection's logical range.
- Batch reciprocal project links on initiative writes, and reduce catalog, publication and project progress work on bounded metadata writes.
- Speed up bounded metadata writes for projects, initiatives and issues. Issue edits read a project's progress histories only when they need to update them.
- During graceful shutdown, stop periodic workers and realtime streams, drain HTTP requests, then stop detached work. Loop runs and replies stopped by a restart are marked interrupted. Worker joins are bounded so a stuck worker cannot delay the remaining shutdown steps indefinitely.
- Fix MySQL record journal deadlocks when transactions edit metadata in the same workspace or overlap catalog backfill, in both trigger and application capture.
- Fix creating an issue in a project with a long progress history (for example a start date years back) failing with 500 when bounded metadata is on. Issue creation no longer reads the project's progress histories, and the memory estimate for encoding a record no longer counts empty optional fields, which made such a project cost hundreds of times its size. A metadata write that needs more than the whole metadata work budget now answers 503 without `Retry-After` instead of 500; writes refused under contention keep the retryable 503.
- Issue Resources now loads and caches supported site favicons for ordinary links at read time, while known brand icons and the generic link glyph keep their existing fallbacks.
- Renamed bounded metadata Go files by domain and updated their embedded inventory references.
- Renamed phase-coded tests and helpers and updated CI selectors while keeping existing test timings.
- Project template issues can start in a chosen workflow status: the template issue composer has a status button, the template API accepts `stateId` on each template issue (it must be a status of the issue's team), and projects created from the template start those issues in that status. The project template pickers, phone counts, label creation, team defaults on the team templates page and zh-CN copy follow the design reference.
- **Default change.** Uploads can be up to 100 MB (was 20 MB), and operators can change the upload limit (`server.storage.uploadMaxBytes` in the config file, 100 MB by default; `storage.uploadMaxBytes` in the Helm chart, which renders it into the config file). It is a config-file-only setting: no environment variable sets or overrides it. The one limit covers issue, document, comment, update, customer request and loop attachments, Agent composer files, prepared REST and MCP uploads and files attached from a URL, and the web app checks files against it before sending them. Uploads now stream into storage instead of being held in memory, and S3 receives large files as multipart uploads, so a larger limit does not raise the memory a request uses. A file over the limit is refused with 413 and leaves nothing in storage.
- SQLite, MySQL and PostgreSQL all require bounded metadata, record hydration and a complete journal and catalog. Startup repairs gaps before serving. Clients use the sync features the server advertises.
- MySQL can record changes in Flow when the account cannot create triggers. The default capture mode (`auto`) can choose this even when old triggers remain. Later automatic starts keep that choice. Follow the [MySQL trigger checks](docs/bounded-metadata-activation.md#mysql-without-trigger-authority) before upgrading.
- Team membership, collaboration activity, and other timestamp-based lists now sort correctly within the same second. The startup migration converts SQL timestamps on SQLite, MySQL, and PostgreSQL. Stop older API replicas before upgrading.
- Bounded project and other resource connections retry when a concurrent write changes their snapshot, with a fresh check of the API key. Workspace renames preserve pending journal changes, and replicas can adopt late writes under the new key.
- With bounded metadata enabled on SQLite, standalone reads can run alongside writes, metadata lookups do less spool I/O, and legacy writes reuse installed project data. Loop contract updates load only the metadata they use. Sync V2 can return an empty reset after a concurrent resource change. Credential changes preserve session authorization for concurrent issue bootstrap, issue writes, and saved-view mutations when workspace policy still matches. Issue authorization retries with fresh team access when a concurrent write changes that policy.
- Fix follow-ups in an issue's Agent session timing out (504) and never being saved while the workspace is under load. In legacy metadata mode, posting a reply, approval, retry, feedback or agent activity to an issue's Agent session checks the session and its issue with scoped reads instead of waiting for a whole-workspace projection; edit access, application, approval and version checks are unchanged. If a follow-up still cannot be sent, the thread says so, keeps the typed text, and offers Resend.
- Fix completed Agent replies failing to load with "The workspace is busy loading for other people" while the workspace is under load. Reading an issue's Agent session (in the comment thread and through the `get_agent_session` MCP tool) in legacy metadata mode checks the session and its issue with scoped reads instead of waiting for a whole-workspace projection. If a reply still cannot be loaded for a moment, the thread says so and offers Retry instead of reporting that the agent ran into an error.
- Metadata errors and the affected API logs omit credential and request values. Metadata writes and seed batches check allocation sizes before reserving memory.
- Fix API memory exhaustion when commenting on or editing issues in workspaces with many projects. Single-issue writes in legacy metadata mode authorize against the viewer's policy and the records the request names instead of copying the whole workspace, snapshots share project progress histories instead of copying them, and the remaining full-workspace authorization reads wait for the shared projection budget.
- Reduce memory used by legacy comment-action reads and avoid duplicate workspace projections for drafts, recurring issues, bulk issue moves, settings lists, resource preferences, the feed, reviews, and search suggestions.
- With bounded metadata, team settings, team membership and team resource requests no longer fail with 403 "This resource is outside your teams" when an unrelated write (such as API key usage tracking) lands mid-request. Flow checks access again, and still refuses members removed from the team, demoted admins and revoked keys.
- CI runs long triage, loop, workflow and large-row comparisons on separate shards and gives large fixture purges their own deadline.
- Realtime projections wait briefly for shared memory during bursts, so viewers can receive updates as capacity frees up.
- Loops can quote text from authorized Word attachments and inspect JPGs with an image-capable model. Unreadable files and unavailable image input are reported per attachment so the audit can continue.
- The keyboard skip link moves focus to the page content even when the page is still loading.
- API restarts no longer re-run the metadata search reconciliation when the previous run completed under the same indexing rules; the server starts serving without walking every project, document and initiative again or pruning an index that is already current. A rules change or an interrupted run still reconciles, resuming from its checkpoint.
- New documents created from a team page or the command menu open at once; the workspace refresh that used to run first (a full issue bootstrap on large workspaces) now runs in the background.
- The OAuth authorization-code exchange no longer returns 429 when MCP clients have used up their address's request budget. MCP, OAuth, upload links and signed file links each keep their own unauthenticated budget and `Retry-After`.
- Issue comments, personal API keys, and other workspace writes return HTTP 503 with `Retry-After` when their pre-write membership or role checks cannot reach the database.
- Agent task polling checks only the listed sessions and their resource permissions. In legacy metadata mode, issue bootstrap and resource reads share a workspace projection budget.
- **Default change.** Flow's web client uses the local issue store in all workspaces when the server supports sync v2. First visits load issue summaries and workspace metadata. Repeat visits catch up from the journal. Operators can set `FLOW_LOCAL_STORE=off` to clear retained issue data and use network reads.
- The web client removes its retired workspace snapshot database on startup and uses a single entry in development and production.
- Issue edits that notify a subscriber keep the local issue list available across reloads. The web client records fixed reason codes when it discards local data.
- Canceled issue creates and edits, project lists, and Pulse acknowledgements return a JSON error instead of an empty success.
- Database connection failures return HTTP 503 with `Retry-After`, including during credential checks and writes. Session cookies are preserved during an outage. Open realtime streams signal clients to reconnect.
- Bounded replicas read issue details, history, lists and groups from a current SQL snapshot when the route only needs issue records and policy. Workspace reloads keep using journal deltas after concurrent writes invalidate two install attempts.
- Bounded metadata writes return a retryable 503 when concurrent work exhausts their budget or database lock retries. Saved-view mutations and project and initiative point reads return the same response when contention prevents their authorization checks.
- Canceled workspace reloads and failed COLD refreshes preserve their cause. Issue query and sync failures log redacted driver codes. Recognized connection failures during issue reads or legacy pre-write reloads, and stale issue authorization reads, return 503 with `Retry-After`.
- Bounded project edits select the affected reminders, progress inputs and linked documents.
- Document creation and deletion use selected records for project links, audit and trash.
- MCP document deletion uses the same bounded writer as HTTP deletion, with the same private-team and API-key permissions.
- Bounded replicas create, edit and delete saved views using selected records and resolve public view links without loading the full workspace.
- With bounded metadata enabled, both issue delete URLs use selected issue, content and metadata records. Deleted issues retain their trash links and can be restored through the existing trash endpoint.
- Bounded workspace search filters and sorts projects and documents using catalog summaries and reads text after visibility checks. PostgreSQL and SQLite batch trigram lookups across collections. SDK and MCP document search reuse indexed candidates and normalized text.
- Removed unused internal code
- Documented peer journal sync and metadata catalog activation for bounded API replicas.
- Bounded peer sync refreshes the installed metadata before publishing a peer edit.
- Bounded issue creates, edits and discussion writes retry temporary metadata-budget refusals before running their callbacks. Sustained contention returns a retryable 503.
- Peer sync preserves realtime event order across SQL sequencing and delayed Redis hints, reducing avoidable client resyncs.
- The shared Redis result tier is opt-in. Enable it with `FLOW_REDIS_CACHE=on` for stable, repeated searches.
- Incremental metadata reloads reuse the revision stamp already read in the same SQL snapshot.
- Realtime source builders skip projection when their source revision changed while waiting. Requests waiting for that same revision share the failed version check.
- MySQL groups workspace-wide comment and activity reads using the existing resource-order index.
- Bounded MySQL content hydration reports the same first malformed record as legacy hydration.
- Bounded peer reloads reuse prepared metadata when the journal advances and the live SQL metadata revision and journal generation still match.
- Realtime source and policy cache hits can finish while other keys are being built.
- Sync changes retry with one complete transaction after two source-version races, with a cursor for the rest of the page.
- Bounded application authorization and listing fetch small installation records in one SQL read.
- MySQL full-text issue search avoids fetching issue bodies when their stored list projections are available.
- Single-issue updates reuse the SQL row they already hold locked.
- Bounded peer reloads retry a raced publication outside the workspace writer lock once before using the locked fallback.
- The bounded member directory fetches small application installations in one SQL read.
- Realtime delivery checks the source revision and authorization epoch in one SQL read.
- Redis metadata search skips the shared cache lookup and fill until a replica sees the same terms for a caller three times within 15 seconds.
- The bounded issue bootstrap reuses encoded project, initiative and document fields across workspace generations that share those collections. Authorization and request-specific fields are evaluated for each read.
- Bounded project edits and peer reloads prepare their changes before taking the workspace write lock. Project, initiative and document reads can reuse matching resident collections and their ID indexes.
- Bounded MySQL metadata search batches full-text candidates across collections, uses covered catalog pages when available, and parses each selected row once to build the search result.
- Bounded replicas size their decoded caches, admitted work and COLD projection concurrency from `FLOW_METADATA_MEMORY_BYTES`. Read-only projections share decoded inputs and return owned copies. The image cache accounts for decoded allocations and evicts least-recently-used workspaces.
- API replicas share authorized metadata search results through Redis. Viewer memberships and eligible projected sync pages are opt-in. Entries expire, use a configurable memory budget and fall back to the database when Redis exceeds its deadline.
- The local-store trial shares one realtime connection across tabs and saves supported issue edits before sending them. A new tab can retry saved edits when the connection owner closes, and conflicting edits show the latest server value.
- Local-store tabs recheck workspace access when brought back to the foreground or back online, even while another tab holds the sync lock.
- The local-store trial retains authorized pages of issue activity and archived issues. It checks the current workspace before reuse and evicts older pages first when space runs low.
- Eligible issue lists render committed IndexedDB records and apply live journal changes without a second in-memory mirror. The local-store trial keeps its database across web builds with the same storage schema.
- The workspace-allowlisted local store trial restores eligible issue lists from IndexedDB after checking the signed-in viewer's sync cursor. Repeat visits fetch bounded changes, and revoked access or an expired cursor clears the retained data before rebuilding.
- The opt-in local store mirrors authorized workspace summaries and sync journal changes in IndexedDB for shadow verification. Workspace rendering continues to use the existing loaders.
- With bounded metadata on, the workspace bootstrap (`GET /api/issue-records/bootstrap`) of a workspace with many projects and long progress histories answers as it does with the flag off instead of refusing every request with 503: it admits the memory its decoded headers actually take, and exchanges that admission for the response's when it starts writing. The response encoding reads each record once, which makes large bootstraps several times faster.
- `/app/flow-api metadata-prepare` repairs the record journal and completes the metadata catalog in one foreground run, including upgrades from SQLite canonical rows stored as text.
- Bounded integration delivery retries preserve captured network inputs, HTTP-accepted raw JSON bytes and atomic publication without loading complete workspaces.
- Bounded batch updates retain response values while releasing completed mutation work before triage.
- Bounded workflow execution and the due-workflow scheduler preserve action order, large editor values, failure and retry history and atomic publication without loading complete workspaces.
- Bounded issue writes persist from exact stored frames and recurring issues release their preliminary reads, preserving stored values and history.
- Bounded authorization preserves team-membership, escaped-route, file-signing, workflow-run and update-preview decisions. Trash restore authorization retains release-pipeline team ownership and feature checks.
- Selected collection, project, initiative and team-resource requests use owned authorization reads in bounded mode. Small team-policy rows share their existing SQL page, preserving permission decisions and response values.
- Bounded metadata preserves large document and project edits during issue-write conflict retries, including deeply nested JSON, without hydrating the whole workspace.
- Cold metadata reads keep their original JSON decoding under the replica's single cancellable cold slot, independently of active hot-request reservations.
- Bounded GET and HEAD requests for issue filter suggestions reuse the existing membership authorization without loading a complete workspace.
- Bounded metadata projections measure PostgreSQL numeric member and favorite fields as text, preserving issue-edit and document-read responses.
- Public issue links and issue filter suggestions work without loading the whole workspace. Shared links read the issue and its comments. Filter suggestions count visible issues one at a time.
- Bounded metadata preserves stored membership snapshots during issue team moves and project-update order and duplicate entries during scheduler writes. Selected settings use the cancellable cold facade, and issue-row ownership transfers avoid duplicate admission.
- Bounded metadata sets an issue's releases (both issue routes) and creates recurring issue instances with their recreated sub-issues in one transaction, selecting only the releases, pipelines and creation references they read, with the same responses, history, SLA effects, numbering and published events.
- Bounded metadata preserves chat session saves and read markers, issue relations and cycle scheduling through large inline records, with owned cold authorization and reload admission. Issue persistence retains field-history boundaries across memory-limited batch flushes.
- Bounded metadata admits live JSON and event-snapshot work separately from temporary decoding and traversal, and streams large project bodies through canonical writes while preserving transaction-size limits and journal capture.
- Bounded metadata supports issue creation, collaborative editor snapshots, 1,000-issue batch edits and their triage suggestions with admitted live work, preserving permissions, transaction effects and old-client responses. Large inline collections retain their entries through reload and row writers; loop settings and drafts use a cancellable single-replica legacy facade.
- Batch issue updates (multi-select edits and team retirement) run through a dedicated bounded writer in bounded mode, with the same single transaction and event as before, including 1,000-issue batches and collaborative editor snapshots.
- Label groups read the same in every label menu: the ⌘K "Add labels…" step and the bulk "Change or add labels…" list a group as one row (its box ticked or mixed and its selected label named) that opens the group's labels, with "Remove all labels" first and team and workspace sections; label filters and the filter chip's value list read "Group › Label" with the 9px dot; on phones a group's labels replace the labels sheet under a search field named after the group, with no Back row; group labels use the 9px dot and the strong ink, and picker headings start their text 8px down. Bulk label lists no longer offer other teams' labels.
- Label pickers show a label group on one row everywhere, desktop and phone: the group's icon, name and submenu marker share the label rows' columns and a long name ends in an ellipsis instead of wrapping under the icon. A group with a selected label leads the list with a ticked box and names that label, team labels list under their own "Team labels" heading, a frequently used label names its group, a search of three or more characters (two for Chinese) lists a group's labels as "Group › Label", and choosing a label in a group closes the picker. On phones the group's labels replace the sheet (with a Back row) instead of opening off-screen, group rows show no marker, selected labels lead the sheet without a heading, and section headings and dividers match the desktop picker's. The row menu's Labels opens the same picker, initiative pickers show initiative label groups (one label per group, new labels created in the group), and a selected label's box in the issue labels picker is filled again.
- Issue updates through the issue records API read only the viewer's projected teams, memberships and directory and the destination project and cycle in bounded mode, and the bounded issue writer now moves issues between teams (locked numbering, same-named labels, destination workflow and SLA rules, attached documents, notifications only to subscribers who can open the moved issue), saves legacy and collaborative editor snapshots with their former-member mention checks and runs the stale-close and archive automation with its notification inputs.
- Changing the status, estimate or project of an issue in a project works again once any issue in that project had a label change: rebuilding the project's progress failed on the label change's recorded additions and removals, so every such write returned an error.
- Project status updates are saved again when a project has two updates with the same ID: every later workspace write failed with a decoding error.
- Team catalog, project and personal settings writes save edits to a workspace list or map stored inline (an entry shares or lacks its ID, or a key is very long) instead of skipping them or writing rows the next load ignores; other record writers refuse such a write rather than lose it.
- The Teams page title menu and row menus use the filled ellipsis glyph, toolbar pills draw their ring on an inner layer, and header and toolbar buttons use full-pixel borders below 2dppx and a 0.1px glyph nudge on touch screens.
- Below 2dppx the light main panel frame is a lighter full pixel, so page content starts on whole pixels like the reference app; directory title bars use the same 1px line, keep the column header on the 88px line, and centre their title.
- On phones the sidebar button draws a 14px panel glyph in the muted icon ink on a 32px round button; the workspace directory pages draw it as an SVG.
- The search field in Teams, Members, Customers and Release pipelines uses the filled search glyph, and the Members and Teams toolbars are inset 8px on both sides.
- The "Joined" chip on the workspace Teams page uses a filled check mark and the same label baseline, frame and hairline as the reference app at 1x and 2x; team rows render on their own layer so their text lands on the same pixels.
- On the workspace Teams page the first click on the Name header sorts A–Z (the next one Z–A), the create button is named "Create new team" and becomes a "+" button on phone, touch screens get 32px header and toolbar buttons, and the column header line, project glyph, avatar initials and toolbar glyphs use the measured inks.
- The workspace Teams page shows sub-teams as a tree: guide lines and curves tie each sub-team to its parent, the collapse arrow sits after the team key and a collapsed team stays collapsed on the next visit, sub-teams follow the chosen order under their parent, and a search keeps matching sub-teams under their dimmed parent. Team names, keys and count columns use the same sizes and spacing on desktop and phone.
- Triage Intelligence suggests the same project, assignee, label or team on every run when several score equally, preferring the one scored first, instead of picking one at random.
- Edits to a workspace list or map that is stored inline (because an entry shares or lacks its ID, or a map key is very long), such as accepting or dismissing Triage Intelligence suggestions, are saved again: the entry was dropped from the running server's copy and the edit lost on restart, and duplicate entries were removed.
- Accepted and auto-applied Triage Intelligence team suggestions move issues through the bounded suggestion writer, which locks the issue number sequence and loads only the target team's workflow states, same-named labels and the issue's attached documents, preserving numbers, old identifiers, label and status mapping, document scope, history merging, permission checks, events and publications.
- In light mode on phones and desktops, the document history footer has a light pill and panel border. The change count is muted and hover colors are light. A divider precedes Restore version. The disabled button appears at 60% opacity.
- On phones, document history keeps Restore version on one line and wraps whole toolbar groups within the preview. Both themes keep labels readable and leave 24px on the left and 16px on the right of the preview text.
- Triage Intelligence previews, model context and suggestion runs read the viewer's projected projects, labels, members and teams and the scoring inputs from owned installed metadata, preserving every credential filter and the model prompt.
- Bounded metadata publication admits its actual canonical and native policy work separately, preserving legacy inline team identities without exhausting a fixed policy-size allowance.
- Triage Intelligence batch generation no longer overwrites an issue with its search summary when that issue is a candidate for another issue in the same batch.
- Triage Intelligence suggestion acceptance, dismissal, heuristic generation and target pruning write their issues, activities and suggestion list through a dedicated bounded writer that preserves list order, relations, events and publications; team moves are refused in bounded mode.
- Triage Intelligence suggestion lists read one issue's suggestions and the viewer's team and project visibility from owned installed metadata, preserving credential filters, refresh runs and error responses.
- Standalone collaboration authorizes document generations with owned headers and socket-budgeted cached identifiers, preserving permissions and recovery output.
- Chat authorization retains owned headers through forms, project previews and thread replies, with independent async reply lifetimes and unchanged workspace policies.
- Public comment connections retain owned parent reads and historical document aliases while preserving credential restrictions, pagination and output lifetimes.
- General bootstrap retains its metadata and SQL snapshot through bounded issue and discussion streaming, preserving viewer projections, pulse updates, native chat bodies and signed file URLs.
- Worker chat reply readers retain selected native values through status checks, draft use and resume decisions.
- Recurring schedule normalization retains bounded candidate reads and exact scoped timing writes, preserving clocks, timezones, previous values and publication.
- Comment-action lists and start gates retain owned issue inputs and fresh actor preferences, preserving raw proposal validation and handoff order.
- File and link attachments preserve scoped and ordinary transaction effects, stale upsert events and markdown cycle automation through owned issue inputs. Bootstrap update-map bodies retain streamed provenance.
- Paged issue bootstrap streams owned document, project, initiative and loop bodies, preserving permissions, signed file URLs and response spool fallback.
- Document drafts and history retain owned selections and exact trash references; upload cleanup preserves retained and foreign attachments. Desktop acknowledgements retain legacy transaction effects, and resource policy reads reuse certified installed generations with live authority checks.
- Account responses and resource windows retain admitted native values through encoding, while reaction writers preserve ordinary and scoped progress, counts, conflicts and publication effects.
- Issue permission reads retain complete grants and preserve legacy authorization behavior through bounded read ownership.
- Project and initiative query windows retain admitted native summaries through output.
- Thread subscriptions retain first-match edits, native duplicate occurrence order and atomic legacy effects through bounded discussion writers.
- Document realtime preserves complete installed grants and selected values under bounded ownership, loading full payloads only on shared cache misses.
- Owned legacy comment transactions preserve native hydration, actor, count, event and canonical merge behavior with bounded record staging; unported handlers remain guarded.
- Installed logical fields stream exact JSON and retain native clone semantics under bounded work admission.
- Project lists retain owned list-only values through output, preserving filters, permissions, cache precedence and canonical fallback while guarding cache bytes before transfer and decoding.
- Realtime visibility owns exact project IDs and metadata rule headers through event construction, preserving legacy signals, private-team checks and encoding failures.
- Shared legacy metadata persistence rebases actor, display, count and subscription changes together before writing; unported callbacks remain guarded.
- Realtime policy sources preserve certified native generations and retained-version SQL policy labels while keeping live authorization checks and bounded admission.
- Legacy mutation preparation preserves complete discussion content, native display references and actual actor/count merge results under bounded work admission. Remaining full-callback composition stays guarded.
- Bounded issue mutation inputs retain complete SQL rows in bounded batches, preserve native actor images and stream legacy resource-count refreshes. Unported callbacks remain guarded.
- Bounded presence checks retain exact document policy headers through permission and roster filtering, preserving current-slug selection and cancellation behavior.
- Bounded chat thread synchronization retains directory and workflow inputs through message edits, sends and durable thread updates.
- Scoped issue-record comment transactions retain selected native inputs and callback results through responses, with atomic issue, notification and metadata effects. Direct-message comments preserve successful cards and retry behavior.
- Bounded chat cards preserve workflow inheritance, global defaults, status options and language through owned rendering. Group and personal card actions and direct-message inbox output retain their original behavior.
- Bounded issue-child authorization retains selected policy, issue and comment headers through request use, preserving the original child-route permission and handoff behavior. Chat group bindings reuse owned policy readers. Child callback writers remain guarded.
- Bounded internal chat point reads retain encoding, response buffers and decoded results through the containing request or job. Delivery cursor and chat audit helpers preserve nested aggregate precedence.
- Bounded resource relations preserve literal IDs, duplicate order and borrowed SQL authority. Team Slack notifications retain selected routing inputs and admission through asynchronous delivery.
- Bounded resource connections reuse canonical team policy within one owned SQL snapshot while rechecking principals and credentials. Application task contexts batch small raw issue rows.
- Bounded resource connections preserve duplicate occurrences, filters, search and full selected output; label detail and application task context retain legacy visibility and counts. Chat session and Ask readers support selected unlink, worker tick and request notifications. Delivery sweeps retain exact queue effects, and background Pulse output stays owned through enqueue.
- Bounded document list encoding preserves signed file URLs when response spools reach their limit.
- Bounded legacy project and initiative detail reads preserve installed values, caller handoffs and native policy. Document lists retain ordered duplicates, complete version bodies and exact search output. Trusted Team policy recovery preserves physical SQL keys.
- Bounded chat event routing, Pulse history and summary output use owned selections. Webhook team fallback preserves legacy JSON traversal without hydrating the metadata graph.
- Automatic webhook disablement retains atomic audit, inbox and delivery effects. Selected issue progress persistence preserves native and canonical postimages; remaining issue writer shapes stay guarded.
- Bounded application, document and chat reads retain selected output through use, preserve live authority checks, and charge directory joins before decoding. Atomic Pulse summaries and webhook failure retention preserve legacy transaction effects. Shared publication retains actual merged and inline postimages.
- Policy-only resource recovery retains the owned canonical detail fallback. Inline metadata writes preflight UTF-8 bytes for both binary and text storage.
- Bounded email and digest delivery own only due recipients and rendering inputs; member-request lookups preserve ordered native references and response lifetimes. Webhook actors and health updates use installed selections. Delivery callback output is admitted before persistence, and legacy delivery reads are guarded as off-only compatibility paths.
- Bounded Pulse feeds retain compact indexes and stream exact search predicates; realtime sources own their selected aggregate and update history. Issue updates can own their typed non-project inputs, and Loop tickers read scalar schedules and stamp only the selected Loop. Remaining writer and dispatch paths stay guarded.
- Bounded notification lists and state share exact credential visibility; member-name responses retain owned scalar directories, and stale-issue maintenance loads only affected workflow states. Supported metadata JSON codecs are guarded against unreviewed additions.
- Bounded project and initiative detail reads retain selected values and their memory allowance through response encoding, including cancellation and authorization retries. Timestamp output preserves legacy JSON without retaining unrelated records.
- Private cold metadata execution preserves the original preference, favorite, feature flag, team and loop-contract writer dispatch, preparing native publication before commit. Canonical merged timestamps retain audited locations, and failures release prepared state. General cold routing and startup remain guarded.
- Bounded timestamp output preserves legacy JSON and encoding errors for detached native timezones, while native mutation inputs keep their existing availability checks.
- Bounded OAuth icon and review-reference permission checks read only their installed lookup fields. Pulse acknowledgement no-ops retain the viewer's installed timestamp without a write transaction, and webhook checks preserve warm native predicates. Cold metadata snapshots can refresh explicitly; the original full metadata writer prepares bounded publication before commit. Other cold writers and startup remain guarded.
- Metadata consumer inventory records HOT/COLD reachability and treats unclassified consumers as HOT. Pulse acknowledgements select only the viewer's settings, and a cancellable single-slot legacy read snapshot primitive owns full hydration through encoding. Cold routing and writes remain guarded.
- Scoped metadata writes preserve uploaded inputs for undeclared import and migration jobs. Catalog backfill accepts complete numeric settings at end of input, and document notifications retain bounded workspace identity through directory lookup.
- Bounded metadata gains immutable typed sources for installed values and cold recovery, retained read ownership, and legacy nested aggregate lookup for scoped writes. Source publication follows the final committed metadata revision, while webhook and realtime values retain work admission through synchronous delivery. Consumer migration and capacity verification remain incomplete.
- Bounded template lists preserve legacy hydration failures and signed output, GitLab rotation and application identity batches retain owned inputs, and due-notification scheduling holds decoded rows through updates. Canonical Team policy reads preserve typed aliases; rename seeding uses bounded disk staging. Source fidelity gaps remain activation blockers.
- Bounded consent Team reads retain complete installed wire values through response encoding. Viewer timestamp snapshots detach timezone storage, and persistent migration tests can select their own workspaces.
- Bounded attachment backfill preserves typed issue identities and checkpoint behavior. Search repair preflights key and cursor bytes; installed identity handles retain physical and logical workspace keys separately. Policy recovery preserves folded settings aliases and rejects unsupported split core layouts.
- Bounded startup and erasure scans process admitted records atomically, retained read handles cover result lifetimes, and policy recovery preserves canonical ordering and SQLite byte identities. New source-parity witnesses retain compatibility gaps as activation blockers.
- Bounded metadata readers can stream selected raw collections from detached or caller-owned snapshots with explicit work budgets. Scoped reads preserve exact workspace-key identity. Application inputs, chat team checks, workspace purge identity and Loop worker inputs avoid unrelated metadata. Legacy source differences remain activation blockers.
- Activation browser checks can isolate P20 scratch servers, caches and screenshots per run.
- Bounded metadata migrations use transaction-local read dependencies for label edits and team restoration, and native bounded readers for team records, SCIM and exports. Startup backfills process records within explicit budgets. Compatibility gaps remain activation blockers.
- Realtime epoch batching retains its legacy fallback when the record journal store is uninitialized.
- SQLite journal commits use indexed lookups for a single metadata record and its event, retaining the bounded generic path for other transactions. The earlier 300- and 800-user load gates failed.
- Bounded metadata checks now keep legacy aggregate-event compatibility gaps as activation blockers. Additional native scalar readers and startup migrations avoid unrelated bodies, and permission-policy reads project required fields before transfer.
- Bounded metadata writers can append declared records in canonical order without loading existing collections. More notification, OAuth, identity-provider and Agent helpers use bounded inputs; session ownership checks read SQL scalars.
- Bounded metadata consumer migrations retain deferred audit attribution and actor directory updates. Settings consumers can select individual properties, and authentication-provider policy checks return SQL decisions without loading provider bodies.
- Bounded metadata migrations can declare record/field inputs through shared scoped read and mutation adapters, with canonical streaming scans for background work. Consumer reviews are partitioned by source file for independent migrations.
- An issue edit reads the newest activity and comment only of the issues whose activity it records (two indexed lookups each) instead of every issue it loads, so its query count no longer grows with the issue family. Adding or removing an issue relation loads the two issues, and for parent relations their parent chains, instead of the whole workspace.
- Keep project and initiative query-window flags off by default while adding opt-in server ordering, grouping, timeline bounds, initiative aggregates, and bounded update pages with oversized-record fragments. Requests without the new query parameters retain their existing response shapes.
- Bounded metadata OAuth identity checks read canonical workspace/secret scalars without application descriptions or manifests, and observe secret rotation and removal without waiting for a peer refresh. Legacy off-mode lookups are unchanged.
- Bounded metadata policy readers now have explicit coverage reviews. SCIM workspace identity reads avoid metadata cloning in bounded mode.
- Hydration-enabled compatibility bootstrap and export downloads share container-byte admission before copying snapshots, reuse cleared snapshot buffers within a bounded allowance, and encode large project collections through ordered bounded pages. The spool limit remains 256 MiB.
- Journal catalog continuation pages use ordered indexes.
- Gated point edits and native conversation reads now share store work admission, while unported selectors and collection-wide mutations reject activation. Residency inventories allocate only when used.
- Bounded metadata residency uses paged policy recovery, an evictable byte cache and internal work budgets. Admission requires complete consumer and canonical record coverage.
- Opt-in project and initiative edits persist selected records, and related project, issue, document and preference changes run in transaction pages. Both record mutation flags remain off by default.
- Complete opt-in P20 transport wiring with targeted trash reads, selected document version bodies, and bounded member pages. Document, trash, people and picker window flags remain off by default; older servers retain the legacy transport.
- Add opt-in document and people summary windows, scoped picker/history reads, and safe document body hydration with legacy trash recovery.
- Record hydration temporary files share a process-wide 256 MiB byte budget (`FLOW_RECORD_SPOOL_MAX_BYTES`, `0` disables this space). Compatibility responses and canonical records continue through bounded streaming when the budget or temporary volume is unavailable; signed bootstrap URLs are rewritten during encoding.
- Add bounded project pages and initiative catalog windows when the server advertises the `sync-v2` capability and its records are complete. Dependency searches and open project update previews load on demand. Timeline, advanced project display modes, and incomplete or oversized initiative/project catalogs retain legacy loading while their server query contracts are unavailable.
- Project and initiative mutations declare target, relation and cascade inputs through the hydration adapter.
- Optional MCP tool-family record reads select project pages before copying details and load Agent conversations by target. Internal chat authorization retains HTTP policy checks, and Agent outcomes, coding sessions and Loop recovery keep their existing protocols. The new family flags default off.
- Document mutations and restores load selected records without copying unrelated bodies. Compatibility document lists retain complete bodies and history through a detached response stream.
- Sync v2 validates live fan-out cohorts with one authoritative epoch read and reuses bounded principal access contexts until that epoch changes. With journaling off or unavailable, realtime delivery keeps the original fresh principal and permission checks. Queued and replayed frames still validate fresh authority, including key expiry.
- Team-restricted API keys now intersect their owner's access for resource references and counts across REST, bootstrap and MCP reads. Project dependencies, initiative and document links, issue hierarchy and cycle links, progress history, directory totals, cycle capacity and customer demand no longer expose other teams. Stored webhook deliveries are projected again for the reading key. Permission baseline tests enforce this by default.
- Sync v2 shares versioned realtime sources and validated frames across viewers. Negotiated summaries and bounded delta responses preserve legacy envelopes and require journal coverage. Transport budgets remain active with sync v2 off.
- Record hydration adds bounded metadata record scopes that preserve unloaded values, streams nested legacy JSON and signed file URLs, and releases compatibility-download snapshots before sending to slow clients.
- Sync record summaries, details, filters and manifest actor references share the credential team-scope policy; private references, customer demand and stored progress aggregates stay outside restricted-key responses.
- Issue list Dates filters: "Custom date or timeframe…" opens a date dialog with day, month, quarter, half-year and year views. A day can be matched on, before or after it, and a period is matched within its span. The field also reads typed dates such as "May 2027", "Q4" and "05/20/2027". Clicking a chip's date reopens the dialog. Each preset shows how many loaded issues it matches, and Canceled date joins the Dates menu.
- Issue and document detail routes use versioned manifest adapters when the server advertises `sync-v2`. Other surfaces and older servers keep the legacy bootstrap. Record details load in bounded batches, authorization changes cancel old reads, and unaffected workspace indexes are reused.
- Added recipient inbox state contracts and opt-in web overlays for unread counts and targeted inbox refreshes. Team-restricted credentials use the notification list's indexed access projection for counts and changed IDs. The capability remains disabled until all notification writers, snooze expiry and API replicas have complete commit and recipient projection coverage; missing capabilities preserve the existing inbox refresh behavior.
- Metadata journaling maintains compact transaction changes, record versions, summaries and authorization epochs. Journal consumers require complete writer coverage. Existing events and webhooks keep their payloads.
- API replicas can opt into recovering committed peer changes through a per-workspace SQL consumer with 350 ms polling and bounded Redis hints. `FLOW_RECORD_PEER_SYNC` defaults to `off`. `on` installs complete, covered small record replacements before publishing, with the existing reload path for incomplete journals and unsupported changes. Workspace freshness failures stop authorization instead of continuing with stale permissions.
- Added opt-in API scale baselines with distinct principals, separate metadata count/body growth, an external two-process generator, commit/apply delivery accounting, SQL/CPU measurements, and permission differential coverage with isolated accounts and workspaces on shared test databases.
- Session activity timestamps now default to one refresh per minute across API replicas, while authentication, expiry and revocation are checked on every request. Set `FLOW_SESSION_TOUCH_INTERVAL=0` to restore an activity write on every request; a positive Go duration up to `60s` allows a shorter interval.
- Selected callback inputs reduce the metadata copied for issue edits, comments and team edits while preserving their transactions and side effects.
- Auth-disabled development servers retain the active viewer when filtering realtime events, so recipient inbox and Agent updates reach open tabs.
- The browser checkpoints realtime only after successful application. It preserves completion barriers through coalescing and recovery, and isolates checkpoints by viewer, workspace and schema. Navigation summaries are limited to 2 MiB and cached issue details use a 32 MiB byte budget, preserving the open editor.
- Wire sync capability advertisement to manifest/read opt-ins, journal-backed changes, certified collections and complete core data. Activation compatibility and rollback checks cover older clients, older servers and mixed replicas.
- With bounded browser caches opted in, realtime recovery restores the small navigation cache only after its fresh baseline completes. A later revocation prevents an older recovery read from restoring that cache.
- Applied realtime creation echoes keep a new Agent chat in its initiating panel, so a project's "Write with Agent" action does not open a second toolbar chat. Session updates and remote creations continue to apply.
- API scalability: project and initiative detail reads use a small permission context resolved once per request and copy only the requested record and its references. Permanent permission differentials run on SQLite, PostgreSQL and MySQL.
- Realtime transport memory covers shared payloads, replay, queued events, dequeued batches and writes. Web heartbeats negotiate empty 204 responses and keep the initial/SSE roster; callers that do not send `X-Flow-Presence: minimal` keep the 200 roster response. Collaboration recovery uses bounded SQL pages without temporary files, retains the 2 MiB frame limit, and follows compaction and generation changes. Event replay reads byte-bounded pages of up to 64 records.
- Storage: validate catalog page indexes after statistics collection at 23,210 and 232,100 records, including archive filters and continuation pages; reject explicit sorting on SQLite, MySQL and PostgreSQL.
- Storage: add a rebuildable shadow metadata catalog with bounded summary pages, record batches and resumable 128-record backfills. Existing readers and writers remain authoritative; the catalog does not advertise writer coverage.
- Security: realtime events no longer reach people who cannot read what they describe. Events other than issue, comment, document, project and initiative events (which are projected per viewer) used to go to every member of the workspace with their payload, often the whole record or the change's input: another member's personal view, a private team's labels, statuses, templates, release pipelines, SLA rules and renames, customers (to guests), webhooks, API keys, passkeys, integrations and other administration, workspace invitations (with their addresses). Each event now follows the read rule of the record it names, as the API applies it (personal and team views, team privacy, guests, API key team limits, admin-only settings): a viewer who may read the record gets a bare signal (type, id and the fields the web app patches locally) and reloads it; anyone else gets nothing, or a signal without the record's id when the change may have taken it out of their reach (a team membership, a view or template moved into a private team) or the record was deleted. Administration events reach workspace admins and whoever made the change, personal records only their owner. Replays from `/api/realtime/changes`, a resumed stream and events from other replicas are filtered the same way, and the payload they carry is never forwarded as is.
- Agent replies keep what happened to them: each reply records an outcome (completed, failed, interrupted or stopped, with a reason), and failed, interrupted and stopped replies no longer record a "completed" activity; an empty reply is not a failure by itself. Like the reference app, a stopped reply shows no badge or Retry, an interrupted one shows no error row and its chat reads "Stopped responding" (or "Didn't start" when it never reached a worker, with Retry only when no write tool ran), a failed read step keeps its done label, and a failed write step says what did not happen ("Couldn't update issue AGE-1") instead of "retried". A metadata refresh no longer blanks an open conversation (a summary never replaces its full messages), a reply whose stream drops follows the server's reply instead of resending, the floating Agent panel follows the same rules, and agent-worker tool writes carry an Idempotency-Key. Loops: a run without its required output reads "Required output missing" and a finished run without a reply shows an empty state.
- Team trees match the reference's sizing, order and phone drawer. A team menu (Parent team in Create team, the issue Team property, the create-issue team, the invite-members team select) hugs its widest row at a whole-pixel width (the rows rounded up, 175px at least, 400px rows at most, plus the 1px border), where the Team property and create-issue menus reserve the selected team's tick column on every row; long team names no longer truncate at 175px or 200px. Sibling teams are listed alphabetically in every menu, picker and Settings > Teams (at every nesting level); the app sidebar and the settings sidebar list a team's sub-teams newest first. New teams hide "Initiatives" in their team sidebar by default (the "Hide initiatives in the team sidebar" setting starts on). The phone settings drawer joins sibling sub-teams with one continuous line and an elbow per row, and the settings sidebar team rows keep their icon and name as the first two spans.
- Sibling sub-teams hang from one continuous tree line. In every team picker and team filter (issue Team property, create-issue team, Parent team, project Teams and invite-members team pickers, project and issue Team filters) a sub-team followed by a later sibling keeps its 1px guide for the full row height, so only the last child ends in the elbow; deeper trees carry each ancestor's guide past its whole subtree. Settings › Teams draws the branch from the row (it was clipped inside the name cell): the line runs into the next row while a sibling follows and ends in the shared curve otherwise. The desktop settings sidebar lists sub-teams under their parent, inset 22px (18px more per level), on the same continuous line with a stub below the parent.
- Open clients no longer download the whole workspace metadata after every realtime change. Document edits (autosave included), document comments, project and initiative comments, updates, milestones and resources, and team renames are applied in place from the event: the server sends each viewer the document, project or initiative as their own workspace data shows it (a project's links to a private team or project the viewer cannot see are left out, as is its issue count) plus a document's comments or a project's updates for those events, and a later copy never replaces a newer one. Editing a document no longer reloads the workspace after each save either. Only changes to what someone may see (team membership, team privacy, document permissions, a project or initiative moved between teams) reload the metadata, once per burst. Drafts and AI conversations reach only their author (their events used to carry the content to every member, each of whom reloaded the whole workspace), a deleted project or initiative now reaches the clients holding it, and code review, dashboard, post and meeting events no longer make every client reload the whole workspace. The realtime streams of a server share that work: each event's projections are built once (the first stream builds, the others wait for it) and written to every stream without being encoded again, the project and initiative visibility index is built once per workspace copy instead of once per stream and event, a presence heartbeat that changes nothing no longer goes to every stream (each one used to filter and re-encode the whole roster), a stream skips presence rosters a later one replaces, and a stream that falls more than 1 MiB behind gets a resync instead of holding the backlog. With 300 users on one replica the streams stopped falling behind (2,329 resyncs, and the bootstraps they caused, down to none) and changes reach everyone within a second. A workspace's presence roster goes out at most once a second per server (a burst of people opening the app sends one roster, not one per person, to every stream), and expired presence is cleaned up once per workspace every 15 seconds instead of once per open stream.
- Resource requests that build the viewer's whole workspace projection (project, initiative, document and other resource routes, the public API records, and handlers that read the projection) are bounded like the bootstrap, by a gate of their own so page loads and resource reads never wait on each other: `FLOW_RESOURCE_READ_CONCURRENCY` (default 6) concurrent projections per server, `FLOW_RESOURCE_READ_QUEUE_LIMIT` (128) waiting reads and `FLOW_RESOURCE_READ_QUEUE_TIMEOUT` (15s). A read beyond that gets 503 with Retry-After, which the web client retries (up to three tries for any read); a write waits for its turn, and a request whose client leaves gives its place up. A request holds its slot until it ends, and requests that build no projection never wait.
- A large workspace no longer exhausts API memory under concurrent use. Notification and realtime routes stop copying the whole workspace metadata (one notification list used to copy it twice); a resource route builds the viewer's metadata projection once per request instead of in both the authorization and the handler (read requests, issue create and update, and the issue-record sub-routes); the paged bootstrap is limited to `FLOW_METADATA_READ_CONCURRENCY` (default 4–16 based on memory) concurrent builds per server with a bounded queue (`FLOW_METADATA_READ_QUEUE_LIMIT`, 64; `FLOW_METADATA_READ_QUEUE_TIMEOUT`, 20s) that answers 503 with Retry-After, a write deadline (`FLOW_METADATA_READ_WRITE_TIMEOUT`, 2m) and a response streamed one element at a time (byte-identical to before); and the web client retries a busy bootstrap after its Retry-After and coalesces the metadata reloads realtime events trigger (one at a time per workspace, spread across tabs). Servers sharing a database keep their workspace copy while its stored metadata revision is unchanged instead of decoding the whole workspace again before every write and on every peer event, a reload that outlasts the request that started it completes in the background instead of being discarded, a peer event reload no longer times out after 5s and makes every client resync at once, and an issue edit no longer deep-copies the stored projects and trash. On a synthetic workspace with 42 MiB of metadata and 40 concurrent clients, peak heap fell from about 4 GiB to 1.2-1.4 GiB.
- A document created from the Agent page opens from the reply's link and is created once. Document events now reach everyone who may open the document (they were dropped for every viewer), the agent's own writes reach the tab that asked (it used to discard them as its own echo), and a document page whose document the tab has not loaded yet fetches it and shows "Document not found" only when the server has no such document. A reply stream gets a keep-alive comment every 15 seconds, so a reverse proxy's idle timeout no longer closes it while the model is thinking; when the connection does drop, the Agent page follows the reply on the server instead of putting the message back with a Retry that ran the whole request again (two identical documents). A write call that reaches Flow twice (repeated in a provider stream, replayed from the stored conversation, or arriving while the first still runs) returns the first run's result instead of writing again.
- Issue activity splits history records into ordered field rows, groups related changes, and collapses older history by age. Desktop and phone share precise sentences, compact timestamps, activity link copying, and thread styling; Flow agent commands remain available.
- Every team picker lists sub-teams as the shared tree: the create-issue team picker (name and key, no search, tick on the current team), the create-team Parent team picker, the project Teams picker and invite-members team picker, and the Team value lists of the issue and project filter menus now indent a sub-team 24px under its parent with the same rounded connector. The tree is one shared rule keyed on the menu's `tree` flag (the per-menu override block is gone). The project filter offers Teams once a workspace has more than one team, and a short team list in a filter has no search.
- The sidebar team tree nests to any depth like the reference: a team's rows start 19px in at the first sub-level and 16px further at each deeper level (links 16px beyond their heading), and every sub-team's elbow and connector hang from its own parent's guide line instead of all landing on the outermost one.
- Issue activity keeps before-values and label deltas, absorbs creator edits during the first three minutes (their assignment and subscriber notifications still go out), and merges uninterrupted edits by the same actor within a rolling hour. Round trips disappear; relations record both directions, links retain their title, URL and source, and marking a duplicate omits its separate status row. Merged records keep their original time and expose `updatedAt`; existing issue webhooks continue without a separate history-update event.
- The issue Team property menu lists teams as a tree like the reference: a sub-team sits indented 24px per level under its parent with a thin rounded connector hanging from the row above, instead of a "Parent > child" breadcrumb row. The menu hugs its rows (175px minimum), team icons are 14px in an 18px cell, and the selected tick is muted. The phone sheet keeps the breadcrumb rows.
- Desktop issue tabs expose their labels consistently, Insights and initiative controls use the measured shared colours and chart spacing, release pipeline search has a complete accessible label, and team header glyphs keep the correct inset. Initiative keyboard hints stay inline on phones and the introduction is localized. Integrations discovery includes the featured services and Slack intake while preserving Feishu and Lark. Usage & limits shows each workspace's real 30-day Loop run total with a working management link.
- Browser E2E specs follow the current reference structure: a fresh workspace's Integrations page starts at the discovery block (no Enabled group until something is installed), and the phone Help panel's "Send flare" report names the page kind, never the path or workspace key.

- Sub-teams in the sidebar now nest inside their parent team: a sub-team's heading and links sit below the parent's own links (indented 19px, its links 16px further), a thin connector hangs from the parent's heading beside every sub-team and turns into an elbow at each sub-team heading, and the sub-team keeps its own collapse state, so collapsing the parent hides only the parent's links and leaves its sub-teams visible. The team chevron is centred in its box (it sat 4px too far right), the team actions glyph box is 12x14, the phone drawer's team title ends where the always-visible actions button starts, collapsed team rows keep their rounded corners on the phone, and the light theme's team headings, section labels and hover colours follow the reference.
- Settings › Administration has its own Permissions page (between Members and Security) holding the workspace permission settings that used to sit in Security: new user invitations, team creation, workspace initiatives, labels, templates, pinned views, loops and agent guidance, plus API key creation and data import. Settings › Teams nests sub-teams under their parent with a collapse toggle, Usage & limits links its Coding sessions and Loops features, the SLA row is titled "Enable SLAs" and the phone SLA page fills the screen like the other settings pages, and the desktop Integrations page drops the empty "Enabled" block and lists integrations in category groups of description cards.
- The Help menu is 270px wide with 6px spacer rows instead of padding, drops its duplicate "Search for help" row, and gains "Send flare" (opens a pre-filled GitHub issue with your browser and page) and "Community" (GitHub Discussions); the workspace menu no longer draws a divider between Settings and "Invite and manage members" and keeps its padding at 0 in the light theme.
- The sidebar's personal section now lists My issues before Reviews by default (a saved copy of the old default counts as never customised, a rearranged order is kept); the Try section offers Import issues on desktop too, suggests Cycles only when the first team has cycles on, and "Connect GitHub" opens the GitHub integration settings instead of a toast.
- The Agent home shows a "Connect GitHub" chip under the composer while no GitHub connection exists; it opens the GitHub integration settings.
- Team home: the team name field fits its text, the right column lists Members, Go to (Connect channel, Team settings, Triage, Issues, Cycles when on, Initiatives, Projects, Views) and then Sub-teams in that order, sub-team rows look like the Go to links, and the top bar sits on the same half pixel as the reference. The empty Releases page's Documentation button is 28px high.

- The issues toolbar now orders its buttons Filter, Display options, Insights, Details. The team issue list's filter menu leaves out Cycle, Added to cycle, External source and Customers while there is nothing to pick from, shows the whole menu (flush under its button) when it fits the window, and names its panel "Menu". Display options names its two sort buttons "Group ordering" and "View ordering", lists Release before Estimate, offers the Creator chip (an avatar of the issue's creator in the row), keeps Release whenever releases are on, and leaves out Customers and Customer revenue while the workspace has no customers.
- Insights: a new view's report is Issue count by Status, segmented by Priority; the introduction and the report share one card (12px introduction, a Documentation button with an icon, a "Close" button), table headers use the regular weight, column widths follow the text exactly, the legend shows each status icon, and the footer button is named "Set default for everyone".
- A team with cycles switched off opens "This team has no cycles." on desktop; the empty Triage inbox reads "Nothing to triage" with a ringed illustration and its star is named "Add to favorites"; the empty Initiatives page's shortcut chip uses 11px key caps and no longer shows the details toggle while there are no initiatives.
- The light theme now uses the reference colours throughout: sidebar section headings, team names and workspace name use the sidebar palette (one step darker than the page), primary text is the base label colour with list titles in the title colour, the page frame, triage frame and settings frame use the shared frame border, issue-list group labels, the open workspace and help triggers and the help menu border match.
- Changing your password with a wrong current password now answers 400 "The current password is incorrect" (and a too-short new password a 400 with its reason) instead of a 500; the wrong password is still audited as a failure.
- The welcome video player's elapsed and duration labels have a fixed width, so the seek bar sits at exactly the same place on every platform instead of shifting by a hundredth of a pixel with the font's text measurement.

- Create a new team (Settings › Teams › Create team, ⌘K, the teams directory and a team's Create sub-team) is now a page of the settings layout instead of a separate screen with its own sidebar: the same settings sidebar with Teams highlighted, the pinned Back link (it returns to where you came from), page header, cards, rows, inputs and buttons as the other settings pages, on desktop and phones. The form follows the reference: Icon & Name (icon and colour picker joined to the name field), Identifier (suggested from the name until you edit it, with the reference's messages for a missing, duplicate or taken value), Parent team (a searchable picker; sub-teams copy their parent's settings, so Copy from team is fixed to the parent), Team access (Public to workspace, Restricted to a private parent's members, Private to team members), Timezone (a searchable list of every time zone, defaulting to the one most of your teams use) and Copy settings from existing team. Creating a team opens its settings.
- Team settings now follow the reference's Business workspace page for page. The overview has the "Teams" crumb, lists Access and permissions with General and Members (it used to follow the Danger zone), and every row has its own icon (statuses, estimates, triage, cycles, chat notifications, team agents, loops, project updates, thread summaries, project statuses, hierarchy); the Danger zone buttons hang 6px past the row edge and page titles start 1.44px left of the column like the reference. Team General puts Name and Identifier in 200px fields (the icon is fused to the name field and tinted with the team colour), the description is one text area, Timezone shows "GMT-8:00 – Pacific Time - Los Angeles" style names, and Team initiatives and Other close the page; "Create issues by email" moved to the Automations page. Team members is the workspace table (sortable Name, Email and Role columns, full-width rows that open the member's profile, a Sub-teams column and a 32px row menu). Team hierarchy has a docs link, a Parent team select and a Subteams card (add, and a row per sub-team). In the settings drawer a team's entry is current only on its overview, sub-teams are inset 22px with a stub and elbow connector, and the team crumb's glyph is 18px.
- Team settings sub-pages (Access and permissions, Estimates, Issue statuses, Triage, Cycles, Automations, Slack, Team agents, Agent skills, Agent connectors, Project updates, Resolved thread summaries, Team project statuses, Recurring issues) now follow the reference page by page: titles and lead sentences with a quiet "Docs ↗" link, wording and banners for teams that have sub-teams, a dimmed switched-off section, icon tiles on link rows, hover-only status row menus, a Triage group and an Issue ordering setting on the issue statuses page, a team hierarchy page with a parent select and a sub-teams list, estimates with the scale values beside the select and options hanging on a line, Automations with email intake, Git connections, Auto-close issues and Auto-archive with 1/3/6/9/12 month selects, empty rows with their add action on the agent pages, and a stacked layout with full-width selects on a phone. The default status of an issue workflow is chosen in the status editor instead of a separate pill.
- New teams start with Triage switched on, as in the reference; existing teams keep their setting.

- The command menu panel now clips its overflow instead of hiding it, so opening it and hovering a row can no longer scroll the panel by half a pixel and shift every row 1px left (it landed at the reference position only on some opens).
- Every member who can see a project now sees its connected Lark or Feishu groups in the project sidebar (the group's name, or "N groups"), not only the team's owners and workspace administrators, who were the only ones the binding list was returned to; the others saw "Connect group". A new read-only endpoint, `GET /api/integrations/{provider}/chat/projects/{projectId}/groups`, lists the names of the active groups bound to a project for anyone who can see it (404 otherwise; a private team's group stays hidden from those outside the team) and says whether the viewer may change them. Members who can't open the group dialog read-only, with the groups listed and a note that only the project's team owners change them; with no group connected they see "No Lark group" instead of a connect action. An initiative's group dialog likewise lists its active groups by name for everyone who can see the initiative (not for one a private team leads). Binding configuration stays with those who manage it.
- On a phone, the SLAs settings page now scrolls 32px past its last rule card, matching the reference, instead of the 96px the other settings pages leave.
- The "Show all notifications" button under an empty unread inbox list is 1px wider (it has the 0.5px transparent border the other pill buttons have), matching the reference.
- The inbox welcome notification now plays Flow's own 38-second product walkthrough (create an issue, move it on the board, ask the Flow Agent) in a player with play, volume, seek, speed, download, picture-in-picture and full-window controls, English captions and keyboard shortcuts. It never autoplays and shows its poster until played. The video (`web/public/media/`, H.264 and VP9, under 1 MB each) is rendered from Flow's own UI by `web/scripts/render-intro-video.mjs`; the welcome text now uses the reference sizes.
- Changing a workspace's URL no longer leaves data behind under the old URL key. The rename now moves, in one transaction, the rows of every table keyed by the URL key (before, agent and coding sessions, loops, search documents, API keys, uploads indexes, offloaded content and others stayed behind: offloaded document versions and long agent replies showed as empty, and a later workspace purge did not find those rows), JSON naming the workspace (OAuth grants, agent tasks), app developer token references and the workspace's sealed connector credentials; offloaded content and coding harness state objects are copied to the new key before it commits. A test fails when a new table keyed by the URL key is not moved. A URL key that still holds rows can no longer be taken by a rename or a new workspace (409), and a workspace whose purge started cannot be renamed. Renames are recorded (`workspace_key_renames`) and the storage maintenance pass moves rows written under the previous key by work still running during the rename. Data migration 1040 repairs earlier renames from the domain events that recorded the previous keys, and offloaded bodies a workspace refers to are copied back from keys no workspace has. See [Renaming a workspace URL](docs/operations.md#renaming-a-workspace-url).
- Deleting a workspace now deletes it: after a grace period (`FLOW_WORKSPACE_DELETION_GRACE_DAYS`, `retention.workspaceDeletionDays`, default 30 days) in which admins can still cancel, the storage maintenance pass purges the workspace permanently, with every row it owns in every table (including domain events, search documents, agent and coding sessions, chat, SCIM, webhook and audit stream secrets, OAuth grants issued for it, recently viewed items and search history), the files its records use (attachments, assets, logos, coding artifacts, sandbox logs and snapshot archives, cached Pulse audio), the document versions and agent transcript parts in the content store, the sealed credentials of its integrations and connectors, and its cache entries. A purge interrupted by a restart finishes on the next pass, and the instance keeps a receipt (`workspace_deletion_receipts`: IDs, times and counts per table, no personal data) and logs each purge. Once a purge has started the deletion can no longer be canceled (409). The delete and cancel endpoints and the workspace access status report `deletionScheduledFor`. `DeleteWorkspace` in the store now removes every workspace table, and a test fails when a new table with a workspace column is not covered. See [Workspace deletion](docs/operations.md#workspace-deletion); backups keep the data until they expire, so align their retention.
- Purging an item from Recently deleted (by hand or when its retention ends) now also deletes the attachment files of the purged issue, document, project or customer request that no remaining issue or trash entry attaches; deleting a customer does the same for its requests. Before, the files stayed in storage.
- Secrets at rest are always encrypted with `FLOW_CONNECTOR_SECRET_KEY` (AES-256-GCM, bound to their row). Workspace integration OAuth access and refresh tokens (GitHub, GitLab, Jira, Slack, Figma and the other OAuth providers) move out of the workspace document into the encrypted credential store; a connection now only reports `oauthAuthorized` and its expiry, and every refresh rotates the stored tokens with a compare-and-swap. Data migration 1025 moves existing tokens and removes token copies from the domain event history (`previous_values`). Webhook, application webhook and audit log stream signing secrets are no longer stored in plain text when no key is configured: creating or rotating them, and starting an integration OAuth flow, fail with `503` ("Configure FLOW_CONNECTOR_SECRET_KEY …"), and plain-text secrets left by earlier releases are encrypted at the first start with a key (until then they keep signing and each start logs how many remain). The key can now be rotated without reconnecting anything: list the old key in the new `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS` and each replica re-encrypts stored secrets under the new key at startup. Both variables accept `_FILE`, and a malformed key stops the server at startup. **Upgrade note:** set `FLOW_CONNECTOR_SECRET_KEY` before upgrading; without it, migration 1025 drops the plain-text integration tokens and those integrations ask to be reconnected. See [Secrets at rest](docs/configuration.md#secrets-at-rest).
- Every path that sends workspace content to a model now honours the workspace AI policy (HIPAA mode, the Flow Agent switch, and the guest rule). The AI filter (`POST /api/ai/issue-filter`), which sent member names, labels, projects and cycles to the model without checking it, now answers `403` like the Agent routes, and the web app hides the AI filter when the workspace turns AI off or HIPAA mode on. Triage Intelligence falls back to its heuristic, loop descriptions and output contracts are not read, comment actions and delegated agent sessions check again when they run, agent-worker runs queued before AI was turned off are failed when claimed, and coding sessions refuse to start, continue, restart or be approved (`403`, code `aiDisabledByPolicy`) while the coding LLM proxy refuses each model request of a running sandbox. Media transcription (`transcribe_media`), web search and URL fetching were already checked on every tool call. `docs/configuration.md` lists every entry point, and a test fails when a new model call is added without the check.
- The workspace region is now what it says: a label declared at creation. `POST /api/workspaces` stores it in lower case and accepts only the listed regions; `PATCH /api/workspaces/{key}` refuses to change it (`400`; sending the current value is still accepted). Settings › Workspace no longer suggests it controls data residency, and `docs/configuration.md` explains how to keep a workspace's data in a region: deploy Flow, its database, object storage and model providers there.
- The audit log is an append-only, tamper-evident table with time-based retention. Entries are written in the same transaction as the change they describe, numbered per workspace and hash-chained; `GET /api/workspace/audit-log/verify` (admins) and `/app/flow-api audit-verify` (operators) report any entry that was changed, removed or inserted. Instead of the latest 1,000 entries, the log keeps 180 days by default (`FLOW_AUDIT_LOG_RETENTION_DAYS`, `0` keeps everything), pruned oldest first by the maintenance pass; a purged workspace's entries are kept until they age out the same way (see [Workspace deletion](docs/operations.md#workspace-deletion)). Entries now carry `actorType` (user, API key, OAuth application, SCIM, agent or system), `actorId`, the client address (truncated by default, `FLOW_AUDIT_LOG_IP`), the browser and OS, `result`, `seq` and `hash`, and never keep password, token, secret or message body fields. New events: sign-ins (successful and refused, per workspace of the account or the instance log for unknown emails), sign-outs, session revocations, password changes and resets, passkey enrolment and removal and second-factor checks, API key creation, rotation and revocation, admin role changes, OAuth application grants and revocations, export and migration bundle downloads, and every write the Flow Agent makes with Flow's tools. `GET /api/workspace/audit-log` keeps its response and filters, adds `format=csv`, and returns the newest 1,000 matching entries as an array. Existing entries move into the table on upgrade (data migration 1030), the audit log stream continues from where it stopped, and the bootstrap no longer embeds the log (the Audit log page reads the API).
- Personal data rights. **Download your data** (Account › Security & access › Your data, or `POST /api/account/data-exports`) prepares a zip of JSON files with your profile, sign-in methods (no secrets or identity provider claims), sessions and devices, linked chat accounts, personal and code host connections (no tokens), API key and passkey metadata, authorized applications, settings, notifications, search history, recently viewed, your private Flow Agent chats, and the issues, comments and documents you created that you can still access; only you can download it, for 7 days, at most 3 requests a day, and each request is audited. **Delete account** (Account › Security & access › Danger zone, or `DELETE /api/account`, confirmed with your email) deletes your personal data in every workspace at once and keeps the content you wrote, shown as "Deleted user" (same id, no name, email or avatar). Flow removes structured identity details from records and retained events. Written names and saved mention labels can remain in text, history, copies and downloaded exports. The audit log keeps your entries under the pseudonymous identity without your name, email, address or browser while its hash chain still verifies, each rewrite recorded as a `personal_data_redacted` entry. Your export archives are deleted with the account, and a purged workspace deletes its members' archives; it is refused while you are the only owner or admin of a workspace. Workspace admins can **Erase personal data** of a current or former member (Settings › Members, or `POST /api/workspaces/{key}/members/{userId}/erase`): an account that belongs only to that workspace is deleted as a whole, otherwise only that workspace's data is erased and the account can no longer join it. SCIM `DELETE` still only deprovisions. See [docs/privacy.md](docs/privacy.md). Database: schema migration 24 adds `personal_data_exports` and `auth_users.deleted_at`.

- The Flow Agent can file requests from a Lark or Feishu group: in a bound group that takes requests, ask it (`@Flow 把上面这条提成需求`, `@Flow file this as a request`) and it writes the request from the conversation, shows it on an approval card in the thread that only you can approve, and then files it exactly as `@Flow 提需求` does: as you, in the team's triage, with the same request record, link back to the group, thread and confirmation card. It counts as a write in the write ledger on both agent runtimes, and is offered only in such groups: not in direct messages, on the Agent page, in unbound groups or groups without request intake. Flow's public MCP tools are unchanged.

- Talk to the Flow Agent in Lark and Feishu groups: mentioning the bot in a bound or unbound internal group runs the agent as the member who asked, with exactly their permissions, limits, tool budget, write ledger and approvals, and answers in one streaming card in the mention's thread. Replies in that thread continue it (without a mention when the app has `im:message.group_msg`), each turn in its speaker's own Agent chat, listed on the Agent page as **Lark · *group*** / **飞书 · *group***. A bound group gives the agent its team and projects as the default scope; the agent also gets the thread and the group's recent messages as context when the app may read them. Approval cards in the thread can only be answered by the member who asked; link cards, workspace choices and notices stay private. A plain mention no longer makes a request or a help card (help and a bare mention still send the help card, `提需求` still makes a request), so the group binding editor drops the "Treat every mention as a request" toggle (the API still accepts `everyMention`, without effect), and the group help card says you can mention the bot to ask or get things done.

- Browser E2E expectations follow the round 3 inbox and integrations passes: the notification snooze list has seven presets (including "This evening") in a 306px panel with a 279px field, the actions menu shows two two-key shortcuts, and the featured integration card keeps its own mark colour; the snooze specs run on a fixed 09:00 clock.

- Team settings header: "Team overview" is a button (like the reference) with the reference's 6px/8px padding and chevron gap, and the settings sidebar search field is named "Search…" instead of "Search settings".

- Desktop parity round 4: the agent chat switcher popover is a flat run of 32px chat rows between 6px spacers with no padding (a lone group has no heading, "New chat" only shows while a chat is open, rows highlight only after the pointer or keyboard moves), and the team retire row reads "Prevent creating and updating issues in this team while preserving all historical data".

- A project connected to a Lark or Feishu group shows it in the project sidebar: the group's name (or "N groups" when several are bound) instead of "Connect group", refreshed when the group dialog closes; revoked bindings no longer count.
- The issue list filter value menu rounds its content-sized width up to a whole pixel, so the widest label no longer loses a fraction of a pixel to its ellipsis.
- Desktop parity round 3 for issue pages and lists: the sidebar Current and Upcoming cycle links carry the row padding and column gap on the row itself, the issue list filter value menu rounds its content-sized width to whole pixels, the bulk action bar count uses regular weight with a tabular number, and an app-authored comment's "via <app>" continues the name in the 500 weight and tertiary ink.
- Third desktop pass on the agent area: the Agent home keeps the starter examples above the recent chats until three chats exist (the chat list now follows the examples in the page), the Loops run views (Overview and Run history tabs, run rows) are real links with the reference's 0.5px pill border, the Loops table headers sit flush with their columns and read "Runs (30d)", inline code keeps its text in an inner span with the reference's -0.1px tracking (a size-adjusted face scales the system monospace to the reference's 0.6em advance), italic text uses the real Inter italic face, the coding session bar and chat header sit at the reference offsets, session prompt avatars and the agent avatar slot use the shared avatar metrics, issue activity shows the session card at the width of the comment composer, and a hovered sidebar section header (Workspace, Your teams) turns white on a raised row.
- Third desktop pass on inbox, shell, settings, projects and documents: the notification snooze list offers "This evening" (18:00, until 17:00), is 306px wide, opens with its first preset highlighted and keeps the parent "Snooze" row lit; the inbox actions menu is 181px wide with 6px spacer rows, offers "Delete all read" (⇧⌫) and only lists "Mark all as read" while something is unread; the Add filter menu is 207px wide, opens with no row highlighted and is no longer modal, so the toolbar button keeps its hover fill while it is open; the workspace menu is a fixed 225px with the reference's 8px/6px label, shortcut and chevron spacing; the integrations feature card uses a light illustration-style backdrop with dark copy; a new project view's card floats 8px inside the frame, its breadcrumb separator and Copy URL button match the reference, the timeline layout carries Today and zoom in the view toolbar (the Insights toggle stays on the saved-view toolbar), and timeline bar names are 13px/500; the document history list keeps the reference's 23.337fr share.
- Second desktop pass on the shell and documents areas: the sidebar team menu opens 4px under its more button and the open trigger keeps the regular text colour, the create-issue composer only offers the Cycle chip for teams that have cycles turned on and names its property chips like the reference ("Change status", "Change priority. No priority is selected", ...), the team key in its header is bright, the document options menu is a fixed 264px list with spacer rows, document and team documents avatars use the white initials colour, the subscribers popover lays out the agent badge on the name's baseline, the document history dialog leaves a third of the free height above it and splits its panel 23:7, and the team documents toolbar row is 43.5px tall.
- Match the desktop issue page to the reference: the reply row under a comment is a one-line composer with attach and send buttons, comment times keep the lighter 13px ink and an 8px gap, an issue's first event reads "created", the right-click row menu lists "Remove" after "Mark as", menu rows keep their natural width so the widest row's shortcut keys sit on the reference's sub-pixel, the due date and remind me panels keep device-pixel positions and never wrap their widest row, menus built on the row context menu snap to whole pixels, the selected triage row brightens its meta line, and triage creator avatars use the 9px/400 initials.
- Match the desktop issue lists to the reference: board columns follow the workflow (Backlog first, then Todo, In Progress, Done) and list every sub-issue as its own card sorted with the others, the columns sit 348px apart, the display options panel leaves out the Creator chip on desktop, an unnamed cycle shows its number on the row chip, the filter submenu sits 1px further from its menu with the count text 0.25px lower and a bright marker on the row that owns it, the Documentation pill and the 180px-minimum row context menu use the reference surfaces, a folded list group keeps the 40px group pitch, a sub-issue row's parent crumb follows the title flush, and the new issue view defaults to Save to Workspace with a text separator in its breadcrumb. The empty Assigned tab shows the reference illustration with a Create new issue button, and the "No issue details" text sits in its own span.
- Paint initials avatars like the reference: a person, app or agent without a picture and a workspace without a logo get one of 108 colours (36 hues 10° apart at LCH lightness 40, 55 or 70, chroma 60) derived from their id, replacing the four-colour palette, so the colour is the same on every surface and two people with the same name keep their own. The profile, comment, Pulse, review, mention, presence, customer owner, AI settings and views page avatars that painted a fixed colour now use it too. New workspaces no longer store a colour, and a data migration clears the colour every workspace used to be created with (`#5E6AD2`); a colour set through the API still wins.
- Keep the desktop display options panel, the document info and subscribers popovers and the notification snooze submenu on the device-pixel position the layout gives them (half pixels at 2x) like the reference, which only snaps its menus and pickers to whole pixels; the triage panel's command buttons sit at the end of its 44px header.
- Match the desktop sidebar team menu and workspace menu to the reference: menu rows use an 8px icon gap, "Leave team…" has no icon column, the open team row's more button keeps no extra fill, and both panels have no padding of their own (6px spacer rows open and close the list).
- Match the desktop keyboard shortcuts panel to the reference: the title is a content-sized heading centred in the 24px row it shares with the close button (half a pixel lower), keeping the 71px search start.
- Match the desktop command menu to the reference: the query row and the list lay out at the panel's full 720px border-box width (rows and shortcut hints sit 1px further right) and the list is the panel height minus the 46px query row.
- Desktop Reviews onboarding: the secondary pills (Learn more, Connect GitLab) use the toolbar pill fill and carry no ring in dark, like the reference.
- Desktop Pulse view tabs: tab labels use the normal line height so the text sits at the reference offset inside the 28px pill.
- Desktop inbox filter menu: the Add filter menu is modal, so toolbar buttons behind it no longer take hover while it is open, and the shortcut key hint uses the reference border colour.
- Match the desktop agent area to the reference more closely: the Loops editor title is 24px/600 and its trigger sentence, Add connector and Team access controls use the reference ink, the date field drops its calendar icon and the interval field sizes to its value with a chevron, the loop hub composer spaces its actions 12px apart, loop run tabs and lists draw their dividers as hairlines (so nothing shifts by half a pixel), the run page's "This Loop is disabled" chip uses the pill background, and the Loops list template cards show the trigger label and use the reference action labels (two new templates: "Update issue priority based on demand" and "Project hygiene"; the catalog now has eight).
- Give the session page's chat column the reference's drag handle ("Resize agent chat", 360px minimum, remembered per browser, ArrowLeft/ArrowRight to resize), keep its copy button 12px below the last reply, name the agent send button "Send message", let the agent chat switcher popover open 4px below its button with the reference's border and a 320px content width, and show inline code in issue text with the reference's 7.5% tint.

- Match the desktop documents area to the reference more closely: the document selection toolbar matches the reference ("Move selection to new document" now lives in the ⌘K command menu while the editor holds a text selection), an open subscribers popover keeps the bell highlighted, the history version rows and the comment composer (placeholder colour, 12px inset, send button overhang) use the reference's measurements, the documents list keeps a 2px gap above a group that follows rows and centres each document glyph in its button, the slash menu hangs 4px under its chip with 5px separator margins, and the insert menu draws the reference's glyphs. The document menu no longer shows a trailing separator when Delete is not offered.
- Follow the reference's issue-list defaults: a view that stores no group order (a new view draft, team lists) groups statuses In Progress, Todo, Backlog, Triage, Done, Canceled, while saved views keep the order they stored; the issue label picker lists labels already in use under "Frequently used" and the rest under "Workspace labels", puts selected labels first with a divider and no heading, drops the headings while searching, and starts its heading flush with the top of the list
- Rebuild the project's "connect Feishu/Lark group" dialog on the reference's project Slack window: a 700px dialog (13px radius, 20px padding) with the chat app's mark, title, the project's icon and name, a one-line description, a divider, a "Project notifications" switch section, the group picker right under it, the notification options as 32px checkbox rows, and the Feishu-only settings (team, default template, card language, group actions, requests) two to a line, so the form is short; it opens straight on the form when no group is connected yet, and is a near full-width dialog with native selects on phones.

- Fix the project's "connect Feishu/Lark group" dialog: its select menus opened under the dialog overlay, so the group, team, template and language options could not be clicked, and picking a team dropped the project from the binding's scope (a project dialog now starts on its only shareable team and keeps the project). The form is rebuilt in the project notification panel's system: each row has its label on the left and a 24px pill select on the right (described rows put the select under the copy), with the panel's checkbox rows, native selects on phones and real-click tests on desktop and at 390px.

- Match the desktop projects area to the reference more closely: the projects list uses the 48px Lead track, a centred header title and a 4px add-view gap; the display menu aligns to its button; the initiatives list uses the 6px column gap and toolbar button fill; the project header, properties panel, milestones header, project and milestone menus, activity composer and issue toolbar follow the measured geometry and colours; the initiative detail tracking and value colours match; and an empty cycles list shows the bare title.

- Match the desktop settings pages to the reference more closely: buttons inside cards and rows and select triggers use the settings control ink (and light-theme select triggers keep the same 30px height as dark), the Docs links end in the arrow with a 4px gap, the label pages header actions sit level with the title 8px apart, the members role column header and Export CSV, the teams grid columns, the notifications status dot, the preferences emoji sample, the integrations cards and the team hub title use the reference geometry.

- Move skills out of a dedicated button in the agent composer (Agent page, floating panel, loop run reply and the project creation assistant): the Skills button and the attach button are replaced by one "+" menu (File with its key hint, and a Skill submenu listing the newest skill first, with a search field once there are more than three and "Create skill" only while there are none), and typing "/" at the start of a message or after a space opens a Skills section (the newest four, or every match once something is typed) with Insert media and Attach files, plus a hover card for the focused skill. A chosen skill becomes a chip in the message, so a follow-up message can run a skill too (the server now accepts `skillIds` on a follow-up and adds them to the conversation); phones get the same menus as the shared command sheet.
- Rebuild Settings › Issues › SLAs on the reference's layout: a header with the Docs link, one card with the SLAs switch (and the work week while SLAs are on), then "Automation rules" as one card per rule reading "When Priority is Urgent / Then Add SLA of 24 hours from escalation" or "Remove SLA", with edit and delete buttons on hover (always shown on touch), drag or Alt + arrow keys to reorder, the rules greyed out while SLAs are off, and a rule dialog with conditions (priority, team, status, label, project), the action, the duration in minutes, hours, days or weeks, and calendar or business time. The rule list and dialog read in Chinese. A workspace that never chose keeps showing SLAs on when it already has rules, so the page and the SLA display option agree with what the server does.

- Give SLA automation rules an action and an order: a rule can now add an SLA or remove it, rules are evaluated top to bottom and the first enabled rule an issue matches decides its SLA (the way the reference set works: Urgent and High get a deadline, Medium, Low and No priority have it removed), an issue that matches again after its SLA was removed starts a new clock, new rules go last, and `POST /api/sla-rules/reorder` saves a new order. Rules saved before this keep working as rules that add an SLA, but an issue that matched several of them now follows only the first.
- Match the desktop issue lists, boards and views to the reference: list headers keep their insets on one inner row, group titles and the bulk bar use the reference's text colour, selected rows tint their date, board columns leave 8px under the sticky header, and the Views page and triage list use the reference's insets and control backgrounds.
- Open the filter menus with no highlighted row (arrow keys or the pointer highlight one), keep a hovered row's chevron muted, keep the Display options and Add filter buttons highlighted while their menu is open, and tighten the display menu's section captions and the filter value rows' count hints.
- Tidy the new-view editor to the reference (dim name placeholder, 10px resource tabs, 90px header block, create button colour), and add a New issue action to the My issues header on desktop.

- Offer "This evening" and "In 3 hours" in the issue Remind me menu at any hour before 17:00 and 15:00 (the reference shows them at 00:22 and 05:43 too), in the order of the reference list.
- Size the issue options menu and its submenus to their rounded content width (no fixed 318px Remind me or 232px due date width), so key hints and dates line up with the reference.
- Open desktop menus, pickers, popovers and tooltips on whole pixels (the nearest pixel of their unrounded position) instead of half pixels at 2x, as the reference does.
- Set desktop description text at the face's automatic optical size instead of a forced 14, which made links 0.3px wider than the reference.
- Give the issue's parent link the reference's transparent half-pixel border so its identifier and title sit 0.5px further right.
- Size the property pickers' search shortcut keycaps with a 1.1 line height (17.1px tall) like the reference.
- Match the issue sidebar's empty label and project triggers to the reference: the button keeps the primary ink with only its placeholder muted, 6px between icon and text, the hover and open background of the other triggers, the same left edge (so the labels popup opens 1px further right), and the accessible name "Add labels".
- Space the issue header's identifier from its title by 0.43em (5.6px at 13px) instead of 6px, which moves the favourite and options buttons 0.4px left.
- Start the issue activity rows 0.5px further left (the whole row, text included, rather than only the icon), so relation links and times line up with the reference.
- Draw avatar initials in plain white instead of the theme's accent label colour, as the reference does.
- Say why a loop's outputs could not be read: the "Couldn't determine outputs automatically" notice in the loop editor and on a run now adds what happened (the model returned only reasoning, the reply hit the length limit, an empty or withheld or unreadable reply, a tool call written as text, outputs in the wrong format, no model configured, or a failed or timed-out request) and what to do, in English and Chinese. The loop API serves it as `outputContract.fallbackReason` (`class`, `explanation`); contracts saved before show the generic notice alone, and no model output or reasoning is ever shown.

- Make the Helm chart's `config.file` `server:` settings take effect: for a variable the chart sets itself (`config.appUrl`, log level and format, database pool, Redis, S3, chat platform, coding values via `server.env`, ...) the chart now writes the file's value instead of its own, while `config.env`, `extraEnv` and secrets still win over the file. Settings that follow from the Pod (`httpAddr`, database and storage drivers, Redis mode, image and volume paths, the trusted CA file) fail rendering with the chart value to use instead. Deployments without `config.file` render byte-identically, and the example config now works as `config.file`.
- Let the config file's `defaults.workspace` set a new workspace's workflow statuses (`workflowStates`: name, type, colour, description, position, default, and the reserved duplicate status) and its labels and label groups (`labels`, `labelGroups`), shared by its teams like the built-in set. Every status type must be present, names are unique, colours are `#RRGGBB` (or `lch()` for statuses), and errors name the file, line and key; existing workspaces and teams created in them keep their statuses and labels. A new team now starts in its workspace's default status instead of always Backlog.
- Add `FLOW_DEFAULT_LANGUAGE` (`en-US` or `zh-CN`), the environment form of the config file's `defaults.user.language` for deployments without a file: it sets new members' language and the sign-in pages' default, accepts only supported languages, and wins over the file.
- Match the desktop sidebar's help button to the reference: a 25 by 24px quiet button with 8px radius and 4px side padding at 15px from the sidebar edge (the main and settings sidebars alike), in the muted sidebar colour in both themes instead of a circled outline.
- Keep the team issue list header's New issue action 8px from the frame edge instead of 7.5px.
- Centre sidebar team names in their 28px row by their own line box (0.25px lower), and size the editor selection toolbar's shortcut keys with a 1.1 line height so each key is 21.1px tall.
- Show the reference's hover hints on issue list group headers (T with "to collapse group" and Option-click with "to collapse all" on the chevron, "Add issue…" on the plus), make T collapse or expand the group under the pointer, give the Insights button a tooltip, and size the Time in status hover card (9px/8px padding, tooltip colours, 8px below the status icon) like the reference.
- Match the agent skill menus to the reference: right-click and the "…" button now share one 175px menu (Edit, Move to team, Use in chat, Delete) with a team submenu that moves a personal skill to a team, 68px skill rows with the 4px title gap and 24px menu button, and the "Discard changes?" dialog with Cancel and Confirm when leaving an edited skill.
- Match the composer's skill list to the reference's skill menu (plain rows 14px in, 175px wide with the submenu shadow) and keep "Create skill" for when there are no skills, and let the settings sidebar link read "Join or create a team" while there are teams to join.
- Match the Lark/Feishu group dialog and the project notification panel to the reference's notification panel (334.21px wide, 8px radius, 16px sections split by .5px dividers, 12px titles and options on 14.5px lines, 14px checkboxes, 24px pill buttons that grow to 28px on touch screens), make the dialog's notification options that panel's checkboxes, show the chat platform's mark in the panel's chat row, open the person card from an issue activity avatar above it with a 32px avatar and 400-weight initials like the reference, and drop the avatar's inset ring inside the card.
- Pick avatar initials like the reference: a single name shows its first two letters ("Hui" is HU), two words show one letter each, three or more show the first word and the last two ("Flow QA OAuth app" is FOA), and an email uses its local part.
- Size three-letter and "WW" avatar initials like the reference's avatar tiers (three letters 4px at 14px, 5px at 16, 18 and 20px, 7px at 24px, 9px at 32px; "WW" 5, 6, 7, 9 and 12px) instead of squeezing them to fit the avatar.
- Start team and workspace issue lists and new view drafts ordered by Priority (Manual stays the board default), show triage issues in a new view draft, and keep a draft's display from reading or overwriting the All issues display.
- Fix the project and initiative Lark/Feishu group dialog: selects and switches now render as Flow's shared select and switch (no oversized chevrons or square checkboxes), rows follow the settings layout, and the form scrolls inside the dialog on desktop and phone.
- Match avatar initials to the reference: one size-driven font size for every avatar (8px at 14px, 9px at 16, 18 and 20px, 11px at 24px, 14px at 32px) and a weight inherited from the row instead of a bold 600 or 500, so issue replies, property pickers, settings lists and panels read the same everywhere.
- Read an optional YAML configuration file (`FLOW_CONFIG_FILE` or `--config`, mountable from a Kubernetes ConfigMap) with a `server:` section for the non-secret server settings and a `defaults:` section for new workspaces, teams and members: language, team estimates, cycles, triage, auto-close, workspace feature switches and permissions, theme, home view and notification defaults. Environment variables still win over the file, defaults apply only to objects created afterwards, and unknown keys, wrong types, unsupported values and secrets stop startup with the file, line and key. The sign-in pages use the configured language for browsers that have not chosen one, and the Helm chart renders `config.file` into its own ConfigMap mounted at `/etc/flow`, rolling Pods when it changes. The server now embeds the time zone database, so IANA time zones validate in the minimal container image too.
- Align the desktop settings sidebar's "Back to app" link: it sits 0.25px higher and the chevron keeps its own 6px gap, so the link is 1px wider and the search field below stays put.
- Draw the saved view details panel cards with one real border and the shared card shadow (no double outline in the light theme), match the reference tab strip and row geometry, and show deactivated, SCIM-provisioned or unknown assignees by name or "Unknown user" instead of their raw IDs.
- Default the Workspace sidebar to Initiatives, Projects, Views and Loops with Customers, Members, Releases and Teams under More (saved orders are kept), and make sidebar rows colour text and icon alike at rest, hover and current page in both themes, with keyboard focus drawing only the ring.
- Match the sidebar More menu's rows, glyph slots, muted icon colour, hover, separator and light-theme border and shadow to the current design, use one filled glyph family for Asks and Customize sidebar, and keep Customize sidebar on one line.
- Refuse SAML responses whose assertion lacks a Subject, a NameID in a user format, a bearer confirmation or Conditions, comes from another issuer, uses the artifact binding or carries SAML elements in a foreign XML namespace, so a malformed signed assertion can no longer crash the sign-in handler or name a different user (GO-2026-6909).
- Organize team settings into Issues, Projects, Workflows, and AI sections with live counts and direct hierarchy and estimate settings links on desktop and phone.
- Check the phone Documents display popover's exact height after the shared property-chip spacing correction.
- Preserve fractional content insets in phone issue action sheets when the browser rounds hairline borders.
- Wait for the filter submenu's opening animation before checking exact avatar glyph containment in browser tests.
- Show uploaded pictures and application icons, not just initials, for team members, audit log actors, dashboard owners, document collaborators, project update authors and your own profile picture.
- Report a loop output-contract read whose model reply held only reasoning, nothing, or cut-off arguments by that class instead of a JSON error, retry it once with a class-specific hint, and keep the class in the fallback contract.
- Accept signed Feishu and Lark card clicks whatever unit their request timestamp uses, check the signature before the timestamp, name each timestamp refusal with safe diagnostics, and answer a refused card click with an error toast instead of an HTTP error.
- Preserve parent-trail line boxes and shared date insets in phone issue cards.
- Align phone review author names with the shared identity row's text track.
- Preserve the empty description line when centering phone OAuth application counts.
- Guard phone inbox filter and action glyph insets across both themes, languages and phone widths.
- Verify phone due-date submenu typography and exact issue-options search insets.
- Keep phone browser assertions aligned with complete inbox content tracks, the issue header hairline and natural review control text widths.
- Preserve the document directory's inner team-name weight on phones.
- Require the phone project Milestones section's exact position after the properties margin correction.
- Show each person's uploaded avatar or own initials colour, and each team's configured icon and colour, throughout filter menus, filter chips and people action menus on desktop and phone.
- Preserve the empty description slot in phone webhook rows.
- Match phone code-chip line boxes with a local monospace fallback that preserves the primary font's ascent and descent.
- Use the compact phone gap between group estimate icons and totals, replacing the cycle-only value offset.
- Include the member group divider in phone label centering.
- Align phone display tabs and document property gaps with their shared control insets.
- Use shared sidebar section spacing above phone team rows.
- Remove fitted phone activity offsets and restore subscription-button padding.
- Center phone sub-issue progress within the header's explicit grid track.
- Match phone issue-title paragraph tracking.
- Include the phone issue header's hairline in its box while retaining the content origin.
- Reserve the same border space in every phone cycle metric row.
- Preserve inline text baselines in phone issue summaries and document subscriber badges.
- Retain the transparent inner frame around phone initiative updates.
- Match phone label controls' hairline borders and intrinsic text alignment.
- Preserve the minimum name-column widths in phone member and label tables.
- Keep phone browser checks aligned with searchable Team moves and exact document subscriber-chip insets after entry animations.
- Wait for the agent composer's initial focus before testing the global command shortcut, so lazy page loading cannot steal the intended test focus.
- Center the phone composer's create-more controls on their text line.
- Align the phone composer team icon slot while preserving the chip's text spacing.
- Fill phone priority picker icon slots without shifting their centers.
- Keep phone command, help and property sheet content inside the hairline inset with consistent search widths and list padding.
- Wait for the phone context menu's empty state to clear before checking that its unfiltered rows return.
- Measure subscription and issue property sheets after their entry animations finish, preserving exact browser geometry assertions.
- Check desktop tooltip keycaps on both Mac and Linux, preserving exact spacing while waiting for the tooltip's opening animation.
- Run the phone inbox action geometry check at the strict phone gate's native scale and require exact content widths after the shared sheet sizing correction.
- Write Feishu and Lark personal notifications from the notification itself in the member's Flow language, with display names, the team's state names and times in the member's time zone; message-shortcut forms, request notes and group help no longer mix languages.
- Choose a group binding's **Card language** (English, Chinese or the platform default) in the group binding editor.
- Redesign Feishu and Lark link previews: compact cards per link type (issues and comments, projects and updates, initiatives, documents, cycles, teams, views, the workspace) in the viewer's language, a neutral "Flow link" line for anything the viewer or group may not see, and refreshed previews when the item changes.

- Accept Feishu and Lark card clicks in the legacy card request format as well as `card.action.trigger` (plain or encrypted, either signature scheme), so Assign to me, status, priority and Comment no longer fail with HTTP 401 when the app sends legacy callbacks.
- Recognize create commands in rich text messages and with full-width punctuation or no spaces, and log a secret-free reason code for every chat callback rejected or message ignored, and for every direct message answered without the Flow Agent.
- Read workspace metadata for chat workflows in process, so direct messages, card actions and group commands keep working in workspaces whose bootstrap exceeds the internal response limit; an internal failure now fails the job at once, tells the member and shows on the integration page.
- Show on the Feishu and Lark settings page which inbound message permissions the app has not been granted.

- Mirror comments written through MCP and agent tools (new comments, replies, edits and deletions) into Feishu and Lark issue threads once each: MCP comment writes now record the same events as the REST routes of their resource, on that resource and naming the comment.
- Show the update itself on Feishu and Lark project update cards (health, author, posting time in the team's time zone and the body as card markdown with a link to the update), redraw the card when the update is edited and retire it when the update is deleted.
- Write Feishu and Lark group cards, summaries and comment sync messages in one language, the group binding's (`language`, en-US or zh-CN) or the platform's default, and name people by display name.
- Preserve shared phone sheet geometry while matching labels at the strict gate's native hairline scale; cover panel and notification content positions.
- Retain capital spacing and tabular numerals in phone triage identifiers.
- Align phone breadcrumb glyphs to the text baseline and center status glyphs in their slots.
- Center phone milestone and composer controls in complete rows while retaining adjacent spacing.
- Use complete icon slots and consistent spacing in phone project controls.
- Match the phone team heading weight to the surrounding header labels.
- Preserve phone document filter-chip borders and full menu content insets.
- Keep the phone document history title and restore action on their natural flex rows.
- Align phone document subscriber checkbox and badge columns with their text.
- Include the separator hairlines in phone document metadata row flow.
- Keep phone filter and subscriber search content at the viewport inset width inside hairline borders.
- Preserve the inline text baseline of counts in phone filter rows.

- Align phone review metadata rows with the byline gap and shared icon insets.
- Align phone review narration code chips to the surrounding text top while preserving the panel's hairline insets.
- Let the phone review readiness action size itself from its full label.
- Preserve phone heading and row text tracks when font metrics round to half pixels.
- Keep phone review counts aligned with tabular digit metrics.
- Anchor the phone notification copy strip below its full header height.
- Use symmetric phone inbox filter insets and account for hairline borders in notification action content sizing.
- Keep the phone review agent header and transcript inside the panel's hairline border.
- Keep browser checks aligned with the shared desktop toolbar palette, Auto-closed filter inventory and composer position, using an isolated workspace for shell commands.
- Offer comment action tools in Agent chat, translate their Chinese step subjects, and synchronize the web tool fixture and exact MCP inventory contracts.
- Keep phone menu content widths independent of hairline border rounding, including notification action rows and dividers.
- Finish closing the desktop workspace menu and return focus even when an exit animation completion event is lost, preserving its divider and row spacing.
- Keep ordinary tooltips from blocking nearby controls or page shortcuts, retain the selected view-details fill with custom tooltips, and verify tooltip keycaps on both Mac and Linux.
- Restore shared phone picker content widths and consistent search/list insets while preserving Team filter row sizing.
- Cover the MCP count filter tree with a matching team predicate in the schema fast-path check.
- Give a favorited initiative star the removal label and tooltip, and cover the sidebar shortcuts, assignee profile links and filled star in isolated browser workspaces.

- Offer joining or creating a team beneath Your teams when no teams are joined, respecting team creation and membership permissions and translating the empty prompt.

- Share assignee profile cards across issue rows, boards and details, with visible profile and team links, live presence, known local time and out-of-office status; keep inactive people identifiable without active links.

- Show the sidebar Issues shortcut card on hover and keyboard focus, with shared tooltip styling and pointer dismissal.
- Align desktop issue filters with the toolbar popovers and end constrained filter menus at a partial row to show that more options can be scrolled into view.
- Keep Auto-closed available in the ordinary desktop issue filter menu.
- Use the title editor's optical font size for skill names and their placeholders.
- Protect unsaved skill edits when leaving through navigation, browser history, or a reload.
- Open the same Edit, Use in chat, and Delete actions from a skill row's right-click and button menus.

- Give shared desktop toolbar icon pills their measured resting, hover and open fills separately from text tabs.
- Size the desktop issue document and property rail with the shared container grid, so their gutters and columns adapt together as the pane changes width.
- Keep the labels sheet's half-pixel content alignment across browser scales without widening other phone menus.
- Move issues from the desktop Team property, issue options, row menus or the shared Command-Shift-M shortcut. On phones, change the team from issue options without adding a chip to the property row. Search team paths and keys, show the current selection, hide forbidden destinations, and confirm moves with the destination name and updated identifier.
- Remove an issue's project and milestone on a team move when the project does not include the destination team; retain projects shared with that team.
- Put open issues moved by a non-member into the destination team's triage, while retaining closed states and the existing team-move event path.
- Reset phone drawer navigation when focus returns to its pinned header, including on reopen, while preserving the hardware-keyboard skip link.
- Show the shared computer artwork on the unavailable Shortcuts page and center not-found content without the regular settings top padding.
- Give pale workflow status icons their own light-surface lightness ceiling while keeping saved colors and the project palette intact.
- Align the document subscribers popover with the header's half-pixel button geometry.
- Use the shared 13px date-command typography in the phone issue options Due date submenu.
- Cover phone parent issue rows with labels and sub-issue counters at both phone widths, themes, and languages, including the avatar inset and full pill containment.
- Match label picker checkbox and dot geometry, reveal empty checks during keyboard navigation, and let phone picker rows and composer search fields fill their shared surface.
- Wait for the label picker's opening animation before hovering its rows in the shared menu browser checks, preserving exact phone geometry assertions.
- Suggest next steps on issue comments with Flow Agent. Personal Agent settings control suggestions; editors can accept status, assignee, priority, label, sub-issue and link proposals or dismiss them. Acceptance records normal issue activity and resolves once across concurrent clients.

- Match the phone issue property sheets to the shared sheet: 13px rows, a heading chip that names the issue ("Assigned users" for assignees), cycle rows with their dates and state, "Workspace labels", the static status glyphs and a due date list that opens as a sheet with the cycle ends. Also draw the not-found page with the phone header and drawer button in the interface language, send `/settings/account` to the profile, show the Documents crumb on phone team documents, fill the project details toggle while the panel is open, translate the "search" tool row and read chat history times in Chinese like every other relative time.
- Show Agent personalization skills as name and created/updated rows with a row menu (Edit, Use in chat, Delete) instead of raw Markdown, and open each skill in the shared rich-text editor so headings, bold, lists, code and links render and save back as Markdown with their line breaks intact; the skill page asks before discarding edits and matches the phone layout.
- Add searchable multi-team search filters, editable chips, shared links, and Chinese copy, and keep long picker values and team keys within their rows.

- Validate exact Team predicates in issue queries and support the same filter trees in MCP issue list, count, and search, with team-scoped workspace search results.

- Verify compact composer and clipboard toast styles at the shared 880px boundary, and isolate the desktop route matrix by viewport so its full coverage does not share one test deadline.
- Check unsafe translation placeholder replacements per source file so the full repository scan stays within individual test deadlines in coverage runs.
- Require archived issues to be restored before changing their content or properties, make their editors and property controls read-only, and offer Restore in issue options.
- Match the desktop project timeline to the reference: the axis uses 11px labels centred on weekly ticks (every other week is numbered once ticks sit under 35px apart, so Quarter zoom no longer crowds) with month and week tick marks, month names that no longer stick to the pane edge, no rule under the axis, dashed month lines through the axis and a fading today line; a bar's name now slides along its bar clear of the names column so a long-running project stays readable; each project row shows its health, status, priority and lead buttons after the name; the names column covers the whole pane; bars use the measured fill, border and shadow; the priority icon bars sit 1px higher.
- Match tooltips to the reference: 28.1px surfaces with the key caps 8px after the label and 5px from the edge, labels at weight 450, shortcuts in title tooltips drawn as key caps without wrapping, sidebar link tooltips beside the row ("Go to inbox" with G then I, the team's name with Ctrl ⇧ 1), and tooltips on Add Filter, Show display options, Open details, the favorite star, notification settings, New issue, the team crumb, Help, the Agent dock and a row's priority and dates. Keep the agent session chat at 560px wide, anchor the agent error row's icon and Retry to its first line behind a styled Details toggle, and keep the issue chip's identifier on one line in the floating agent panel.
- Fix uploaded OAuth application icons not loading with authentication on: an uploaded icon now records the workspace and admin that own it, is readable by the members of the application's workspace and of the workspaces that installed it (any signed-in account for a public application, whose consent screen anyone may see), and is served inline with its upload's media type, `nosniff`, a sandboxed no-script Content-Security-Policy and `Cross-Origin-Resource-Policy: same-origin`. Application logos under `/uploads/` must be icons their own workspace uploaded, and the consent screen shows uploaded icons.
- Fix uploaded workspace logos not loading with authentication on: a logo records its workspace and is readable by the workspace's active members while it is the workspace's logo; invitation and invite-link previews return it as a 15-minute signed URL for people who have not joined yet, and `logoUrl` accepts only the workspace's own uploaded logo. Icons and logos uploaded before owners were recorded get an owner at startup from the application or workspace using them.

- Match the desktop issue list to the reference: one identifier column across the whole list, the Cycle glyph on the Cycle and Added to cycle filters, right-aligned submenu markers, muted row context menu glyphs with fixed Status, Due date, Move and Unsubscribe shapes, display options that start with Show matching nested sub-issues and Due date, Cycle and Pull requests on, leave out Cycle, Estimate, SLA, Release and My activity date when the issues cannot have them, and sit on normal line height with the reference's bottom padding, a divider after Settings in the workspace menu, the 750 by 262 create issue composer on the reference's 12px insets, and the Activity heading 18px under the sub-issue list.
- Verify team sort announcements in both directions, hold the actual subscription save request while checking disabled menu states, and assert the phone startup shell geometry independently of the desktop sidebar.
- Fix regressions: restore the phone team settings page padding and width, keep empty columns on project, cycle and My issues boards in the Hidden columns panel unless "Show empty columns" is on, list the phone cycle figures as label and value rows so "Days remaining" no longer wraps, insert names containing `$&` or `$'` into translated text as written, space the inbox row Snooze key and submenu triangle 6px apart, draw the workspace menu submenu triangle like every other menu, keep the issue composer title at the measured offset without padding, and restore the 120px Lead column on the projects list.

- Keep the desktop sidebar and page controls docked above 880px, using one shared CSS and React layout boundary so 1024px no longer mixes a drawer with desktop controls.
- Give light-theme project property pills the same shared mobile fill and border as sibling issue properties.

- Keep phone issue labels rounded and ellipsized within their slots, and preserve Error session pills and full assignee avatar clusters in My issues and team lists.

- Wrap long project names in the editable overview title and commit with Enter or blur.

- Keep Issued keys descriptions inside their card on phone and dim the default home-view suffix in the open menu.

- Check the desktop label picker's exact 60px text offset after its opening animation finishes.
- Share 1px keyboard focus rings across controls, with inset navigation rings and spaced checkbox and toggle rings.
- Expose Skip to content to hardware keyboards on phones, with Enter moving focus into the main content.
- Start the slow workspace hint's 0.8s fade 8.8s after DOM readiness and preserve its clock when React takes over the startup screen.

- Show cycle dates in the interface language, use tabular numerals for cycle percentages, align the cycle page breadcrumb and item list with the directory, keep the phone cycle insights panel inside the viewport, translate the Loops template cards, and stop partial translations of sentences that end in "issue views".

- Align browser regressions with label checkbox opacity states and searchable phone subscription submenu navigation.
- Show an Offline pill in the sidebar header in place of the workspace name while the browser is offline, draw the first-load surface as the app shell (blank sidebar column, main card and the Flow mark) instead of a full-window splash, and add a "Skip to content" link as the first Tab stop on desktop.

- Give primary buttons a hover fill (Create issue), stop disabled comment buttons from painting hover, and draw sidebar, header and bottom-bar focus rings as a 1px accent ring (none on section toggles and team rows).
- Show whole-character initials for emoji-led names, colour every person avatar by user id, truncate long assignee names in the issue property column, and mention people written next to CJK text or with one-character names.
- Match the desktop issue board to the reference: card and pill fills, hover fill and default cursor, a sticky column header over a column panel, sub-issue progress as an inline pill, the shared column menu surface, no top padding, and rows that fit their content.

- Match the issue display menu to the reference: wider layout tabs, flat controls, the 10x23 select chevron, tighter section captions and an 8px-inset footer; the Groups section is phone-only.

- Restore the submenu triangle stylesheet so the triangle is right-aligned in every shared menu, and show the phone Display dot only when the options differ from the view defaults.

- Open search date presets before a custom date dialog, with two desktop calendars, typed periods, all five precisions and draft Apply or Cancel actions.

- Apply issue-menu surface tokens at the shared component rule so phone shadows and rounded submenu headers remain intact.

- Recompute shared search date ranges when fiscal settings arrive and discard invalid date chips with their requests.

- Keep the project date picker at its full calendar height, fit all seven weekday columns inside its padding, and keep phone popovers within the viewport.

- Share English and Chinese typed-date parsing across snooze, reminders, due dates and command pages, preserving IME confirmation.

- Use the same first-weekday preference for Pulse groups and calendars, including Tuesday through Friday.

- Restore the desktop issue-options due-date submenu width and hidden shortcut, and size search date filter menus to their content with date precisions on one row.
- Use the shared settings search magnifier and match its visible icon fill in both themes.

- Keep the shortcut search's neutral border and restore its accent focus outline.

- Match the desktop chat history icon to the sidebar navigation foreground.

- Restore the layered gradient outline on the phone agent watermark.

- Balance agent starter descriptions and use the shared Loops glyph.

- Restore the issue title baseline and dim the empty phone assignee chip.

- Align the command input hint and use the matching issue and label command glyphs.

- Align keyboard shortcut rows and the search caret with the shared panel typography.

- Align settings directory groups, resting sort arrows, search icons and search placeholder colors.

- Keep directory sorting on supported columns with consistent ascending and descending indicators.

- Match regular dark toggle thumbs to the shared 14px geometry without a shadow.

- Open phone command sheets without selecting the first row until pointer, keyboard or search input.

- Keep Chinese phrases whole: verb catch-alls no longer leave an untranslated noun in a translated sentence, and picker labels, retire-team copy, row dates and status group names read in Chinese. A coverage test now fails when a `t()` key has no Chinese entry.
- List cycles on a timeline on desktop, as on the phone: dates and dots on a rail, a Current/Upcoming status pill, a capacity ring and the scope in aligned columns, and the started cycle opened with its chart and the Scope, Started and Completed legend. Hovering the chart reads a day's figures.

- Rebuild the cycle details card around a Progress section (legend, chart, one set of breakdown tabs with how much of each row is done) and a Planning section, and show the cycle icon and a switcher chevron in the breadcrumb.

- Draw each weekend of a cycle chart as one hatched band in the track colour instead of one thin, bright stripe set per day, and put the phone cycle dates against the rail.

- Align the document metadata and subscribers popovers, the document history selection, the submenu triangle and row icons of the inbox and document menus, the snooze field, the inbox filter icons, review descriptions and phone review tabs, and the project update composer tab ring with the measured reference.
- Keep issue display selects on one line, show supported nesting choices, and hide unchanged view-default actions.
- Match issue filter and row-menu glyphs, restore the sub-issue activity divider, and keep pale status rings visible in light themes.
- Retain empty issue-board columns in the collapsible hidden-column panel, including server-backed boards.
- Restore project row hover and selection paint, respect ungrouped project displays on desktop, and reveal empty target-date controls on interaction.
- Match document heading interaction states and tinted groups, and use natural actor spacing and property-row geometry in initiative details.

- Restore avatar sizes and fit initials using measured text bounds, including wide Latin and CJK pairs.

- Match workspace, team, label and phone context menu interaction states, and complete Chinese navigation labels.

- Preserve phone issue breadcrumbs, wrapped project activity and composer spacing, and muted reviewer prompts.

- Restore review issue link-type choices and persist Resolves, Contributes and Related associations with each linked issue.

- Match subscribed document rows to the shared menu highlight color and phone inset in pointer and keyboard states.

- Translate command navigation and saved-chat feedback labels into Chinese.

- Use shared phone menu geometry and submenu navigation for issue, team, project and Skills controls.

- Restore shared inset menu highlights, chip hover feedback and perceptible button hover in both themes.

- Reserve separate label checkbox and icon tracks and reveal unchecked subscription boxes on highlight.

- Let filter value menus size to their labels within the shared maximum width.

- Keep small avatar initials on one line and preserve avatar proportions beside long member names.
- Share issue title and sub-issue label styling and remove special due-date menu sizing and hidden shortcuts.

- Use the shared phone menu surface for issue options and its submenus.

- Honor every first-weekday preference in settings and calendar controls.

- Add drafted search date filters with on/before/after comparisons, five date precisions, Cancel and Apply, using existing API range filters.

- Keep phone property submenus above their parent overlay so grouped project labels and Back remain tappable.

- Let team label headings wrap beside actions and keep their breadcrumb in normal phone layout.

- Place the phone team overview shortcut below wrapping team titles.

- Keep team member CSV export available on phones.

- Reveal label row actions on hover, keyboard focus and while their menu is open.

- Restore desktop display choices for release, SLA and personal activity dates.

- Offer Release in issue options before a workspace has releases or pipelines.

- Parse Chinese snooze examples and report invalid dates in both notification snooze menus.

- Keep review onboarding features reachable at narrow desktop widths.

- Separate the property and value in phone inbox filter search results with a chevron.

- Update desktop browser checks for plain board issue counts and the dedicated MCP connector settings route.

- Check numeric filter readability with realistic counts while allowing extreme values to ellipsize, and close only open filter menus in browser state checks.

- Repaint phone cycle timeline charts immediately when the resolved interface theme changes.

- Keep document names unchanged in subscriber chips when the interface language is Chinese.

- Let document action menus size to their command labels and inherit the shared menu row height.

- Restore People with access in phone document command menus for owners and administrators.

- Preserve rich text, hyperlink targets, and nested block structure when moving a document selection to a new document.

- Preserve unrelated document content when a selection changes during a move, track intervening edits safely, and keep the removal undoable.
- Preserve explicitly chosen team workflow colors across issue, composer and board glyphs, including choices matching legacy defaults.

- Fill the team favorite star when its saved selection is active.

- Retain tool targets and search details in expanded Agent work on phones.

- Restore the shared Display options keyboard focus ring on phones.

- Keep phone search calendars outside the clipped filter menu so every day is visible and clickable as soon as the calendar opens.

- Use light-theme backgrounds and ink throughout the phone settings drawer, including selected navigation and blurred search text.

- Route MCP connectors to a dedicated settings page with connector controls, selected navigation and a phone selector that stays below its label.

- Preserve authored email hyperlinks in Agent messages while leaving bare user email addresses as plain text.

- Show real board estimate totals, including complete server buckets and each team's unestimated-issue policy, while keeping issue counts distinct.

- Use the estimate triangle on phone board cards without fabricated cycle progress.

- Apply team summary selections as Team filters, repair earlier invalid selections, and retain matching issues after reload.

- Skip punctuation in shared workspace initials, preserving readable phone Settings avatars and whole CJK and accented characters.
- Keep desktop filter categories and numeric comparisons readable within the existing submenu width limit, expose complete selected filter values through tooltips and accessible descriptions, and distinguish pending disabled filter actions.
- Fix reviewed phone regressions across Inbox, Reviews, Pulse, projects and team Documents: compact filter searches and keyboard focus, canonical issue links, translated command search, functional review issue menus, persisted reactions and attachment uploads, state-colored icons, stable counts, readable long names and drafts, chronological activity months, light controls, single-line team tabs, visible menu focus and unclipped filter dividers.

- Check desktop issue-filter search visibility, non-overlap and filtering without a platform-specific input width.

- Let team owners manage their chat group bindings through workspace authorization, and use the documented Feishu PKCE token exchange with separate OAuth failure reasons, translations that survive dictionary loading, and secret-free stage diagnostics.

- Align desktop issue-filter menu width, window-edge spacing, search hint gap, and submenu overlap with the shared menu measurements.

- Keep workspace switches on their selected workspace by resolving home-page redirects only from that workspace's snapshot, with browser coverage for menu actions, shortcuts and Chinese avatars across desktop and phone layouts.

- Restore visible workspace-menu chevrons, inset rounded menu hovers and a bounded workspace switcher; keep Chinese and mixed-script workspace initials centered without clipping across shared avatars.

- Suppress repeated chat message shortcuts for a full elapsed minute, including taps across a wall-clock minute boundary.

- Guard phone triage age readability, non-overlap and alignment across the week-to-month text transition without platform-specific glyph widths.

- Align desktop project team controls and section spacing with the shared overview measurements.

- Keep the shared desktop project Lead track compact and stable when opening display options; match desktop document title metrics, let document action menus grow with translated content, and use the measured milestone row inset.

- Align desktop project header content insets and cycle breadcrumb separators with their visible chrome.

- Align desktop cycle directory contrast and breadcrumb spacing, keep open project action triggers unfilled, and clarify milestone submenu indicators.

- Match desktop project metadata, resource spacing, activity tabs, and issue-intro keycaps without changing phone layouts.

- Keep agent approval, change-state and feedback saves and release access-key bookkeeping off issue and discussion hydration.

- Keep migration preview/mapping/invitation bookkeeping, token-rotation results and sync-group decisions on metadata-only writes while preserving source bundles and audit entries.

- Save document attachments, intake address edits, application secret rotations and review writeback results without hydrating unrelated issue records.

- Save Loop output contracts in a narrow transaction over the Loop and its versions without loading issue or discussion collections; late model results still fill matching versions without changing the edited Loop or person-chosen contracts, and unchanged saves write nothing.

- Align desktop initiative overview heading insets, property icons, resource and reaction controls, and project toolbar open states while preserving phone controls.

- Keep phone Snooze, issue-row, Move to, and Labels submenus inside the viewport, with nested levels replacing their parent and a Back action; preserve desktop cascades.

- Keep the desktop project timeline grid and today line extended through the viewport when only a few projects are shown.

- Verify desktop text shaping, equal-width digits, and workspace-name containment without platform-specific glyph-width snapshots.

- Check desktop issue picker readability and search behavior across platforms without fitting tests to intrinsic input widths.

- Keep desktop issue project search on screen when a long project menu opens above its trigger, scrolling the options within the available space.

- Match desktop initiative directory column labels, title contrast, and update-count hit areas without changing phone styles.

- Correct desktop workspace-name optical sizing and issue-identifier capital spacing using the existing Inter font.

- Remove the unselected initiative column gutter from project lists and use the standard lead width while keeping display-property toggles aligned.

- Align desktop project timeline month labels, project icon slots, and the today marker while retaining timeline zoom and centering behavior.

- Match desktop issue team-selection groups and compact label-chip insets, and honor subscriber avatar images.

- Match desktop issue selected identifiers, bulk-command surfaces, summary-tab labels and open-picker states, and align view-editor action groups while preserving phone spacing.

- Align desktop triage row hit areas, toolbar gaps and empty-selection action surfaces while preserving phone rows.

- Align desktop project and initiative icon surfaces with the shared page icon radius, padding, and tint.

- Restore desktop issue-row subscriptions and keep relation removal after the standard action groups.

- Align desktop new-view header actions, icon surface and form foregrounds, and keep the applied-filter hairline at its measured tone.

- Keep desktop project and initiative rail surfaces and project metadata at their intended foreground and border colors while preserving custom theme palettes.

- Align desktop issue row-menu shortcut slots and submenu list insets, and restore the coding tools action icon.

- Align desktop initiative sidebar property columns, empty-value labels, and compact picker typography without changing phone controls.

- Match desktop issue-filter highlighted labels, submenu markers, shortcut padding and count insets while preserving phone pickers.

- Match the desktop coding-session copy control foreground to its shared text token.

- Match desktop issue identifier tracking and saved-view directory name contrast while preserving phone typography.

- Align desktop triage property chips and document insets, and preserve label and empty project control contrast while their menus are open.

- Keep desktop loop picker entity names at the primary foreground while retaining muted team keys and phone styling.

- Correct desktop issue parent typography, property insets, sub-issue icon sizing, and due-date submenu search presentation.

- Match desktop issue details-toggle fills and applied-filter borders and add-control padding without changing phone controls.

- Keep the selected property option highlighted when a picker opens or its options finish loading.

- Give desktop notification menus a separate list inset and snooze separator while preserving phone menus and dated snooze actions.

- Align desktop project and initiative description editing areas while keeping their text aligned with the content column.

- Let desktop inbox action menus size to their labels and shortcuts without a negative shortcut offset.

- Align desktop shell navigation insets, issue navigation targets and sidebar search tooltip weight while preserving phone styles.

- Use the muted desktop estimate placeholder when an issue has no estimate, retaining the selected-value and interactive foregrounds.

- Align desktop board identifiers, dates and parent-trail typography with the shared metadata foreground and measured separator size.

- Keep desktop inbox filter triggers transparent away from hover and give selected filter labels and icons the highlighted foreground.

- Align desktop issue activity and comment avatar typography without changing phone avatars or the user colour palette.

- Align desktop saved-view headings, metadata, favorite controls and summary tabs with their measured presentation.

- Align desktop member and team directory search fields, sort labels, role text, and filter spacing without changing phone controls.

- Match desktop settings docs links, row actions, security session text, and team overview copy to the shared settings typography and spacing.

- Align desktop integration discovery borders, category badges, feature copy and carousel controls, keeping navigation arrows outside the tab list.

- Align desktop property search-header spacing and shortcut padding while preserving phone pickers.

- Match desktop issue-board title contrast and linked team breadcrumb foregrounds without changing phone styles.

- Align desktop milestone menu text weight and highlighted text and icons with the shared action menu tokens.

- Record the desktop document parity closeout, with each residual comparison classified and coverage limits kept explicit.

- Scope the desktop document subscriber badge audit to its named user and measure metadata alignment in one animation frame, avoiding ambiguous badges and transient geometry failures.

- Align desktop issue-list disclosure controls, group and row text, and My issues toolbars while preserving the Insights action and phone layouts.

- Align desktop label table columns, sort affordances, search surfaces and editable label names without changing phone tables.

- Align desktop project display chips, list foregrounds and table captions with the shared panel surface, leaving phone styles unchanged.

- Match desktop Loop schedule sentence typography without changing phone controls.

- Keep desktop Pulse empty-state illustration, copy and actions in separate, consistently spaced groups without changing the phone view.

- Align desktop Loop foregrounds, category tabs, table gutters and run controls with shared surface rules, preserving phone layouts.

- Group desktop editor selection actions after the formatting divider, align slash-command and comment controls, and match document-list and history-author spacing while preserving phone layouts.

- Match desktop Agent example spacing and skill-menu outlines, and align coding-session prompts, copy controls and typography without changing phones.

- Match desktop board column gutters, status-icon sizing and hidden-column typography without changing phone boards.

- Align desktop document metadata, subscriber labels and history surfaces with their shared foreground and border rules, without changing phone layouts.

- Align desktop inbox frame and menu borders, shortcut labels and read-notification text with the shared surface palette.

- Align desktop issue document and property-rail inset ownership and the open options-button surface without changing phone rules.

- Keep desktop personal settings actions transparent and aligned, with a compact Customize label and descriptive accessible name.

- Match desktop issue reply placeholder typography and comment action padding without changing phone controls.

- Restore desktop Reviews onboarding content, preview and integration actions with Chinese translations while keeping the phone connection view.

- Match the desktop issue header foreground, create-button inset and toolbar spacing while preserving compact layouts.

- Keep desktop inbox header insets on its inner toolbar while preserving the title's text bounds and phone layout.

- Match desktop toast dismiss padding and muted foreground without changing phone controls.

- Match Agent starter examples to project planning, backlog research and automated Loop prompts, with Chinese translations.

- Align desktop issue creation control colours, title and team breadcrumb spacing, and icon-button padding while retaining phone styles.

- Match desktop command and shortcut-help keycap typography, group-heading padding and muted labels without changing phone controls.

- Add the desktop backlog introduction, scoped issue creation and documentation action, with Chinese copy and unchanged phone empty states.

- Use the measured desktop workspace-name typography and foreground without changing the phone workspace switcher.

- Use the shared muted foreground for desktop sidebar team headings while retaining the highlighted team-menu hover state and phone styles.

- Match desktop project sidebar labels, disclosure spacing and icon-button padding to the measured panel controls without changing phone layouts.

- Align desktop issue property controls with the shared property-rail inset without changing phone layouts.

- Restore issue identifiers in desktop activity links and align issue title tracking, sub-issue controls, subscriber surfaces and the floating command strip.

- Update browser inventories for expanded desktop shortcut help and the four default My issues tabs, while checking the shared view remains available.

- Keep the desktop M M shortcut on triage's duplicate workflow so it records the relation, changes status and advances the queue.

- Check desktop triage selection and document column alignment without sampled pixel positions or private browser emulation.

- Wire desktop entity-navigation pickers and issue keyboard controls, expand shortcut help without changing phone content, and send performance reports to a real support destination.

- Keep the desktop session list free of the extra Refresh action, move additional authentication policies below workspace management, and restore the API community link and measured intro spacing without changing phones.

- Restore desktop Reviews onboarding actions and title icon, and the measured Pulse empty-state artwork; retain phone layouts and both code-host connections.

- Align shared desktop sidebar colours, header inset ownership, icon-button padding and settings table controls while preserving phone metrics.

- Size desktop document metadata intrinsically and align its author columns, restore history preview spacing and action fill, and keep advanced insert blocks searchable without expanding the default document menu.

- Align desktop issue and view navigation, filter categories, and default display-property choices while retaining phone layouts and saved selections.

- Keep automatic similarity suggestions off desktop issue pages and triage peeks, and omit empty release actions without changing phone screens.

- Finish desktop Agent skill-menu sizing, interactive loop owners, run menus and instruction disclosure, and compact loop editor controls without changing phone layouts.

- Measure phone resource-tab overflow with its complete menu controls and available toolbar space; restore the full animated-images preference description on phones.

- Align desktop inbox and team title insets, board header controls, saved-view counts and creation borders, and the team creation accessible label.

- Restore secondary desktop loop schedule, hub, table and run composer metrics, plus run-specific prompts and capability labels.

- Remove unreferenced desktop settings measurement scripts.

- Run all API CI shards in one twenty-runner wave, retain source-keyed race/coverage builds, and reuse the test fixture's full-cost password hash without changing production hashing or coverage gates.
- Release file-parser capacity before returning completed results so back-to-back reads cannot falsely report an occupied slot.
- Verify both compact and expanded document-tab navigation without assuming a font-dependent 390px fitting breakpoint.

- Remove paid-plan badges, billing settings and unsupported credit-purchase controls; keep usage tracking and instance spend limits available.

- Run desktop spacing browser checks with the repository's project context and assert declared hairlines instead of device-scale-dependent coordinates.

- Let document selection actions and Agent history ages size to their rendered text in every language.

- Separate the document label and title naturally in phone subscriber chips.

- Preserve the base branch's text padding before the phone review direction arrow.

- Align phone document metadata values using the widest translated label instead of a sampled label width.

- Preserve the phone composer's dim Labels pill while its picker is open and restore the review chat author header's top padding.

- Let phone settings rows and selects grow with their actual content, and retain language, export and onboarding controls outside the reference content.

- Size phone milestone text intrinsically and keep project update Agent writing reachable after the activity feed.

- Remove sampled phone metadata and overflow widths; let team tabs use the space their rendered labels actually need.

- Shard browser CI across four isolated runners within the twenty-job limit, preserve the required Browser E2E check and per-shard reports, avoid duplicate device scenarios and unnecessary app reloads, and wait for notification and animation readiness instead of fixed sleeps.
- Remove desktop hairline spacing compensation, restore the Agent composer grid and footer rhythm, and align document sort/icon targets and settings rows with their declared spacing.

- Let phone chat actions follow short titles while long titles truncate within the viewport.

- Use natural icon spacing in phone review and cycle controls, and let issue composer toolbars contain their controls and bottom padding.

- Align phone preference action hit areas with other settings actions and use the standard icon gap for new webhooks.

- Use consistent phone team-tab padding and toolbar gaps, and keep restore-only document history controls on a compact toolbar while history navigation can still wrap.

- Preserve the milestone list's bottom inset and the inline text baseline of the phone project activity link.

- Keep phone chat actions right-aligned for every title and prevent opening Chat options from scrolling the header sideways.

- Group phone saved-view identities around a centered avatar frame without changing desktop spacing.

- Constrain long project and milestone names inside phone issue properties instead of letting their nested rows overflow.

- Group the phone Agent header inside its page header, restore activity hit-area padding without changing row pitch, and make document layout checks wait for settled dialogs and real tab overflow.

- Keep phone review Guide after Overview and Diff, move initiative selection and row actions into the existing context menu, and remove duplicate chat-menu padding.

- Move the phone conversation's toolbar action into Chat options and keep feedback after the reference chat commands.

- Move phone issue prompt and coding-tool actions into Work on issue in the existing issue options menu, keeping the three copy icons compact.

- Match main issue lists on touch phones by leaving sub-issue selection targets usable without painting per-row checkboxes; keyboard focus still reveals them.

- Keep selected documents' Ask agent action in the phone Actions menu rather than widening the bulk toolbar.

- Let the phone document version selector fit its text and align the history header, preview border and restore action with their content insets.

- Anchor phone document metadata at the viewport edge when needed, with content-sized owner and history controls.

- Keep the phone document header's navigation, breadcrumbs and actions in their natural compact groups without changing desktop layout.

- Remove fabricated phone billing offers, invoices and balance placeholders; show the workspace's actual credits and the empty invoice state.

- Match phone API settings documentation links, OAuth application actions, card spacing and full-width key policy controls without changing desktop layouts.

- Match workspace project status category spacing and action sizes on phones without changing desktop layouts.

- Match the phone team triage header and two-line issue rows, with working navigation and list-to-detail transitions.

- Match the phone composer's assignee panel, grouped agent and team-member rows, and compact typography while preserving desktop pickers.

- Match phone Projects toolbar sidebar glyphs and use viewport-width filter and display panels without changing desktop layout.

- Match phone Views directory controls, workspace group headers, and saved-view row spacing without changing desktop layout.

- Match phone Search header spacing, tab pills and glyphs, and use the shared phone panel for search filters.

- Desktop issue row menus now include working Convert to and Move actions, and display options use the heavier list, board, sorting and select glyphs without changing phone layouts.

- Use the measured solid border and border-box sizing for phone initiative update cards.

- Refine initiative phone update-card strokes, comment controls and compact activity timestamps.

- Match initiative overview spacing, property pills, header controls and latest update cards on phones without changing desktop layout.

### Tests
- Stabilize the bounded JSON string throughput test with paired samples and a check on how cost grows when the input doubles.

### Fixed
- When the shared index is full, document lists and pickers can reserve less of the memory budget for access checks. Fields that require decoding from stored data keep the full estimate.
- Restoring an issue from trash refreshes the open issue list.
- Reopening a removed issue checks the current record and history, including after an edit finishes.
- Switching issue previews keeps the most recently typed title when earlier saves finish.
- Clicking a label during a visibility check applies the choice shown in the menu to every selected issue.
- If a title save fails after you switch issue previews, reopen the issue to download the unsaved title.
- Open cycle date editors update the earliest available date at midnight UTC and when you return to the tab.
- Due date shortcuts such as Tomorrow update at local midnight while the picker stays open.
- The cycle editor keeps your capacity, weekday and date edits during a refresh and updates untouched fields.
- The Start cycle confirmation closes if the cycle can no longer start today.
- Open cycle date filters refresh their issue counts when the page updates, including across midnight.
- Saving a title keeps a different draft saved in another tab while the request was pending.
- The issue release menu keeps the keyboard highlight on the same release as the list reorders.
- Agent conversations keep your place during title changes and follow streaming text when you are at the bottom.
- Adding an issue label keeps your chosen layout in an open project saved view.
- The project target date picker keeps your place in the month list when the saved date stays the same.
- Project progress stays visible while ordinary issue updates refresh the chart.
- An open status preview keeps the previous history until the new history arrives and clears it when permissions change.
- Saving identity provider groups sends only edited names, including team or role names you restore during a pending save. Flow tracks each saved name separately. Clearing a name removes its mapping. Changes to other groups leave your edits in place.
- Saving a team status refreshes workspace data even when a newer read supplies the status list.
- Leaving an unchanged field does not save it again. If you add only trailing spaces to a saved channel or project prompt, you still see later changes, including a cleared channel.
- Flow finishes saving edits queued when you leave a field in Settings. If you leave the page, Flow sends the queued edit before your next save in that field. The session, workspace and any selected team must still match.
- The Members page rechecks people and teams before confirming an action and explains which selections need review. It keeps valid selections when permissions change and keeps your invitation draft while you can still invite people.
- Team notification switches stay disabled until the channel name is saved and nonempty.
- Team status counts and sorting recover after a successful refresh, and older reads no longer undo a rename.
- Welcome message and Coding tools keep your typing when unrelated settings refresh. So do the team identifier, notification channel and project update prompt. You can keep typing new text while an earlier save finishes.
- Team issue statuses now share refresh requests during bursts of issue edits.
- Team issue statuses keep the loaded counts and focused links while the same team’s workflow refreshes.
- Paged saved views can show the issue count while estimates load. You can retry estimates separately.
- Paged saved views clear counts and estimates when permissions change or an issue is removed. Removing an issue schedules a refresh. Another removal restarts the wait. Other edits do not delay the scheduled check.
- On phones, Triage shows Try again when the queue fails to load and returns to the list when a linked issue is unavailable.
- Saved views hide counts while reconnecting and offer Retry if the summary still fails to load.
- Insights keeps the panel open and waits for updated data before allowing drill-down or export after reconnecting.
- After you collapse a linked customer request or its section, it stays closed when requests change or the linked request disappears and returns.
- The Release Issues tab keeps your picker open when issues are added or reordered, removes unavailable rows and lets you retry a failed refresh. It rechecks a loaded issue when it detects a move to another team.
- Review Overview keeps your reading position after you follow a comment link. Opening the link again returns to the comment.
- Editing the selected issue in Triage no longer scrolls the list back to it.
- Triage keeps your comment edits, typing position, dialogs and menus usable while the queue refreshes.
- You can retry failed Inbox subscription changes and Cycle board edits. You can edit a milestone, cycle or team again after a failed save. Team settings show why a rename failed.
- After removing the last label, Escape returns keyboard focus to the issue row or board card.
- The Release Issues tab keeps saved labels visible while the release refreshes.
- Assigned Insights shows saved labels immediately, so the next click reverses the change.
- After a label save times out, Flow checks which changes were saved and keeps newer failed edits selected for retry.
- After permissions change, Flow rechecks edited issues missing from the local workspace copy before using them. Pending label choices appear immediately. Confirmed labels can stay visible while Flow retries an outdated check or if the check cannot finish.
- Open initiative cards keep their update date visible while reconnecting and show the refreshed date when it arrives.
- Selected recipients in Share now show their current directory names.
- The Team Documents page shows the creator’s current name on documents without an explicit permissions list.
- Fixed a problem where lists could keep showing an older document title or project summary when both were edited at the same time.
- Keep SQLite OAuth credential writes reliable during concurrent session activity, and exercise metadata rollback on MySQL.
- Let the integration retry admission test reach its rollback check on loaded CI runners.
- Measure issue label SQL budgets with the same session activity at both workspace sizes.
- Give the local-store browser smoke test a dedicated CI port and include both API output streams in its failure log.
- Exercise inline metadata, visibility keys, and cold team merge parity with fixtures that PostgreSQL can store.
- Keep project and initiative timelines responsive in large workspaces by rendering the visible rows and dates. Planning pages also reuse progress totals and read issue details and activity only for the projects and favorites that need them.
- Preserve the Today chip's rounded edges on compact project timelines.
- Run the timeline performance gate against the production web build in CI.
- CI shards the large release, triage, and document differential cases separately and reuses their test fixtures.
- Seed the recurring occurrence fallback fixture in batches and rebalance the server race shards using measured CI runtimes.
- Keep the document owner button's hover padding out of phone metadata column sizing, so the editor-to-time gap stays consistent.
- Shrink phone document parent breadcrumbs and their separator together, preserving the title's natural share of the header.
- Let phone chat titles use the available header space while keeping adjacent favorite and options controls inside the viewport.
- Center the desktop Inbox welcome document within symmetric insets, and keep isolated browser checks aligned with adaptive tabs, supported workspace commands and native border rounding.
- Keep initiative selection/actions and the document-selection Agent action reachable on phones.
- Restore phone review Guide navigation and Latest, let loop names flex, and remove fake welcome-video controls and the unsupported desktop-app download link.
- Share content-sized phone member-table columns so names retain available space and row menus remain visible without hover.
- Keep project Agent writing and cycle/project insights reachable on phones, and size cycle names, milestone counts and team tab overflow from their content.
- Restore phone language, team security, project-status navigation and CSV exports; let personal settings grow with their copy instead of row-number dimensions.
- Remove the invisible duplicate composer assignee and three-label positioning; allow phone issue titles and property chips to grow without colliding with the footer.
- Restore phone issue work tools, insights, summary dimensions and display settings; remove activity offsets, position-specific board padding and fixed tab-count widths.
- Let document breadcrumbs, metadata, history actions and inline comment composers size from their content instead of reference-specific widths and offsets.
- Replace fitted Agent header and menu coordinates with normal flow; keep phone chat actions and desktop skills reachable as content grows.
- Match the phone issue actions menu's filter, border, shadow, row spacing, dividers and pull request glyph without changing desktop menus.
- Match the phone composer's status picker typography, selection highlight, and workflow glyphs without changing desktop pickers.

- Isolate the phone agent-panel seed behind an explicit development flag, link its real issue, and match the panel surface, pressed agent toggle and tool-row spacing without changing desktop layout.
- Keep the Chinese Agent label consistent across filters, settings and OAuth applications with one shared translation.
- Stop background delivery writes before checking no-op API requests, and align browser assertions with the saved control and shortcut references.
- Preserve fractional compact project-picker text metrics and avoid an unused desktop Members scrollbar gutter on Linux.
- Match phone Search empty-state illustration colour and explanatory text spacing without changing desktop layout.
- Apply compact picker text rendering to native buttons, exercise navigation shortcuts independently, and keep phone filter tests scoped to their viewport and current panels.
- Use isolated workspace fixtures and relative API routes throughout issue-list browser specs so repeated local runs do not collide with earlier test data.
- Match the phone Help panel's chip, filter, support rows and glyphs, and close the drawer when opening it without changing desktop menus.
- Match phone Teams filters, scrollable columns, team counts and expandable child rows without changing the desktop table.
- Refine phone workspace fiscal controls, initials, description wrapping, and onboarding text tones.
- Match the phone workspace members directory, search, role filter, invite control and grouped rows without changing desktop settings.
- Restore the phone workspace trigger's open pill and the keyboard-selected workspace-menu row highlight.
- Stack workspace general fields on phones, refine time and region spacing, and keep announcement settings accessible without changing desktop layout.
- Match desktop project and initiative add-view glyphs and empty initiative property labels, lower the initiative description placeholder, and verify sortable team settings rows without changing phone layouts.
- Match phone workspace-menu labels, panel sizing, both separators and the drawer inbox glyph, and clear the filter when switching to the workspace list without changing desktop menus.
- Match the desktop issue comment placeholder to the saved reference glyph color while preserving the phone placeholder token.
- Restore the phone cycles timeline, date rail, burndown chart and scope statistics without changing the desktop directory.
- Match My issues phone filter-menu glyphs, row typography and full-width group dividers without changing desktop menus.
- Restore the Open issue command picker, its O then I shortcut, and its searchable shortcut-help entry.
- Restore the desktop document comment send button and tinted avatar, dim issue comment placeholders, update expanded event labels, and use small menu chevrons and the inbox tray-delete icon without changing phone layouts.
- Restore the priority inbox control on phones and refine account notification rows, status dots, spacing and navigation glyphs without changing desktop settings.
- Skip leading punctuation in shared profile and user-avatar initials, and translate the team overview and message settings labels into Chinese.
- Restore the phone profile avatar and stacked fields, compact email action, and workspace access spacing without changing desktop settings.
- Restore visible desktop profile field borders and settings search text, use the shared Create team wording, and align remaining settings controls and section spacing without changing phone layouts.
- Align desktop project timeline axes, zoom controls, empty issue states, activity month headings, property menus and initiative tables; restore team context and empty-cycle navigation without changing phone screens.

- Restore desktop initiative detail columns, the latest saved update card and actions, browser titles, and project-count progress rings while retaining phone layouts and team controls.

- Restore desktop project milestone chips, honor ungrouped rows and display properties, align list columns and compact date controls, and correct overview property spacing without changing phone layouts.

- Desktop issue activity uses plain issue-title links, omits redundant parent history, and expands consecutive event groups. Compact project rows reclaim unused columns, comment actions and replies use the measured sizes, and date/reminder menus include end-of-week and three-hour presets without changing phone layouts.
- Phone history and display popovers paint a true half-pixel edge, chat switcher times align to the right inset and compact older weeks without changing sub-day units, and inactive display layout pills retain their ring. Desktop layouts and timestamps are unchanged.
- Desktop issue display options expose every property without fixed-height clipping, retain collapsible group controls, and use the shared sub-team filter with compact Reset and team-default actions. Group context menus collapse, select complete groups and hide them; bulk Actions show the command glyph, and new-view fields use the brighter title and full-width description. Phone sheets are unchanged.
- Phone navigation drawers retain a visible compose fill, the team header and child spacing, indented cycle labels, and a dismissible Import issues entry without changing the desktop sidebar.
- Phone initiative lists use compact touch-sized tabs and actions, full-width name and health rows, and matching navigation and health glyphs without changing desktop layouts.
- Desktop Inbox's unread-empty title and ghost action use the measured vertical placement, normal text line box and medium action weight without changing the phone empty state. Snooze inputs and date columns use the measured desktop insets.
- Desktop workspace-welcome documents use the compact Flow mark, quieter body type and a bounded video placeholder so Resources stays in view, with working Flow documentation and support links. Pulse empty states retain left-aligned content and correctly styled desktop actions. Inbox preview Copy URL actions retain the workspace route, and review links no longer silently do nothing.
- Phone document header menus use a searchable, scrollable command panel with touch-sized rows and matching action order; desktop menus are unchanged.
- Desktop Inbox row actions show the complete Delete label and a small snooze chevron. Keyboard snooze now includes the same dated options, Custom icon and editable time as the pointer menu, at the matching desktop width.
- Phone document pages retain the project breadcrumb and edited date beside touch-sized actions, align the title and writing column, and use the matching navigation glyph without changing desktop layouts.
- Phone project descriptions keep paragraphs, headings and all list levels unclipped with aligned markers; resource-add controls and the first-update card use the matching spacing, hairline and compose glyph size without changing desktop layouts.
- Phone team tabs and document actions retain visible hairline rings, the settings drawer has a thin rounded edge, and the selected issue layout pill uses its ring token correctly; desktop styling is unchanged.
- Desktop issue pages use the corrected content/properties split, owning-team control and 32px property rhythm, narrower short project menus with type-to-search, left-opening label menus, and aligned triage peek insets. Team moves are available from the desktop action menu, and relation removal loads targets omitted by paged workspace data. Phone layouts are unchanged.
- Desktop settings show account email availability, installed integration cards and discovery, team overview icons and live summaries, the settings help and plan footer, sortable team columns, label usage columns, and full-size notification and session icon tiles without changing phone settings layouts.
- Desktop shell menus use compact text line boxes and measured workspace-menu spacing; shortcut search keeps a neutral focus border and now lists the complete general/navigation set, clipboard confirmations use the raised surface and copy glyph, command search keeps matching commands ahead of entity results, and the fullscreen issue command's V shortcut now opens the expanded composer. Phone styling and shortcuts are unchanged.
- Command-menu search keeps its result group registered while queries change, avoiding a deferred sorting crash. Desktop issue tabs, the sidebar plan control, and phone hidden-board counts retain fractional font metrics on Linux. Browser fixtures select their own workspace with the supported header, phone navigation checks run as separate workflows instead of exhausting a shared deadline, and service-worker retirement checks avoid racing app registration.
- Phone Agent chat switching shows a visible history filter, calendar-week groups, taller rows and full-width hairline separators in a viewport-sized popover; desktop history menus are unchanged.
- Desktop issue lists use compact status tracks, right-aligned dates, cycle metadata pills, a single estimate/count group metric and persistent dim disclosure carets; parent progress remains visible while children are nested. Team breadcrumbs and compact filter Save/Clear controls match the desktop spacing; saved-view summaries include working Teams breakdowns, estimate totals and matching tab fills without changing phone layouts.
- Phone settings search uses the measured placeholder tone and hairline edge, the shared Agent/history footer stays hidden on settings routes, and team overview tab fills no longer brighten their rings; desktop layouts are unchanged.
- Phone issue activity centers avatar initials, dims and ends its connector at the last icon, matches the comment placeholder colour, and aligns compact timestamps; blocking events now say "marked this issue as blocking" in the shared desktop and phone history, with updated Chinese copy.
- Phone issue activity aligns subscriber controls, event links and timeline spacing, and the empty comment composer uses the matching attachment and send glyphs without changing desktop layouts.
- Phone settings navigation restores the opening section's vertical inset and muted help glyph without changing the scrolled drawer viewport or desktop layout.
- Desktop issue boards show a full hidden-column panel with persistent hide/restore controls; filtered empty lists show the number of hidden issues and a working clear action. Saved issue views open their remembered details panel by default on desktop and include unassigned issues and complete server-side breakdown counts. Enabled triage queues retain their two-pane layout and show the team glyph and compact row metrics without changing the disabled state.
- Phone navigation labels, team glyphs, floating help control and backdrop now match the drawer styling; project customer-request labels and team document headers use their intended phone font weights without changing desktop layouts.
- Desktop issue view pills no longer accumulate border-width drift; the add-view glyph and issue composer's team text, action glyphs, and undivided footer match the desktop shell styling without changing phone controls.
- Phone Pulse, Reviews and project pages retain fractional font metrics on Linux instead of shifting tabs and actions; browser menu and shell checks create their own workspaces and use the API's normalized workspace keys.
- The Inbox no longer shows notifications from an older navigation cache: the snapshot keeps inbox rows out of storage, reconciles them from the notifications API, and a cancelled or partial bootstrap stream is retried instead of leaving deleted rows on screen. The full bootstrap also omits deleted and archived notifications, and both workspace header spellings select the same workspace.
- Large MySQL workspaces list, sort, search and count issues without full-table scans: priority sorting, triage filters, saved views, cycle capacity and cycle history use matching composite indexes, plain totals use the maintained issue counters, and the activity-to-cycle index keeps the cycle graph from parsing every activity row.
- The MCP `count_issues` team fast path is no longer disabled by the injected tool base URL, so it reads the maintained team counters instead of counting the whole issue table.
- Search's date filters open their calendar inside the filter submenu instead of
  dismissing it, on desktop and phone widths.
- MCP rejects unknown cycle references, reports missing issues as caller errors, and keeps malformed JSON-RPC params distinct from recoverable tool argument errors. Internal-error logs retain diagnostic details without exposing them in responses.
- Production builds keep small math fonts as same-origin files for strict CSP; filter dialogs have accessible names, and streaming assertions wait for frame-batched rich text.
- Estimate icons now use the same filled-left triangle for every value and
  property button, with a separate broken outline for "No estimate" menu options.
- On phones, issue details wrap their properties, expose due dates and related-issue navigation, keep the copy controls visible, and use touch-sized issue action menus without repeating the desktop properties rail.
- On phones, the issue header keeps the reference app's breadcrumb and action positions, the property pills share one hairline and padding so a due date reads like the other properties, and the related-issues pill uses the relationship glyph already used by the activity stream, and the header menu plus reaction/attachment glyphs use the muted phone icon palette.
- On phones, the Reviews page has the reference app's combined 87.5px header and tab strip, Created count badges, and the centered empty-state illustration; desktop layouts are unchanged.
- Phone pill tabs (Reviews, My issues, Projects) clip their fill to the padding box, so the shared hairline ring matches the reference edge instead of lightening the fill.

### Security

- Baseline reviewed false positives in the weekly secret scan by exact historical
  fingerprint so new findings still fail the scan.
- Authorization validates the complete JSON body within the route's size limit before using its fields for permissions or OAuth attribution. Invalid or oversized bodies are refused before the handler can write.
- Upgrade `github.com/go-jose/go-jose/v4` to v4.1.6 to address panics in JSON
  and CBC-HMAC processing and denial of service when parsing RSA JWKs used by
  OIDC discovery and token verification.
- Issue relationship filters and MCP sub-issue counts now exclude archived
  children and children outside the viewer's team and permission scope.
- Upgrade `golang.org/x/net` to v0.62.0 to address HTML parser vulnerabilities;
  coding-runtime OpenPGP signing uses the maintained `github.com/ProtonMail/go-crypto`
  fork instead of the deprecated `golang.org/x/crypto/openpgp` package.

### Added

- Browser coverage in throwaway workspaces for Triage accept, decline, duplicate (3 and M M), snooze, next/previous navigation, and editor/dialog shortcut guards.
- Phone-sized app frames fill the viewport, with matching navigation targets,
  searchable workspace menus and modal property pickers; the issue composer
  uses phone-sized controls without changing desktop layouts.

- Common MCP and agent issue tools use bounded catalog projections and indexed issue point reads; team counts use maintained counters instead of scanning the full issue table.
- Agent replies now recover from empty or malformed streamed tool arguments without breaking saved chats; chat errors use translated messages with Details and Retry. Sending follows the new turn, finished steps omit running summaries, and loop drafts appear after their work header. The loop builder keeps to the requested scope and document-target guidance is clearer.

- Agent issue and cycle listing now supports an explicit `all` cycle filter, compact relationship counts and relationship-presence filters, avoiding per-issue detail fan-out; the tool harness uses a valid page location.

- The `hasSubIssues` issue-list filter now checks the indexed child parent IDs directly, so it stays current through issue mutations without a workspace-wide attribute re-index.

- Agent tool calls now share reference, localized status/priority, and relative-date normalization across chat and MCP, with actionable resolution errors; the opt-in streaming regression harness is in `scripts/agent-tool-error-harness.py`.

- Agent and loop-builder progress now uses friendly, retry-aware steps, language-matched draft copy, optimistic loop creation, and weekday-aware schedules; issue field aliases are normalized before tool validation.

- Loops verify described issue targets before writing, cache semantic checks,
  and enforce team and named-target scope on status updates. Changed
  instructions suggest a fresh output contract for per-field review while
  runs keep the person's outputs. The document picker searches indexed titles
  and content and highlights matching snippets.

- CI uses three store test shards, refreshes timing weights in a weekly pull
  request, and builds the browser-test API before the server readiness timeout.
- Security browser coverage for server-fetched X/Figma and GitHub/GitLab cards,
  service worker updates and kill switches, plus opt-in real-provider embeds.
- Block LaTeX formulas in shared issue, document and comment editors, with
  source editing, KaTeX previews, formula actions and Markdown/collaborative
  history support. Inline dollar-delimited text stays literal.
- Requests from Lark and Feishu group messages: in a group bound to a team
  whose binding takes requests (**Requests** in the binding editor, with the
  reaction, request template and priority), a member turns a message into a
  request by explicitly asking the bot (`@Flow 提需求 …`), adding the
  binding's reaction, or **Submit as request** in the
  message shortcut's form. The request is an Ask (source `feishu` or
  `lark`) with its issue in the team's triage, created as the member's
  linked Flow account with their permissions; unlinked members get the link
  card and members who cannot create issues in the team are told privately.
  One message carries one request (`chat_intake_requests`, migration 22).
  The message's thread follows the request: the confirmation card, replies
  as comments (when the binding allows updates), Flow comments, a note on
  status changes and a reply with the outcome when the request is closed.
- Chat with the Flow Agent in a direct message with the workspace's Lark or
  Feishu bot. It runs as the linked member with exactly their Flow
  permissions, rate limits, tool budget and approvals, on either agent
  runtime; each conversation is an Agent chat marked **Lark** or **飞书** on
  the Agent page. The answer streams into one card, replies continue the
  chat, held calls get an Approve / Reject card, and images and files become
  attachments. `new issue` / `新建事项`, `my issues` / `我的事项`,
  `inbox` / `收件箱` and pasted Flow links answer with cards; a reply to a
  personal notification card comments on its issue. Members linked in
  several workspaces of the tenant pick one (`switch workspace` /
  `切换工作区` changes it). Unlinked accounts get a card to link; unlinking
  stops a running reply. Secrets are hidden in what the bot sends, and
  workspaces with sensitive data protection send no content. The app needs
  the `im:message`, `im:message.p2p_msg:readonly` and `im:resource`
  permissions (see `docs/feishu-lark.md`).
- Lark and Feishu issue threads: everything a group hears about one issue
  goes into one message thread (its first card, or the member's create
  command, is the root; a deleted root starts a new thread). Flow comments
  are posted into the thread and their edits and deletions reflected there;
  a reply in the thread becomes a Flow comment written as the member's
  linked account, with their own permissions and only when the binding
  allows updating issues. Unlinked members get one card to link their
  account; imported replies are never posted back. The resource-to-thread
  mapping is stored (`chat_threads`, `chat_thread_items`).
- Lark and Feishu team bindings cover all of the team's projects, one
  project or a chosen set of projects (**Projects**, a multi-select in the
  binding editor; `projectIds` in the API). Every project must belong to the
  team and disclose no private team; deliveries and group actions stay in
  the set. Existing single-project bindings become one-project sets.
- Initiatives connect directly to a Lark or Feishu group from their
  notifications and actions menus, whether or not a team leads them. The
  initiative's owner or a workspace administrator authorizes it, with the
  team bindings' group checks, an authorization record and audit entries;
  the group gets the initiative's update cards and never a private team's
  content.
- Lark and Feishu: the **创建事项** / **Create issue** message shortcut
  creates an issue from any message. A private form card (team, title and
  description prefilled from the message with a link to its chat, assignee,
  priority) creates it as the member's linked Flow account; the issue card is
  then replied under the message. Bound groups keep their create option and
  team scope; unlinked members get a card to link their account.
- Lark and Feishu link previews: Flow issue, project, document and
  initiative links expand into a preview card for each viewer, filtered by
  their own Flow access. Private team content expands in a group only when
  the group is bound to that team; nothing expands with sensitive data
  protection on.
- Lark and Feishu issue cards (group and personal notifications) have
  **Assign to me**, status and priority controls next to **Open in Flow**.
  Clicks run as the clicking member with their permissions and the group
  binding's update option, the card is redrawn in place, and refusals arrive
  privately in Chinese or English with a stable code.
- The MCP attachment tools (`prepare_attachment_upload`,
  `create_attachment_from_upload`, `create_attachment`, `save_attachment`)
  attach files and links to a document as well as an issue: pass exactly one
  of `issue` or `document` (a document you can edit). Document files are
  recorded on the document and served to everyone who can see it; the body
  is left alone unless `insert: "append"` adds the file at the end. Every
  result includes a ready `markdown` snippet (`![title](url)` for images,
  `[title](url)` otherwise) to place with `save_document`, and
  `delete_attachment` also removes a document's attachment. On issues,
  `insert: "none"` keeps a file out of the description (the default still
  embeds it).
- `save_document` content turns a line that holds only an image
  (`![alt](url)`), a video (`::video[title](url)`) or a file card
  (`::file[title](url)`) into that block in the editor.
- `FLOW_CHAT_PLATFORM=lark|feishu` (Helm `integrations.chat.platform`) makes
  Lark or Feishu the deployment's first-class chat platform. The team home
  shows **Connect Lark group** (飞书 in Chinese for Feishu), the team's
  notifications page lists and binds its groups, project menus and the
  project details sidebar open the project's groups, project and initiative
  update settings, the sidebar and directory team menus, onboarding and the
  integration catalog point to it. The default (`slack`) is unchanged.
- Private teams can be shared with a Lark or Feishu group: the team's owner
  authorizes a binding to one internal group, choosing the notification
  types, project and whether the group may create or update issues. The
  binding adds no team membership and no Flow access for anyone; updates go
  to that group only, group actions use each member's own Flow permissions,
  and it stops once its authorizer can no longer administer the team. Team
  owners bind their own teams (public ones too) from the team's
  notifications page; only they and workspace administrators can change,
  revoke or remove a team's bindings. Every binding records who authorized
  it and when, **Revoke** keeps it listed as revoked, and binding changes are
  audited.
- Lark and Feishu groups can receive initiative updates of the initiatives
  their team leads.
- Personal Lark and Feishu notifications: a member who linked their account
  turns them on in **Personal > Notifications**, chooses the notification
  types as for email and desktop, and receives them as a direct message from
  the app's bot. Messages are sent only while the integration is healthy and
  for content the member can still open; unlinking or leaving the workspace
  stops them, and an account outside the app's availability range is shown
  as such on the notifications row.
- With `FLOW_AGENT_RUNTIME=worker`, Flow Agent chat replies run on the agent
  worker (`agent-worker`) instead of inside the API. The reply is the same
  chat message as before: saved while it is written (a reload or another tab
  shows it streaming), with its tool calls, results and change cards, and
  saved in its final form when the run ends. Tools set to always ask wait on
  the reply for approval and the run continues once every call is answered;
  questions with options end the reply as before; Stop ends the run, a
  connector question waiting in it included. The reply keeps the tool budget
  and the check that reported outcomes come from real tool results. A reply
  whose worker stopped responding restarts only if Flow recorded no possible
  write, no one requested cancellation and attempts remain.
  Canceled replies show as stopped. Interrupted replies offer Retry. The default
  (`FLOW_AGENT_RUNTIME=inprocess`) is unchanged.
- Chat replies on the agent worker no longer wait forever: a reply no worker
  takes within `FLOW_AGENT_WORKER_CLAIM_TIMEOUT` (default 2 minutes) ends with
  "No agent worker is available; try again or contact your admin" and its run
  is cancelled. Calls waiting for approval are rejected after 30 minutes and
  the reply goes on, as in-process, and the step limit
  (`FLOW_AGENT_MAX_TOOL_TURNS`) counts the whole reply, also after approvals.
- Chats with sent files run on the agent worker too
  (`FLOW_AGENT_RUNTIME=worker`): images reach the model as image inputs
  (read from storage when the run starts, with the same size and type checks),
  other files as the note the model opens them by, and `read_file` /
  `transcribe_media` work on the conversation's own files as in-process. The
  worker also starts with the tool groups of the chat's surface (an issue,
  project or document chat), as in-process.
- Loop builder conversations run on the agent worker too
  (`FLOW_AGENT_RUNTIME=worker`): the draft and its files reach the model, the
  chip questions show on the reply and wait for the answer (Stop cancels
  them), the words before a question stay in the reply, and `save_loop` rows
  read "Updated workflow definition draft" or "Created automation" as before.
- Flow Agent mentions in comment threads and issues delegated to Flow Agent
  run on the agent worker (`FLOW_AGENT_RUNTIME=worker`). A delegated issue
  that asks for code changes still enters Coding (in the environment its
  repository names) or reports the blocker, as in-process. The thread shows
  the same activities as
  before (the first look at the issue at once, each tool call, the streamed
  text and the answer); questions with options and calls waiting for approval
  end the run and the answer continues it, with the same tool and step
  budgets, connector budget and checks of what the answer reports. A run no
  worker takes within `FLOW_AGENT_WORKER_CLAIM_TIMEOUT` ends the session with
  "No agent worker is available".
- Loop runs execute on the agent worker too (`FLOW_AGENT_RUNTIME=worker`).
  The run page is unchanged: steps, tool calls, the output contract and its
  refusals, document writes, `finish_run` reports and the acceptance check are
  recorded as before, every tool call goes through the same scope and
  contract checks, and the turn, tool-call and time budgets, Cancel and the
  per-workspace limit apply across API servers. Replies on a run's page still
  run in the API.
- Flow Agent on the agent worker uses the web as in-process: chats and
  comment threads get `fetch_url`, and `web_search` when a search provider is
  configured, while the workspace allows web access (turning it off takes
  effect mid-run); without a search provider the worker uses the model
  provider's hosted search on OpenAI Responses and Anthropic Messages
  (`FLOW_AGENT_NATIVE_WEB_SEARCH`), shown as a web search step, and drops it
  when the provider refuses it.
- The workspace Invite dialog (Settings → Administration → Members → Invite)
  has an **Add to team** field for every role. Pick one or more teams (a
  searchable multi-select; optional for Members and Admins, required for
  Guests) and the invitee joins them when they accept. The invitation API
  refuses teams the inviter could not add people to directly (a private team
  they are not on, or one whose member management is closed to them) with 403;
  workspace admins may use any team.
- Security response headers on every response (pages, static files, API,
  health, errors, redirects, downloads, streams): `X-Content-Type-Options`,
  `Referrer-Policy`, a `Permissions-Policy` that keeps only what the web app
  uses, `frame-ancestors` with `X-Frame-Options`, HSTS when HTTPS is
  confirmed (TLS, or `X-Forwarded-Proto` from a proxy trusted with
  `FLOW_TRUST_PROXY_HEADERS`), and a Content Security Policy that starts in
  report-only mode (`FLOW_SECURITY_CSP=enforce` to block). Each part has its
  own `FLOW_SECURITY_*` setting and `FLOW_SECURITY_HEADERS_SKIP` leaves
  headers to a gateway; Helm `securityHeaders` and `trustProxyHeaders`. See
  [Security response headers](docs/configuration.md#security-response-headers).
- Agent sessions can be archived as a whole: **Archive session…** in a
  session's "…" menu (and `POST /api/agent-tasks/{id}/archive`) hides the
  session and all of its messages, people's replies included, from the
  activity for everyone, live and after a reload. A running session is stopped
  first and late activity cannot bring it back; its log, audit entry, reports,
  attachments, pull requests and linked issues are kept. Only the person who
  started it or a workspace admin can archive it, and archiving twice changes
  nothing. MCP adds `list_agent_sessions`, `get_agent_session` and
  `archive_agent_session`. See [Application agents](docs/application-agents.md#archive-a-session).
- SCIM provisioning: ETags (`If-Match`/`If-None-Match`), `sortBy`/`sortOrder`,
  `POST /Bulk`, `POST /Users/.search` and `/Groups/.search`, the enterprise
  User extension and profile attributes, audit log entries for every
  provisioning change, a "When a user is deprovisioned" setting (suspend or
  remove from the workspace), team group mapping on the identity provider
  page, and "Managed by SCIM" members whose role, name, email and status
  change only in the identity provider.
- Settings › Account › Connected accounts: Google Calendar (members show as
  out of office from their calendar's out-of-office events) and Notion (link
  previews of issues and projects) connections, configured with
  `FLOW_GOOGLE_OAUTH_CLIENT_ID` / `_SECRET` and `FLOW_NOTION_CONNECTION_URL`.
- `POST /api/workspace/documents/{id}/revisions/import` (workspace admins):
  adds a preserved earlier body of a document to its version history without
  changing the document. See [Operations](docs/operations.md#re-adding-a-lost-document-version).
- Coding sessions: Pi as a fourth agent (harness `pi`, pinned 1.4.0 in the
  sandbox image), using the OpenAI-compatible upstream with its own model list
  `FLOW_CODING_MODELS_PI` (Helm `coding.llm.models.pi`, empty by default) and
  `contextWindow` from `FLOW_CODING_MODEL_INFO`.
- Loop outputs say where comments, status updates and issues go: the
  triggering item, issues matching a description, a named project or
  initiative, a team. A run's writes elsewhere are refused with a tool error,
  and only writes on target count as the loop's output. Title templates of
  new documents and issues may hold placeholders the run fills (`{topic}`,
  declared with what fills it) next to `{date}`, `{week}`, `{month}`,
  `{year}`, `{team}` and `{project}`; the run passes them as `titleFields`
  and a title that does not fit the template is refused. An existing
  document the instructions do not name ("the team doc") must be chosen in
  "What this loop will produce" (or created there); until then runs may read
  but write to no existing document and need review with
  `failureReason: needs_target`. The editor's document picker searches the
  workspace's documents on the server.

### Changed

- Agent chat streams batch answer tokens to animation frames, preserve a reader's
  manual scroll position, show a quiet shimmering thinking row without a spinner,
  and persist generated titles off the reply's critical path.

- Nested issue counts use existing indexes for project, creator, cycle and
  customer groups, and project, subscriber and sparse-attribute filters.
  Search matches are read once; substring filters scan their team scope once.

- PostgreSQL change-log numbering assigns a committed batch, advances its
  cursor and retires the queue in one statement after acquiring the numbering
  lock. Multi-event writers also enqueue their events in bounded batches.

- An issue created with the Lark or Feishu message shortcut in a bound group
  keeps the source message as its thread root, so the creation reply and
  later notifications continue that thread (and *issue created* posts no
  separate card). In direct messages, a pasted Flow link gets no bot preview
  card once the platform previews links for the app, and an Agent chat held
  in a direct message is marked read for the member, so it no longer shows
  as unread on the Agent page.
- `prepare_attachment_upload` returns the file's stable URL as `assetUrl`
  (`…/uploads/asset_…`) and its path as `url`, next to the one-time
  `uploadUrl` for the `PUT`. Before, `assetUrl` repeated the upload URL.
  `create_attachment_from_upload` accepts either value, so clients that pass
  the old `assetUrl` keep working; clients that sent the `PUT` to `assetUrl`
  must use `uploadUrl`.
- Record ids Flow generates have the shape
  `<prefix><19 digits>_<10 characters>` (a zero-padded creation time in
  nanoseconds and a random part) instead of `<prefix><digits>`, so ids made
  at the same instant on several servers no longer collide. Ids of one kind
  still sort by creation time; existing ids keep their shape. Integrations
  that match ids against a pattern such as `prefix_\d+$` must treat them as
  opaque strings; see [Record ids](docs/api.md#record-ids). The
  webhook-disabled notification, a document's baseline version and a reset
  custom email intake address no longer reuse a value built from the clock
  second or the document's save time.
- On a Lark or Feishu deployment (`FLOW_CHAT_PLATFORM`), the remaining
  chat platform copy names it instead of Slack (飞书 in Chinese for
  Feishu): the read-only notice of a team's notifications, the initiative
  updates description, settings search and the legacy integrations list.
  The custom view menu's Slack-only notifications item shows on Slack
  deployments only.
- Lark and Feishu tenant authorization is automatic. The tenant administrator
  approves it on the chat platform by approving and publishing the app
  version in the admin console; once the App ID and App Secret obtain a
  tenant token and the bot's info is readable, Flow marks the tenant
  authorized (recording when, the tenant key and the administrator who
  configured the connection). Nobody signs in for it in Flow and there is no
  tenant authorizer to designate, and the app no longer needs the contact
  scopes. Flow re-checks on **Test connection**,
  periodically and after a refused token; until the app is approved the
  integration page says so (`chat_tenant_not_approved`). Linking a personal
  account needs only a healthy connection and never authorizes the tenant;
  a member outside the app's availability range is told so
  (`chat_app_unavailable_to_user`). The integration page shows the tenant,
  the workspace integration permission and the team binding permission
  separately, and refusals name the missing one (`permissionDomain`:
  `tenant`, `workspace` or `team`). Existing connections become
  automatically authorized on their next successful check. Groups the bot is
  not in, external groups and groups of another tenant are refused with
  their own messages.
- Lark and Feishu connections record the tenant at once: every connection
  check (saving, **Test connection** and the periodic check) reads the
  tenant's information with the app's tenant token, and the integration
  page shows the tenant's name and key. This needs the app permission
  获取企业信息 (`tenant:tenant:readonly`), granted with the app version.
  Without it the connection stays authorized, the page asks to grant it
  and publish a new version (`chat_tenant_info_permission_missing`), and
  only then is the key taken from the bot's internal groups or the first
  linked account, marked as first seen. A recorded key is never replaced:
  when the platform names another tenant, the connection shows a tenant
  mismatch with both keys (`chat_tenant_mismatch`) and stops until it is
  reconnected. Existing connections get the key and name on their next
  check.

### Fixed

- Check real-scale issue padding and logical tab/composer spacing in browser tests, and keep the workspace menu assertions aligned with its supported commands.
- Keep native phone settings selectors and key policy controls aligned with their reference layouts, and assert selected options and CSV downloads through their real controls.
- Preserve the measured phone settings rows, compact toolbars, Agent conversation actions and document metadata sheet after layout cleanup; keep off-screen tab measurements out of browser control assertions.
- Preserve fractional Projects tab text metrics on Linux, and check label editing and compact composer states against their saved-reference styling.
- Keep the phone Inbox header inside its page stacking context so it cannot intercept workspace drawer controls, and verify label-picker content independently of rounded hairlines.
- Align phone composer label rows with the search field at the measured viewport-relative width.
- Keep the saved-view browser scenarios on the shared fixture binding after concurrent test additions.
- Translate the phone integrations list's remaining-item count into Chinese.
- Keep the team issue header favorite button at its saved-reference position and wait for visible triage rows before checking their geometry.
- Wait for the inbox navigation snapshot's idle persistence before asserting its stored contents in browser tests, while keeping server-row and stale-ID checks strict.
- MCP issue saves retain inherited team workflows; issue counts use the team
  counter only for team and archive arguments, leaving all other filters on
  the general query path.

- Sidebar Try items use the shared navigation row styling through context-menu
  wrappers, keeping icons, labels and hover dismiss controls aligned in both themes.
- Close former-member mention gaps in state-only collaborative edits, posts
  and meetings. Decode Yjs server-side before accepting new mentions; imported
  chat replies keep former-member mention labels as plain text. Persist member
  suspension, removal and resumption domain events for the change log and User
  webhooks, audit member actions, and include status payloads in development
  realtime notices as well as authenticated ones.
- Starting a cycle today no longer generates an extra upcoming cycle, even
  after refreshing. Automatic maintenance replenishes the configured upcoming
  count at scheduled cycle boundaries; cycle settings still apply their count.
- Lark and Feishu DM agent replies survive API server loss: leased reply jobs
  let another server finish delivery, resume an existing worker reply, or mark
  an in-process reply interrupted with **Retry** / **重试**. Thread leases
  prevent two servers from answering the same conversation at once; retries
  and card delivery are deduplicated across takeovers.
- Worker agent runtime now handles loop-run replies and continuations, streams
  loop output, and applies the loop diagnostic, recovery and conversation budgets.
  Chat retries empty and text-approval replies; saved approval decisions without
  a harness state also execute on the worker. Web prompts use the worker's protocol.

- Issue PATCH accepts a stale `expectedVersion` when its fields have not
  changed since that version, including parent edits after a child auto-closes
  it. Same-field edits and versions without sufficient history still return
  409; responses return the new issue version.
- Concurrent metadata writes apply additive counter increments, membership
  changes and id-based appends as operations. Writers immediately discard a
  peer-deleted record instead of retaining it in their installed snapshot;
  team writer bases deep-copy nested slices and maps.
- Lark and Feishu group intake now requires an explicit request phrase,
  configured reaction, or shortcut by default; **Treat every mention as a
  request** is an opt-in binding setting (also off for existing bindings).
  Other mentions get private group help. Shortcut issue/request choices are
  exclusive per message and the form shows the result. Ask rejections reply
  in the request's thread with the optional reason, and reopening is noted.
  Group issue cards no longer duplicate status/assignment forms, and
  initiative cards include the specific update's text within existing
  sensitive-data and private-team restrictions.
- Issue assignee menus sort the remaining team members by display name in the active language
  (pinyin for Chinese), keeping the viewer and current assignee in the numbered section only.
- Invite dialogs use the existing light error color and retain focus and invalid field borders
  in light mode; surfaces, controls and placeholders continue to use their light theme tokens.
- Shared issue and metadata caches retire their revisions inside comment,
  relation, release and credential-usage writes, including writes that change
  no issue record. Two-server commit barriers also cover metadata migrations.

- Every other stored `PATCH` and `PUT` now also writes nothing when it only
  repeats the current values (no `version` or `updatedAt` change, event,
  realtime update, webhook or notification): releases, release pipelines and
  notes, templates, webhooks, OAuth applications and their manifests, API
  keys, integrations and GitLab connections, settings (workspace, account,
  team, cycle, SLA, notifications, coding agents), favorites, subscriptions and
  thread subscriptions, permissions, members, project and initiative updates,
  resources and relations, dashboards, posts, meetings, customer requests and
  upserts, notifications, link attachments, git automations, target branches,
  reviews and deploy previews among them. Favoriting a favorite, archiving an
  archived release or post and publishing a published release note keep the
  original date. `PATCH /api/issues/{id}` now honours `expectedVersion` when
  it is sent (409 on conflicting fields), as `/api/issue-records/{id}` does; a
  patch without it still applies its fields to the current issue. Uploads,
  connecting integrations, reinstalling applications and similar actions still
  always run; see [Updates that change nothing](docs/api.md#updates-that-change-nothing).
- With several API servers, metadata writes no longer silently undo each
  other. Comments, reactions and edits on one project or initiative update
  made on two servers are all kept (updates merge one by one, reactions key
  by key), as is an import job's progress written while another server edits
  the job. Nested settings merge key by key, so two servers turning on
  different notification switches of a team keep both. Team writers (rename,
  settings, deletion) and user settings apply only their change onto the
  stored team, label, cycle or settings record. When both servers changed the
  same value, every writer reruns on the stored record (with a short,
  jittered backoff) and answers 409 if it keeps conflicting, instead of
  keeping its own value; startup migrations and the progress backfill rerun
  until they succeed. Issue updates rerun the same way. A full workspace
  mutation computes project progress inside its transaction from the issues
  as committed, so an issue created on another server meanwhile is counted.
  Two servers filling the shared metadata cache at once no longer leave a
  partial copy, and Undo or Restore of an agent reply's changes runs once
  across servers.
- On MySQL, a long issue title (more than about 128 characters of CJK text,
  or a long English title) no longer fails the full-text search with Error
  191 "Too many words in a FTS phrase", which left triage suggestions,
  similar-issue lookups and search empty for that issue. A long query is
  searched as at most 16 required pieces of at most 64 characters each.
- 4xx responses, MCP tool errors and collaboration socket errors no longer
  carry raw database or object-storage text. Store errors keep their driver
  type through every wrap, object-storage (S3 and local file) errors are
  treated like database errors (a logged 500 with the request id), and a 4xx
  whose message still reads like driver or storage text answers "The request
  could not be completed (request id …)." with the original logged.
- Issue icons (191) and staged upload media types (255) and filenames (512)
  are limited in characters, as the tool schemas' `maxLength` and the
  database columns count them; a non-ASCII value at the limit used to be
  refused because the server counted bytes.
- People removed from or suspended in the workspace can no longer be made an
  assignee, delegate, subscriber, project lead or member, initiative owner,
  triage owner or template assignee: such a write is refused with 400 "This
  person is no longer a member of the workspace" (removed people used to get a
  403 that read like a permission problem, suspended people were accepted).
  References a record already has stay readable, and a write that keeps them
  goes through (keeping a removed project member used to fail with 403).
  Former members get no new notifications, triage rotations skip them, and
  pickers no longer offer suspended members. See
  [People who left the workspace](docs/api.md#people-who-left-the-workspace).
- A new mention of someone removed from or suspended in the workspace is
  refused with 400 "This person is no longer a member of the workspace and
  can't be mentioned" (it used to be saved silently and notify nobody); their
  existing mentions stay and edits that keep them save. The "@" menu leaves
  them out, and Markdown written through MCP keeps their name as text.
  Suspending, removing or resuming a member, in settings or through SCIM, now
  sends a realtime `workspace_member.*` event: other open sessions mark the
  person inactive (or active again) at once instead of offering them in
  pickers until a reload.
- With several API servers, an issue write no longer undoes a workspace
  change another server made at the same time. Creating, editing or deleting
  an issue (and commenting, attaching, or adding it to a release) writes
  the project, document, release, subscription and triage records it touches
  from the server's in-memory copy, which can be behind: a project renamed
  on another server got its old name back, the progress another server's new
  issue added to a project was lost, a release lost an issue added elsewhere,
  a removed subscription came back while a new one was deleted, and two
  round-robin triage assignments went to the same person. Each changed
  record is now locked and only the fields the write changed are applied to
  it as stored (lists of ids and entries are merged), project progress is
  computed from the stored history, and a write whose field another server
  changed too runs again on the fresh record. Writes on other servers also
  stop reading a stale copy of the workspace from the shared cache after an
  issue write changed it.
- A REST update that only repeats a resource's current values writes nothing:
  it returns 200 with the resource as it is, keeps its `version` and
  `updatedAt`, and records no history entry, event, realtime update, webhook
  or notification (documents, comments, projects, milestones, initiatives,
  labels, label groups, teams, workflow statuses, cycles, views, customers and
  document drafts; issues already did). A stale `expectedVersion` is still a
  409 when the values match. Archiving an archived document or project, or
  retiring a retired team, keeps its original date, and sending a workflow
  status's current type no longer fails when it is the only status of that
  type. See [Updates that change nothing](docs/api.md#updates-that-change-nothing).
- A server error (HTTP 500) no longer shows database or driver text: the body
  is `Internal server error` with the request id, and the error is logged with
  that id. MCP clients and agents get "The change could not be saved because
  of an internal server error (request id …)" instead of the database error.
  SCIM and OAuth errors carry the request id in their own formats.
- Over-long values are refused with a 400 that names the field and limit
  instead of failing with a 500 on MySQL and Postgres: issue titles over 2,048
  characters (REST, MCP `save_issue`, batch updates, templates, recurring
  issues, migrations; a CSV row is reported and skipped), SCIM `userName`,
  `externalId`, names and group `displayName`/`externalId` over 320 characters
  (SCIM `invalidValue`), MCP upload `title`/`subtitle` over 512 characters,
  account and member names over 320, emails over 254, avatar URLs over 2,048,
  team keys over 32, customer tier and owner over 191 and CSV source ids over
  160 bytes. Lengths count characters, not bytes. Long search queries are kept
  in search history cut to 300 characters. Webhook response bodies, agent run
  errors and chat job errors are cut on a character boundary and stored as
  valid UTF-8, so a receiver's binary or truncated response no longer fails
  the delivery on strict MySQL.
- On MySQL and PostgreSQL, generating or refreshing Triage Intelligence
  suggestions no longer fails with HTTP 500 (`Data too long for column
  'field'`) when a suggested label, assignee, project or team has an id of
  more than a few characters, and the suggestions are saved. Schema migration
  17 widens `issue_attribute_records.field` from `VARCHAR(32)` to
  `VARCHAR(191)` and keeps its rows; on MySQL it rebuilds that table and
  writes to it wait until the rebuild finishes, see
  [Wider issue attribute fields](docs/operations.md#wider-issue-attribute-fields-mysql-postgresql).
  Longer fields are stored as a prefix plus digest, so no id length can fail
  the write.
- On PostgreSQL, text containing a NUL character (U+0000) no longer fails
  with HTTP 500 (`invalid byte sequence for encoding "UTF8": 0x00`). NUL is
  removed from JSON request bodies (REST, MCP, SCIM), Flow tool arguments
  (MCP clients and the built-in agent), query strings and CSV/JSON import
  cells on every database, so issue titles, descriptions, comments, names,
  keys, documents and searches are saved without it. The store also drops it
  from any other text before PostgreSQL sees it, and keeps it out of the
  stored issue, comment and workspace JSON, where one `\u0000` used to make
  later queries that read descriptions or notifications fail.
- The MCP tool schemas advertise the server's text limits as `maxLength`
  (`save_issue` title 2,048, `save_template` name and title 2,048,
  `prepare_attachment_upload` title and subtitle 512 and `contentType` 255,
  `save_attachment` title and subtitle 255, `save_team` key 32), so MCP
  clients and the built-in agent see them, and an over-long value is refused
  by the schema check with an error naming the field before anything runs.
- On MySQL, editing a document larger than about 64 KiB no longer fails with
  HTTP 500 (`Data too long for column 'previous_values'`) and no longer
  discards the edit. This affected workspaces with an enabled webhook, an
  event-triggered loop or a connected Feishu/Lark app, through the web app,
  the API, `save_document` and application tokens. Schema migration 16
  widens `domain_events.previous_values` and `auth_identities.claims_json` to
  `LONGTEXT` and `code_host_accounts.scopes` to `MEDIUMTEXT`, and keeps their
  rows. On MySQL it rebuilds those tables, and writes to them wait until the
  rebuild finishes. Plan for this on a large `domain_events` table, see
  [Large event and identity values](docs/operations.md#large-event-and-identity-values-mysql).
  A document edit's stored event no longer repeats the body of every version
  of the document. Those bodies are stored once, with the document's other
  versions, and webhooks and `GET` event reads still return the full previous
  values. Each stored row now grows with the document instead of its history.
- `GET /api/health` answers anonymous probes with `503` during startup and
  `503` with `"degraded"` if the coordinator fails. When ready, it returns
  `200` with `{"status":"ok"}`. The build version, commit and Redis mode moved
  to the startup log, and a coordinator outage is logged once when it starts
  and once when it ends.

- The floating agent chat, the entity agent panel and the loop chat follow a
  reply that runs on the server like the Agent page does: after a reload, in
  another tab or when the reply was asked from another surface they show its
  text so far, live approval and connector question cards and Stop, and an
  answer given in one surface shows in the others at once. An approval is
  answered only once, and Stop ends the reply on the server from every
  surface, including a reply waiting on a connector question (which is
  cancelled instead of waiting until it times out).
- After an upgrade, open pages can still load scripts and styles from an
  earlier version when those assets are available. This release requires
  downtime for upgrades and rollbacks. A replica looks for a missing hashed
  `/assets/` file in earlier releases its image carries (`/app/web-previous`,
  Dockerfile `PREVIOUS_RELEASE_IMAGE`), on the other replicas (`FLOW_ASSET_PEERS`, Helm
  headless `<release>-peers` Service, on by default), in an optional shared
  directory every release publishes to (`FLOW_ASSET_SHARED_PATH`, Helm
  `assets.shared`), or at published origins (`FLOW_ASSET_FALLBACK_URL`, Helm
  `assets.fallbackUrls`). A file found nowhere is a 404 with
  `Cache-Control: no-store`, never the app's HTML. As a last resort the page
  reloads once when an entry file fails before the app starts. See
  [Rolling updates and web assets](docs/operations.md#rolling-updates-and-web-assets).
- Every route under an issue (`/api/issues/{id}/…` and
  `/api/issue-records/{id}/…`: comments, reactions, relations, attachments,
  links, permissions, subscriptions, history, sharing…) accepts the issue's
  identifier, and an identifier it had before it moved to another team, not
  only its internal id. Pull and merge requests (branch, title, description,
  magic words) and release references from commits link a moved issue by its
  old identifier too, and `ENG-1` no longer matches `ENG-12`. Subscribers who
  cannot see the team an issue moved to are not notified of the move.
- Collaboration: an issue permission change is in force when its request
  returns (a downgraded member's next edit is refused, an upgraded one's is
  applied) and on other servers as soon as the change reaches them.
  Re-parenting an issue (PATCH `parentId` or a sub-issue relation) re-checks
  the open descriptions it affects at once, since sub-issues inherit their
  parents' grants. Issue updates no longer leave other servers reading the
  previous record from the shared cache.
- Data loss with several API replicas: archiving an agent session (and other
  audit entries recorded after a change: connector and MCP tool calls, code
  host accounts, personal connections, coding environments, OAuth credentials,
  SCIM) rewrote every issue and comment record, deleting issues another
  replica created at the same moment. These writes now add only the audit
  entry. Writes that still replace whole collections keep issues, comments and
  activity that another replica committed meanwhile, and run again on fresh
  data when they changed the same record (`409` after three tries).
- Security: `X-Forwarded-Proto` and `X-Forwarded-Host` were believed from any
  client when Flow built links (OAuth and MCP metadata, SCIM locations, signed
  file URLs) and chose `Secure` for cookies, and rate limits trusted the
  client-supplied first `X-Forwarded-For` entry. Forwarding headers are now
  read only with `FLOW_TRUST_PROXY_HEADERS=true`, and only from the proxies in
  the new `FLOW_TRUSTED_PROXIES` (IPs or CIDR ranges; Helm `trustedProxies`)
  when it is set; the client address is the right-most entry that is not a
  trusted proxy. Without trust Flow uses TLS, the `Host` header and the peer
  address, and the scheme of `FLOW_APP_URL` for requests to its host, so links
  and cookies stay `https` behind a TLS ingress. See
  [HTTPS detection and trusted proxies](docs/configuration.md#https-detection-and-trusted-proxies).
- Security: documents attached to a private team's issue or project before
  inherited document scope existed stayed readable across the workspace until
  they were attached or detached again. A one-time startup migration records
  the inherited teams of every such document (including deleted ones), without
  changing grants, the document's own teams, its version or update time. See
  [Inherited document scope](docs/operations.md#inherited-document-scope).
- A panic in a request handler is now logged once (`http handler panic`, with
  the request id, method, path and stack; no headers, query strings or
  bodies) and answered with a JSON 500 in the standard error envelope that
  carries the request id and the security headers. A response that already
  started, such as an event stream, is aborted instead, and WebSocket
  connections are left to their handler.
- Flow Agent: asking it to create a team of 40 people no longer runs out of
  steps. `save_team` adds everyone it finds in one call and lists the rest
  (not in the workspace, or a name several members share, with candidates)
  instead of failing on the first. It does not send workspace invitations:
  for people who are not members its result carries `inviteHint`, which the
  reply passes on (Settings → Administration → Members → Invite, the emails
  to paste, the team to select, Send invites); `get_user` takes `queries` to
  look up many people at once;
  `list_users` honours `orderBy: createdAt`; and team requests get `save_team`
  without a `load_tools` step. A chat reply or agent thread run may now take
  `FLOW_AGENT_MAX_TOOL_TURNS` turns (default 40, was 8) and
  `FLOW_AGENT_MAX_TOOL_CALLS` tool calls (default 150); an identical call that
  already failed is not run again, and a reply that reaches its budget ends
  with what it did and what is left, with "Continue" to pick up, instead of
  "The agent used too many steps".
- Security: a member who may only view or comment on an issue (a viewer or
  commenter permission or share, a guest's read-only share, a workspace member
  outside a public team, or a read-only API key) could change its description
  through the realtime collaboration socket, which stored and relayed the
  edits although saving the description is refused to them. The socket now
  applies the same rule as saving the description (editor or owner access and
  a credential allowed to write issues): read-only members join read-only,
  still see others' edits and cursors live, and their edits are refused
  (`document.readonly`) without being stored or relayed. Raising or lowering a
  member's issue or document permission, role, team membership or a parent
  issue's permission reaches open editors on every server (`document.access`):
  the editor turns read-only, keeping unsaved changes downloadable, or
  editable again without a reload. Read-only API keys can no longer edit
  standalone documents on the socket either.
- Moving an issue to another team (`PATCH /api/issues/{id}` with `teamId`, the
  SDK, MCP `save_issue` with `team`, the team picker) returned success but left
  the issue in its team and published no event. The move now gives the issue
  the target team's key and a new number (`previousIdentifiers` keeps the old
  ones, which still open, read and update it), the target team's status of the
  same name and type, takes it out of its cycle, maps team labels by name, and
  records the move in the history and the `issue.updated` event, which also
  closes the description for members who cannot see the new team. Batch updates
  and accepted team suggestions move issues the same way. Moving needs access to
  the target team (guests cannot move issues), and update requests with fields
  the endpoint does not support are rejected with 400 instead of ignored.
- Several API servers starting at the same moment on one PostgreSQL or MySQL
  database no longer crash with errors such as `tuple concurrently updated`
  or a duplicate `schema_migrations` key. They take turns through a database
  lock (a PostgreSQL advisory lock, MySQL `GET_LOCK`, or a lock file next to a
  SQLite database), and a server that waited skips the work already done.
  `FLOW_DATABASE_MIGRATION_LOCK_TIMEOUT` (default `10m`) bounds the wait. With
  several replicas, scheduled workflow runs and retries run once instead of on
  each replica, and storage maintenance runs on one replica.
- Agent chat: a reply still running when the page is reloaded, or when the
  chat is open in another tab, shows its progress (text so far, tool calls,
  and approval and connector question cards you can answer) instead of only
  "Thinking…" until it ends; answering in one tab updates the others. The
  in-progress reply is saved with the chat (message `status: "streaming"`). A
  server restart interrupts in-process replies and offers Retry. With Redis
  coordination, an answer or Stop that reaches another API server is
  forwarded to the server running the reply.
- Issue descriptions open for collaborative editing follow access changes: a
  member removed from the issue's team, losing a private team or a shared
  issue, suspended or removed from the workspace, or whose session was signed
  out or revoked leaves the description at once on every API server (with
  Redis coordination), stops receiving its edits and can no longer send any.
  The editor turns read-only, says the member no longer has access, keeps
  unsaved changes downloadable and reloads the issue. Standalone documents
  now follow permission changes made on another server too.
- With several API servers, a request right after a change on another server
  no longer sees the old state: accepting an invitation to a workspace created
  a moment ago, using a new team, API key or member, or a just-granted role
  returned 403 or 404 until the server applied the peer's change (about 1.5
  seconds). Each change now bumps a per-workspace version in Redis, and a
  server that is behind (or does not have the workspace yet) reloads it from
  the database before authorizing the request.
- Coding session pushes (`coding_session.*` on `/api/realtime/events`) reach
  only the people who may open the session; before, every workspace member's
  stream carried each session's issue, phase and state, including another
  member's private chat session.
- The workspace event stream recovers from a connection that died silently
  (for example behind a proxy that kept it open after the API restarted): the
  server's keepalive is now a `keepalive` event the web app watches, and a
  stream quiet for 45 seconds reconnects from its cursor. After a resync, open
  coding session views and agent task threads reload too, instead of waiting
  for their next push.
- Resuming the workspace event stream replays the whole 256-event window; a
  client that missed more than 64 events used to get a resync (a full reload)
  instead.
- A reconnected event stream that went quiet before its first keepalive (the
  API went away again behind a proxy that kept the connection) is reconnected
  too; it used to stay dead until the page was reloaded.
- With several API replicas (Redis coordination): subscribers receive changes
  in `seq` order, so a change made on another replica no longer arrives after
  a newer one and leaves the older value on screen; a stream resumed on another
  replica resyncs instead of replaying a different order (skipping or repeating
  events); events published while a replica's Redis subscription was
  reconnecting no longer vanish (subscribers resync); and a burst of changes
  from another replica shares one workspace reload, so it reaches subscribers
  in tens of milliseconds instead of building a backlog of half a second.
- The sandbox runner reads agent output lines on LF only, so a JSON record
  holding U+2028 or U+2029 is no longer split and dropped.
- Coding sessions with the docker provider start on Docker Desktop and other
  daemons that use the containerd image store: the sandbox token is written
  through a short-lived helper container, because the archive API refuses
  copies into the read-only sandbox container ("container rootfs is marked
  read-only").
- Starting a coding session from an issue answers with the reason (for
  example `agentUnavailable` when the built-in Flow agent is off, or an
  invalid model) instead of an internal error.
- A new coding-session branch no longer tracks the base branch, and a bare
  `git push` by the agent publishes it under its own name; a summary line that
  ends with a colon no longer leaves the colon in the commit subject and pull
  request title.
- The first edit of a document that had a body but no version history (created
  with content through the API, MCP or a template, or written by an earlier
  release) no longer loses the body it replaced: the pre-edit state is kept as
  the oldest version, and the version history lists it.

### Removed

- `POST /api/cycles/{id}/complete` and starting a cycle while another cycle is
  current. Move a cycle's end date instead; scheduled maintenance completes it
  after its last day. Starting today is limited to the next upcoming cycle
  while the team has no current cycle.
- Unused entity activity shell and split-view agent slot, including their styles and tests.
- Coding sandboxes no longer set the older duplicate sandbox and snapshot
  variables. Setup and prepare scripts detect the sandbox with
  `FLOW_SANDBOX=1` and a snapshot build with `FLOW_SNAPSHOT=1`.

### Tests

- Stabilize the near-limit integration retry CPU guard with paired samples on shared CI runners.

## [0.1.0] - 2026-10-17

The release series has been reset to v0.1.0 using the current main branch.
Earlier release tags and GitHub Releases have been removed. The development
history below is retained for reference.

### Added

- Agent image, video and file attachments, on-demand document reading and
  media transcription, rich clipboard paste, chat renaming and delete with Undo.
- Lean bootstrap responses, resumable realtime change cursors, parallel route
  loading, smoother issue lists, and static asset caching.
- Pulse initiative updates, unread indicators and comment attachments.
- Updated sidebar menus and settings pages, including Billing and Usage & limits.

### Fixed

- Missing static assets return 404 and stale chunks trigger a guarded reload.
- Plain-text Markdown snippets preserve bare angle brackets.
- API inventory and SDK generated contracts match the server routes and types.
- PostgreSQL issue-list migration compatibility and asynchronous test races.

### Security

- Restricted authentication redirects, sanitized pasted HTML, removed browser
  persistence of API key secrets, and hardened public outbound requests.
- Correct JSON escaping, Unicode conversion bounds and SDK placeholder parsing.

## Archived 0.3.0 - 2026-10-14

### Added

- Flow Agent on every surface: side panel, floating chat
  in documents (quote chips, "Use document as context", chat history), agent
  conversations in project and document comment threads, delegation, streamed
  questions and option pills; writes apply immediately and stay inside the
  issues a chat has seen.
- Agent runtime: run queue, run tokens and an internal runtime API, with a
  worker on the OpenAI Agents SDK (`agent-worker/`).
- Third-party application agents and OAuth apps: install and re-consent
  flow, team access ("All public teams and select other
  teams…"), realtime webhooks, and a public admin API for apps and their
  credentials.
- Webhooks and API platform pages; `@flow/sdk`, the TypeScript SDK for the
  Flow API.
- Selection toolbar on every rich text surface (create issue from selection,
  ask agent, comment) and an "Issue created" toast with quick actions.
- Mermaid diagrams: a code block shown as the diagram, with source, error
  console and fullscreen views.
- Reworked Releases, Documents, Customer requests, Triage Intelligence,
  Insights, project statuses and templates, label settings and initiative
  hierarchy.
- Members page with Invited, Application and Inactive / Left workspace
  sections; redesigned transactional and invitation emails.
- New workspaces start with Getting started tutorial issues; product-demo
  feature tour clips in `docs/media/`.
- Team membership changes are audited with where each membership came from.
- Typed public contract for webhook management and deliveries, documents,
  project milestones, project and initiative updates, deletes and single-record
  reads (`GET /api/teams/{id}`, users, workflow states, labels, cycles,
  projects, initiatives, customers); JSON Schemas of every webhook payload in
  the OpenAPI `webhooks` section; `createAsUser` / `displayIconUrl` on issue,
  comment, document and link attachment inputs.
- `GET /api/issue-records` pages backward (`last` / `before`) and answers with a
  connection (`totalCount`, `pageInfo`) when asked with first / last / after /
  before / orderBy / `connection=1`; list routes with two response shapes
  document both and accept `connection=1`.
- `@flow/sdk` 0.3.0: `fetchPrevious()` for issues, generated webhook event
  types, writes for documents, milestones and updates, single-record getters.

### Changed

- Member and admin roles: admin pages open as "Not found" for
  members, read-only settings explain themselves on hover, invite entries and
  ⌘K commands follow the workspace's who-can settings, and nobody can leave
  their last active team (409 "You should be a member of at least one active
  team").
- Private teams: admins see and manage them in settings, but their content
  needs membership.
- Projects and initiatives get stable unique URLs.
- Deletes: permanent customers and loops, Copy/Restore-only
  trash rows, application uninstall.

### Fixed

- A stale cached issue could be served after an update.
- The saved language no longer resets to the browser language after logout.
- Markdown tables written through the API/MCP become editor tables;
  `save_project` no longer reports success for a state or date it didn't
  apply.
- Plain-text parts of emails were empty.
- Team routes refused a team key (`/api/teams/ENG/...`) in permission checks.

### Security

- A browser-session request without a workspace could read the most recently
  written workspace; it is now scoped to the viewer's own workspace.
- Attach-from-URL can no longer reach internal addresses.

## Archived 0.2.0 - 2026-10-04

### Added

- Recurring issues: the recurring issue is the first
  instance, the next one is created the day after its due date passes (team
  time zone), sub-issues and icon are recreated, and Team settings has a full
  New recurring issue page with an indexed, paged-safe list.
- Loops (scheduled and issue-triggered agent workflows) with versions, run
  replies with skills and attachments, and an audit log API.
- Flow Agent: streaming conversations with OpenAI Responses, Anthropic
  Messages and Chat Completions providers, Flow tool execution, replies that
  survive page reloads, and a stop control.
- AI Triage Intelligence and a dedicated triage issue page.
- Paged issue storage for large workspaces, Redis hot cache, and server-side
  grouping and counts.
- Project detail: resources with menus and brand icons, rich project
  updates, milestones, progress graph in paged mode, document reminders.
- Members, teams, projects and views list pages, settings and sub-teams,
  SCIM, OAuth applications, MCP OAuth workflows, integrations (GitHub, Slack,
  Jira, Figma, Sentry) and webhooks.
- Simplified Chinese coverage for settings.

### Changed

- Workspace writes cost proportional to the change instead of the workspace
  metadata size; reads never wait on a write's database time.
- MySQL connections default to `interpolateParams=true` (add
  `interpolateParams=false` to the DSN to opt out).
- Pulse summaries are scheduled in one write per tick.
- Slow workspace writes are logged with stage timings
  (`FLOW_SLOW_MUTATION_MS`, default 500).

### Fixed

- Member removal, team deletion, project changes and release edits that took
  tens of seconds (or ran out of memory) on large MySQL workspaces.
- MCP OAuth tokens accumulating as API keys; `save_team` demoting owners;
  theme reverting during slow settings saves.

## Archived 0.1.0 - 2026-08-30

### Fixed

- Read authentication values from the submitted form so Chrome-autofilled credentials are handled reliably.
- Disable development authentication tokens by default.
- Remove workspace-specific data transformations and product defaults.
- Upgrade the Go runtime and XML signature dependency to patched releases.

### Added

- Releases, Asks, team archive, and audit log workspace surfaces.
- Professional open source project documentation and community health files.
- Apache License 2.0 licensing and attribution notice.
- Continuous integration for the React and Go applications.
- Automated dependency update configuration.
- Frontend unit coverage, browser end-to-end tests, Go race/coverage gates, CodeQL, dependency auditing, and secret scanning.
- Versioned database migrations and PostgreSQL, MySQL, Redis, and S3 integration tests.
- Non-root, read-only container runtime with application health checks.

## 2026-08-17

### Added

- Initial Flow application with issue, project, initiative, cycle, document,
  customer, notification, search, authentication, and workspace management modules.
- React and TypeScript web client with English and Simplified Chinese support.
- Go API with SQLite persistence, local attachments, domain events, and real-time updates.
