package store

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// This is one closed production-source audit, not a list of convenient test
// constructors. Fingerprints deliberately require re-audit even for harmless
// changes to a carrier: metadata can escape through an existing captured value.
func TestBorrowedSourceOriginGuard(t *testing.T) {
	// Import sizing saves only generated job IDs, cloned column names and
	// scalar counts. Statement sizing reads arguments without retaining them.
	// Empty content scopes inspect only the input lengths before returning.
	// Paged projection keeps only IDs, slugs and membership flags in
	// lookup tables local to the current viewer's request.
	// A team defaults retry reads its rows in a new transaction. SQLite
	// commit classification retains only the driver's error.
	// Batch items share only commit flags with the request. The delete
	// publication stays in the writer's scope through the commit callback.
	// The comment cursor adds a scalar head to the authorization snapshot.
	// Its weak identity is compared only against the writer's retained source.
	// Summary preparation scans owned account fields. The transaction
	// pointer checks identity only and the fence consumes the account
	// before the callback. A retry builds a fresh fence.
	// The stamp row hook receives no reader or row. The save resolves the ID on
	// its retained copy and receives scalar versions, counts and flags.
	// Issue snapshot admission requests only the collection flags.
	// Commit recovery uses workspace keys and the writer's serving store.
	// The foreign registration check reuses the writer transaction only for the home lookup. The fence holds scalar identifiers and an epoch.
	// Both bootstrap reads resolve a trash token only within the projection
	// that owns its source. The filter consumes the grant header in place.
	// The deletion profile declares field names only. The point planner
	// checks frame origins within the retained before and requested images.
	// All selected families use the current attempt's policy, issue rows and trash
	// headers. Neither a reader nor a source passes to the deletion callback.
	// Relation removal checks the other issue in the same loaded set.
	// The shared delivery age check compares only creation and claim times.
	// The integration scheduler checks UpdatedAt in the installed reader's
	// existing scope. Only the selected ID reaches the delivery worker.
	// Team visibility indexes contain flags and IDs. Document role and
	// grant evaluators borrow team rows only within the current projection.
	// The document role checks read the request's membership and the
	// mutation's document in place. In main.go the key projection owns
	// its document and trash rows for the life of the same read. The
	// collaboration projection copies its policy. Both projections retain only
	// archived team IDs and the viewer's privacy decision for those rows.
	// server/advanced_features.go folds a verified receipt in the owned
	// document mutation scope. The export barrier runs before snapshot inputs.
	// Re-audited with main's progress-history change merged: its document
	// detail drops a project's progress fields from an owned response value.
	// The document save's request trace (StartMutationTrace) derives the
	// request context with stage timings only: no source, snapshot or origin.
	// Document trash timings record only durations. The SQL transaction's
	// lock timing adds a timestamp without retaining additional inputs.
	// document_read.go's project closure compares project and resource IDs in
	// place on the read's own source or uses its project index. The index
	// yields the same selected rows from the source the reader already owns.
	// Editor saves retain their point inputs in the mutation's output owner.
	// Unjoined file cards copy the body root before changing its children in
	// the owned document mutation. The card carries only uploaded file metadata.
	// The request supplies live policy checks and receives only the selected
	// workspace settings. The document index shares its collection's owner.
	// Native comment creation binds the session and an inline notification merge. Its owner and
	// projection stay on the original request. No SQL reader is handed off.
	// Team creation reads the shared default state ID without retaining the workspace.
	// server/main.go binds the checkpoint route to the normal authorization
	// middleware. Its validator and snapshot cache own their body reservations.
	// The unpack subcommand exits before creating any serving or reader scope.
	// Rollout confirmation uses the same offline command entry point and a
	// database-wide marker, with no workspace snapshot or reader to borrow.
	// Revocations carry encoded payloads and scalar delivery fields through
	// the mutation commit. Only delivery IDs reach the background worker.
	// database.go reserves SQLite writer connections, including durable
	// checkpoints, after the same-database snapshot check. They are
	// released or discarded with the transaction.
	// Notification signals compare creation times from the two row payloads.
	// Consent visits team policy while its installed read is open. Only the
	// closed IDs survive under the output budget. Task validation returns a
	// retryable error on change and delegation shares only its refusal text.
	// Application access indexes belong to the retained collection frames.
	// Neither the read transaction nor a workspace snapshot enters the indexes.
	// The startup OAuth client index migration retains no workspace reader.
	// Document save admission holds its policy and grant only through the snapshot.
	// A test observer of a statement's written bytes reads only the count.
	// WAL search routing runs after an inherited reader check. It selects a
	// pool for store-owned reads without binding workspace metadata.
	// Sharing DSN parsing with offline maintenance adds no snapshot carrier.
	// Post-commit event numbering shares the context but owns no document write.
	// The combined writer resolves new documents from the fenced row only.
	// Other typed references borrow the scoped images until publication closes.
	// Pending project progress contains only keys and is consumed by the
	// event append before commit, without retaining workspace sources.
	// cycle_schedule_write.go retains the scoped writer's output owner
	// through publication, including when a fold requires webhook diffs.
	// Family deletion borrows the planned image only during persistence.
	// A policy retry releases the attempt and its unpublished candidate.
	// Large document saves choose the realtime payload and packing mode
	// within that same attempt. A profile's point fields reach the metadata
	// plan as field names and a refusal flag in the persistence context: no
	// source, snapshot or origin is carried.
	// Document and project writes pass record selections into the owning
	// mutation. Reloads install workspace data only after a stamp check.
	// A restore miss checks the stamp without retaining a second source.
	// A coordinated row-conflict retry clears the stamp and reloads the same
	// workspace from SQL before reacquiring the coordinator.
	// Record scope validation checks ambiguity within the selected fields.
	// The saved settings selector returns only the caller's value. When it
	// borrows the policy transaction, the handler validates it before delivery.
	// server/settings_features.go passes the authorized workspace and actor
	// to owned settings readers and closes the API key reader after encoding.
	// The username check uses owned fields. Account and metadata lookup
	// errors retain no workspace reader.
	// The issue snapshot owns the exact or advanced browser generation.
	// Directory, team, document panel and initiative readers retain that generation only
	// after matching its open transaction, workspace and complete stamp.
	// The integration list redacts owned connections from the bound snapshot.
	// The trash window decodes only the selected generation's headers and
	// grant payloads. The viewer policy stays with the request until delivery.
	// Window budget classification receives only the projection error.
	// The integration callback reads owned connection values and workspace
	// identity before the provider call. No reader reaches the mutation.
	// The personal key filter checks only fields on each selected row.
	// The theme condition compares a request string with the actor's settings
	// in the existing mutation and returns the same record as an unchanged edit.
	// collaboration_document_read.go copies only the installed stamp and IDs
	// into the join cursor. The recovery transaction checks the stamp again.
	// The shared credential check still requires a selected direct team or
	// an app's permitted inherited links. Filtering trims the owned header.
	// document_read.go keeps the projected headers and response work in
	// DocumentRead's owner. Wire bodies have their own bounded reader. A
	// viewer's read never selects a document or trash entry from an
	// installed source older than its SQL stamp (#278).
	// Bootstrap, collaboration and notification visibility share the saved
	// document restriction. Search projects the flag in its existing shell.
	// Parent detail and directory reads check only their linked document ACLs.
	// Batch conflicts project the locked issue rows within the result lease.
	// After authorization the batch drops the headers and keeps the installed generation pinned.
	// main.go's batch update takes the grants its issues inherit from the
	// rows its writer has locked, and keeps only owned subjects.
	// triage_suggestion_read.go's TrustedWorkspace reads whole installed
	// fields for a principal-free directory, with no SQL snapshot.
	// metadata_decode.go and metadata_record_scope.go retain packed-body work
	// reservations through hydration without retaining the SQL reader.
	// Bootstrap image reuse compares projected fields against the owned source.
	// Each read still opens its policy snapshot and validates live authority.
	// Bootstrap retries retain no snapshot across refresh. The document write
	// epoch fence retains only a scalar inside the owning transaction.
	// Subscriber validation borrows the mutation's SQL reader only for the
	// callback and clears the lookup before any result can be published.
	// Legacy selection and resource windows refuse an enclosing SQL reader.
	// Both release their own reader before projecting or checking live access.
	// Project policy fields in manifest reads use the same owning reader.
	// A legacy document page refusal hands the fallback decision back to the
	// caller with an empty read.
	// server/main.go adds triageRunState (a mutex and scalar sequence counters;
	// no snapshot, source or origin). triage_suggestions.go closes its owned
	// reads before re-reading if a concurrent triage run completed.
	// The session duration and trailing epoch probes change only the pool
	// used for standalone reads. The session's pinned transaction still wins.
	// The combined stamp, epoch and coverage check returns scalar evidence
	// from resolveAccess's own transaction. readResidentPolicy keeps the
	// original SQL snapshot origin, with no extra metadata or retained reader.
	// Project creation answers a failed team lookup before it uses the
	// projection. The lookup itself and its origin are unchanged.
	// The lookup of who can open an issue is installed and cleared with the
	// former members' lookup, before any result can be published.
	// main.go and advanced_features.go take the comment author checks from
	// comment_events.go. They read the mutation's data and keep nothing.
	// internal_record_requirements.go names the route of a team's label, so that
	// the person an application acts for is authorized for it.
	// internalToolActor keeps the requester's IssueQueryAccess result for the
	// call. The handlers in main.go check the stored target without retaining it.
	// Shared views check team policy in the same read as the view and project.
	// Cycle resources use the owning read or mutation and filter response copies only.
	// Edits of project and initiative links, and a project's creation with
	// links, pass the policy epoch of their access decision as a string in the
	// write context. The writers compare it with a scalar read in their own
	// transaction, and again when that transaction locks the row before its
	// first write that can move the epoch, or at its commit. The links
	// themselves change in the data the mutation owns. The repair of links
	// names their projects in the same way, as strings.
	// A team's move and creation, and a new membership, read the parent teams'
	// settings and the caller's roles with their own transaction and keep only
	// these values until it ends.
	// Export recovery retains only the page position and the attempt timestamp.
	// The scoped worker keeps its job inside the mutation callback.
	// Update comment edits and deletions select metadata by event name only.
	contracts := map[string]string{
		// A pinned caller never joins another writer's live stamp query.
		"writer_refresh.go": "5e7c2eed27b0fa84db007e43a8bb67a71cdd1723fd495a7b432cc8cff9eea10e",
		// The request-local proof requires this database, transaction and
		// workspace. Only scalar revision and epoch survive in the source.
		"live_team_reuse.go": "c6ef6be493e5e437eb1e482e20452e1db65626a4bad1bdbbb3ffd4292196135e",
		// SQL-reader borrower only. The MySQL history check uses the full
		// writer's own transaction and retains no reader or metadata source.
		// Retry consults projected team IDs within the installed read.
		// Workflow key checks retain only an occupied number across attempts.
		"workflow_run_read.go":  "b63e4ca5450f948cd425b7b4b4580d6e697b8acb93e868874427f7be786012e6",
		"workflow_run_write.go": "ab98b8f5f9143465d5af5edc4692a15329546711ff0191bdd4ac161a3e1ec990",
		// Comment recovery clears the request snapshot before checking the event ID.
		"bounded_discussion_write.go": "f1e5867a0102ea0fdf1b085454b91ec143c03f462e17939935f5e80773448ddc",
		// Only a size comparison survives the scoped workflow read.
		"workflow_state_deletion.go": "37e824b8e6ed56836e3b28e8b4216cf38f4f904d593c6b50ef699f84abbc1c58",
		"issue_records.go":           "84eb27f34d46fc7ce932df203077e038ed20c3acab89b86aaf6c353dba822a15",
		// Conflict policy uses the writer transaction only while the row locks are held.
		"issue_field_history.go": "699671541205562afab83efb064df2fe403c3889f5e607220e232d9badd67480",
		// Release membership comes from the bound transaction at its original
		// stamp. The request owns the selected IDs after the source closes.
		"issue_query.go": "536a9cf01b8e005b33166e7dd682e5579c83031b4029e30150376777beacd7cf",
		// SQL-reader borrower only: it never binds or edits snapshot metadata.
		// Reads the actor index only for the authorized page's IDs.
		"issue_activity_read.go": "8f427d6ec214d12377fd8d53364c2e8ef21724bbed0c5ead92e62cb6ac084bac",
		// Bootstrap bodies reuse the outline's snapshot only for the same
		// database and workspace; the IDs come from the authorized outline.
		"issue_scan.go": "a85513a3b40e6ee81f594607c09e3ae1034210be54ad7756dd5123c2ed4ed646",
		// The result cache only checks for a borrowed snapshot to bypass Redis.
		"shared_result_cache.go": "a8b3776efb34fe28b10957fe5e9e29f064bf2965809262760d29bfa07351afb3",
		// Registering a document body refuses a borrowed snapshot. It reads live rows.
		"document_body_deltas.go": "c5bd89232dd7f9a266ec8656cce27023c5c12f3b61531709323c361389e06f8a",
		// Document detail recovers stale selection from its SQL snapshot, borrowing when available.
		// Each document owns a reference from the same open snapshot until
		// selection finishes. Delivery keeps the response budget and stamps.
		// A cached field must match the borrowed frame.
		// Caller-owned document selection validates the SQL binding and recovers only at its exact stamp.
		"document_detail_read.go": "e57e16a04e2c03a8c1f6364bd0a78704b77865605e1314918fcb4eb2529591c0",
		// Point authorization owns and releases its recovery snapshot before
		// handing off the retained source and principal. Validation reads live.
		"point_authorization.go": "352c65a4c639c4ecf60db1e736bc6adb98ee6551c3de2162e4a22ab091f30cf1",
		// Update diff checks own a repeatable read for the explicitly named
		// reference. Only the authorization result survives the rollback.
		// A cold update source may come from a concurrent request's build;
		// it is keyed by the metadata revision of this request's snapshot,
		// the route reference and the selected headers, never the principal.
		"project_route_authority.go": "fabfbaffd47077a2c4e8a3ac07efe8a01d1e7028ef4fd2fa7ba8216f40d7c4dc",
		// Project detail borrows only a matching SQL reader and clears it for
		// live compatibility validation. The handoff carries the owned detail
		// and scalar proof. Snapshot policy callbacks are cleared before return.
		// Only a matching pinned reader supplies an epoch. Policy reads and final live checks remain independent.
		// The PostgreSQL inbox probe and page share a reader through source and actor lookups.
		// The page releases its own reader before the caller checks access again.
		"notification_query.go":  "89bdc867d12d3b0cfa3b8c73473b3f15ef20be39d3fa04563a122af655841e96",
		"project_detail_read.go": "11fa2c325fc413e0923e7a9bb8d0af3ce0ca01ca2ab7f2f1a3899f98030e414a",
		// Account edits keep the existing SQL source and reject identities erased since the prior read.
		"auth.go":                               "f0302c743e21e66cb6d95998140114fc044f63b27bf743e67c5a553e6c79343d",
		"team_default_favorites.go":             "58ac6d2528e689f5bfcd052fed47fb5145f11ea8b1529315b776397e81aa26a3",
		"snapshot_buffers.go":                   "fbe25f3f8bb4d94d71cbb83b504021b8556ba7d904dcf67c3d14d3347cc570c0",
		"snapshot_clone.go":                     "bcfe5ca7e770e749bddbd8969eb2efdcf3f321ebf2ed1936c617887092faf271",
		"../../cmd/server/advanced_features.go": "98c42c97d8eb339d81c5ace1f7fff075b8d133a27096a772f4816242861b3672",
		"../../cmd/server/loop_settings.go":     "361b730dfef0e64732600c547696de5d3ac84be49b6c9465cad13101f02d2a1f",
		// Dashboard counts keep the same metadata and SQL reader through the final widget.
		"../../cmd/server/dashboards_content_search.go": "f48bcc9e159d0260c553d5874e8520dc6a1e0b5722f5d1cf7fc85d8092261c8d",
		// Comment reauthorization retains scalar identities and the unused write count, never the issue read.
		// Issue creation reads the request policy synchronously. Only the selected team ID reaches the writer.
		// Session notifications recheck authority before returning the pinned recipient page.
		"../../cmd/server/main.go":               "daa0e799bfc8addb26045f86f1cab07a2df07c616e2a0b0ecb84094bda51e1e8",
		"../../cmd/server/notification_state.go": "f9009ca986253e3c1b8f984e3a67e17b8248ed62f47b2c177b9bc1f6953931f1",
		"../../cmd/server/personal_data.go":      "5868814afd22a92d4a1567497e535f977d2b4decefd1ce3bb47151ebba0bfef8",
		"../../cmd/server/cold_dispatch.go":      "0dd8285cd2e6a6300bda4b04764eb4e18c98158d8caf8fa1db2b5856f42f77d8",
		// Background comment-action generator: borrows the issue bootstrap
		// projection for its own run; never reaches request authorization.
		"../../cmd/server/comment_action_writes.go": "26e28a51cd9eb1d6c5dc02fd36b64c61f69278d79341a75583be14a7d6c94f44",
		"../../cmd/server/general_bootstrap.go":     "33bf34c2807240c6a04d045d3dc08f541165e5e1a4815e23e527f18a436396e0",
		// The bootstrap batch publishes only the encoded body and delivery
		// stamps, after the owned read and its SQL snapshot have closed.
		// Leaving bodies out (#309) clones the read's project and document
		// slices before clearing them, so the borrowed image is never written.
		// Session decoration borrows the owned SQL context synchronously.
		// The journal floor requests one additional scalar in that same
		// snapshot. Acknowledgement reads the owned result synchronously.
		// No source, data or callback escapes via the header.
		// A bounded read is asked to leave them out of its own projection
		// (a context flag only; no new source, scope filter or carrier).
		"../../cmd/server/issue_bootstrap_stream.go": "c5d28b9e7e11afbb72ec072d04cde64d9bc72f0bbb8719ccbb9738a3862508fd",
		"../../cmd/server/issue_create_targets.go":   "76d0c94f41e1bcf10efd1321fd2375e485d79e20a9d9a980a5a8207ac7d87e01",
		// Create policy keeps its installed generation and projection under the returned release.
		"issue_create_policy.go": "116fb1896a77fd4867edebbb7e66eaf1ca65f42c9d4800dab910db0651ecacb4",
		// A point PATCH refreshes from the outer context after the failed read closes.
		// The comment handler returns through the request read cleanup before authenticating again.
		// Registered writes retry their admission after read release and never carry an installed source.
		// Coding starts keep output ownership while acquiring a fresh installed policy.
		"../../cmd/server/issue_record_authorization_read.go": "64fcb7ac8219a14acfe6890cbcbf3aae4627177ef92d3fc45641638068433a94",
		"../../cmd/server/issue_update_targets.go":            "f97d45f85ef76625541320c76b887643cb0c3f1f2827dd0d7fab2b993920c1df",
		"../../cmd/server/triage_suggestions.go":              "6a98d0ba4d99cb8ed416371a6c4a0e233f4a5a4ddb045db29ffb58fc00ec05d9",
		"../../cmd/server/settings_features.go":               "4af7e10aa062a93a50828ade445cef34520e20f0c053dd14b410f52fd6d065cb",
		"authz_epoch.go":                                      "8c18fc55753c76f8ee137a92f48a5c0671524d6a57a9e29f5e00dd8dfb876216",
		"content_records.go":                                  "6bbdada538567a4cc803de45f218077e1b33b6566518a6c57138f6d25f373643",
		"database.go":                                         "77fadec85b0b123453e33ea11d60489dcc9a163430d99cfaa1b9ca1d2bff209b",
		"issue_access_metadata.go":                            "3bff61ab1d87740b8b0c23f4b5a5adcb4067f6ed73289f9d0b31a160bb1c3c9a",
		"metadata_decode.go":                                  "13f0e29cef1975f429494f0d0a90187b72e8f52cb79b9c473e0a78ef3c131106",
		"metadata_delta.go":                                   "57c454baa12a1beffb40a301fb12030b3647bdbca6fb2e97d1beb1af50230824",
		"account_collection_read.go":                          "12cfbb5bcd76d3df10a53c938a0cd67931b82abbad2b788ea05e3620156a96b2",
		"metadata_copy_revision.go":                           "b479e48a4344cf0ea40362a1f63622b82806732d31ff4d301b238bc29dedd652",
		"metadata_mutation.go":                                "a936b263c72f18a9faa24640ba9689c4b251358d02b464a539d304727ffe71e1",
		"metadata_record_scope.go":                            "ae8e0e7a3a73d583bccf8cc054b865f74412e0fd606a9e951890899f4657fac1",
		"read_snapshot.go":                                    "cc14903369aeacba0b8d30fe19573a6f5924790d2a235ed2c71b57bc654756b6",
		"resource_access.go":                                  "199b1a94b748b97abb1d3dc1f5569d4d9fa91ebe7276db721e295123f160a85f",
		"record_peer_state.go":                                "d77ec04d796fe0d599e68e25fc20eb8ddb76a5b2670eb4a0e12147d8a1336dba",
		"epoch_access.go":                                     "3a90a16ace7b653f6269cef736dd758162ea758d5e754508dc3d3804f771903a",
		// Re-audited for #334: a projects manifest past its header budget
		// selects referenced projects from the same locked source copy, after
		// one SQL read of team default favorites. No new carrier or origin.
		"query_window_metadata.go":    "3a23a96ab6827533a8c54a35f1cf247fca7dcf6ada56fd11f0b08ac7a80cf626",
		"record_selection.go":         "cc74de04e9d1106de9d1bf57474d3f2d3c4c10b32da1640f754db5cc99ac5e74",
		"resource_reads.go":           "301e8a9817eff89f29fb6ee74929c294856583f42c2e3f7df901338f0fef318c",
		"issue_authorization_read.go": "efe904501fb0cf6e57a1c0eb0ffc84020cbea7abe3e78ab1281df6bd9b2eae86",
		// Creation binds only the attempt transaction to the membership and session checks. Failed installs mark the same workspace stale under its residency lock.
		// A missing epoch is distinguished from a removed workspace by a separate identity read before the transaction.
		// Session target IDs are copied by value. Project checks use retained inputs and live team scope. The early session lock reads only the bound actor, token and expiry.
		// The delete binding stores scalar IDs and a credential, never a source.
		// Its session validation uses only the current transaction.
		// The locked deletion rechecks coverage and the stamp together without retaining any borrowed values.
		"issue_delete_point.go":                 "b54114d32dc9e1ac393fe4ff0881c82f779b97658011ce0b2511e2c71ff8205f",
		"issue_create_session.go":               "eb723038d6bdac73b6c242968da5942b8c8c53150e62788e650ce8ff3f285ff7",
		"issue_create_read.go":                  "2f3b94c3036cb5e4f0c138dcef6393eb112a3c3b9a7deb0fbc6c722617ada196",
		"issue_record_authorization_release.go": "9f812ba7e907bca285aeefa89ff5cbb08825046d045e469336ebb0bd81c2d64d",
		"issue_update_targets.go":               "65cf81b0f8624487db91331a5e2e3b74d780a3ae890b37fe86e0d8d6909f49c3",
		"account_read.go":                       "a3778caaf862c41e4211c7e0685d0a2797219e96227dfc828b769ae110699512",
		"application_access.go":                 "778eae7d48ee1c74f097b807af42713c48c3efce0ba5de277b88279aea8121c2",
		// The webhook borrows or opens a SQL reader for scope and count. Only the count and access proof leave that read.
		"application_task_context_read.go": "9ae5cccd61c1b6be47b47dd3d8d2f529c6965c7442c12a192272c3767a5ccbf2",
		"bootstrap_content_walk.go":        "de42066b3c23d0054ef7230bf72a965d0d4e5c8fbc02082b3513a0821069a043",
		"bootstrap_issue_walk.go":          "9c8f1ce6ae3e68c1a5226744227ed655e2794da70bda1f86502ab8b81a84251b",
		// The paged bootstrap's body omission is a projection option of the
		// same source (#309): no new origin, scope filter or carrier.
		// Re-audited: the resident image found before the snapshot is used
		// only when its frames match the snapshot's generation, or after
		// residentImageFrom decodes the changed fields of that generation.
		// Only an unscoped, undecorated session image at the SQL stamp
		// supplies its own suggestions shape and encoding identity. A bounded
		// fallback recovers the source in that same policy snapshot.
		"bootstrap_projection_read.go": "4904148396972b10e0d3306dfb44bd0a99669c60e02105e9e228c6a1d29f4cc3",
		// No new origin, scope filter or carrier.
		"collaboration_document_read.go": "ed7765a054725b8cd30871d46e3c349e4589d531f453fa244ba12c1a366b7c08",
		"collection_snapshot.go":         "227dae8abdd13eb50a1e1e008cac4513b3f8411c70bede5c6096d7932dd351e5",
		"cycle_schedule_write.go":        "322f3433ffa53fb5b8975d11941a381ef07bce01f2bb6398a00c329763ac4f9d",
		// Re-audited: a notification also carries its projectId and the updates
		// it names and its creation, archive and deletion times, read by the same
		// two column reads. An issue also carries its team's id, one more column
		// of its display read. A notification or issue that could not be read is
		// named by its id. Email composition clears the snapshot for a live
		// content setting read scoped to the delivery's workspace.
		"delivery_context.go":              "8c9fd54810c7fee9bed4a6ba96b9308f1c6aad3bdd1e3d14a7a41d1d88770268",
		"desktop_ack_write.go":             "2786871ad81eca33fda05167899ec673c85236be656e6e49fd17836857804e19",
		"document_auxiliary_read.go":       "d0ad436927ef68730f5da4fc8bcdbee066623771567ed491bf925d70667f1b15",
		"document_directory_read.go":       "8f5aca8f8bd3b435343fe1e355de192fdbc22b49c11cfc3b1fd673e2c7b5e0bb",
		"document_read.go":                 "dc156d6a2a53761932c495e3af91d5f17c301873a7602965ad888a28bb6460ad",
		"general_bootstrap_read.go":        "5f593a4b78928e16ebefc92d6ed146df804aa35b333e23ab4c684d0be3fba3ff",
		"installed_resource_point_read.go": "552c7a491378a72c00de202b0ead97b7f946884ac79e6922c9aac764701eabaf",
		"issue_authorization_policy.go":    "201322403840dcb84c362a239679c3e74dd82370cc6c505f8c3334bcb39d5a85",
		"issue_authorization_rows.go":      "d4b0e67343fb40a4f1af3b8cfe03a651fb1081096a5eec339e73b0b714d19403",
		// Point writes borrow only same-workspace team policy and recheck the
		// live authority after the snapshot closes. An admitted update reads
		// rows of the request's own snapshot and never the installed source.
		"issue_point_authorization.go": "b07673de9857418806a62695b0da1eac2f12500a622c72b5c9ebacddc878edb2",
		// The heartbeat keeps its existing snapshot reader when pinned to this
		// database. Otherwise an owned connection measures the pool acquisition.
		"presence_read_timing.go":     "ac8e95ed3557883392921ee12388272a153c06ff57862e6b6997833c16c9846d",
		"issue_facet_read.go":         "98b02b88f014f186111efe99880444e103e3b85b2e8ec94e83e2ce1c197f73af",
		"legacy_discussion_write.go":  "b4aedb0a0d500a2659ebcec79530a3b1aac9beacec00da18631267c8216d703e",
		"legacy_event_policy_read.go": "109909ff2174f6cb3aa2b639a41eb003b2547e5c0028294bddaefa9e9c3ad4d5",
		"legacy_import_inputs.go":     "0448187a80aeeb2866c106f8a1cb80dc24def6e660e5a7af4bb2006fc0fbb3d6",
		"native_reads.go":             "7009c118759baaa3a026b543e136a56ffeb9297703a370345a55f8e2fcbe55f9",
		"notification_visibility.go":  "83907aedc0fa3792a0624762801082aaf848c2a4f393f6c63e278d8180291626",
		// Notification lists one row through the read's own snapshot and
		// scope filters, and finishes it like Query.
		// Re-audited for #334: referenced project headers decode from the
		// read's own retained source under the same owner and budget.
		"snapshot_read.go": "80a196798c27349aa50ee69937fbf7f59b543631ca0cc1476e8ca130679a898c",
		// Project pages read display users and milestones within the page snapshot and its byte limit.
		// One check of a raw row also locates its fields; projection reads those ranges from the same page-owned row. Issue counts are timed.
		"project_directory_query.go": "80e88f0979e241dfc55522c713c5522f3939300cce297c3e55790a005cc061b3",
		// Issue filters keep copied project headers and validate the lookup policy.
		// The MCP project reader binds its own SQL transaction for the page
		// and linked-document ACLs. It closes SQL before validating access.
		"project_reads.go": "a50d8442785e05685288824fa7646f60ad9bad4bc43c7ae8cbe3e63eb3a104ff",
		// The compatibility projection borrows only a same-workspace snapshot.
		// Split deployments use the snapshot-aware reader even before a local install.
		"directory_reads.go": "99d682306e3b5fff301985b675513628de2a950cc0bc4ac82a48cc4e96d4f362",
		"../../cmd/server/internal_record_requirements.go": "bbf93e53993dcd35add3d3abc3fd77603c77b2a32c2e020bd78c8980f8ffd0d8",
		"read_leaf_rows.go": "45c2d9bd63bd19145b8c48771aad80470efa4d75d051449d4b4644a09b50e05f",
		// Initiative updates check the source and linked team grants at the same stamp as detail.
		"resource_authorization_read.go": "ada75b2111ffb3149adb1aa8b69962cf4bdecc486f1246d96730b8b4d698f36e",
		// A resource directory can replace its installed source with owned
		// frames from its SQL snapshot and retain the caller's handoff rules.
		// Document pages and label or initiative pages retain separate SQL bindings.
		// Each borrows only the request transaction through output validation.
		// Project projection passes the directory and its reader only to the
		// two access resolutions before rollback. Delivery still checks live SQL.
		"resource_directory_read.go": "4ba83ac9667a33ca969a2d7d233d879aff29a9fa6090db4479071a53862feec7",
		// Directory authorization shares the same SQL stamp check. It borrows
		// only a matching installed generation, with its own projection owner.
		"resource_policy_memo.go": "1b40039e7f201877953ec14ac8fc6245f602ea8b960162d4f22b160d856640ae",
		// Initiative detail retains the generation matching the policy transaction through projection.
		"resource_read.go":       "07a25824742c6001781ac886cac256c22aea7295290b0d713f4cbdad40be889d",
		"former_members.go":      "793dc57c8beb3c01ebde0a809de973ecfa90e6ddec75ac8a2dc4a633b64534d8",
		"sync_requests.go":       "9457a75a494d3015cb9366cc7de07e492e59173210d372c056bd98b9dbb6b201",
		"team_resource_read.go":  "a09dc2550e478bfb3c411bc7100c57dafa6a3c72162ee1924260cff74acebd92",
		"team_member_request.go": "1f24fc0d5f549dd4ba7231686be8510c191e3994f068e3bc4b33ba9bff6f9457",
		// The directory uses a matching installed source or recovers owned
		// frames from its SQL snapshot. User pages read SQL until FinishSQL.
		// Re-audited: an unscoped normalized recovery may derive the
		// snapshot's generation from the known publication (the incremental
		// reload's builder, exact at the stamp read in the same tx). A scoped
		// recovery still reads SQL. No new carrier or scope filter.
		"public_directory_read.go": "4bb093bd8b8d643d5fb3f415eef8f9f582036818cbba63b7e8c462ea6aa8928d",
		// The states collection is read from the same pinned installed source
		// and carrier as the other projected collections (issue #275).
		"triage_suggestion_read.go": "7c837877a7b03b99bc5c10f529c0e4f848d10f80ecbe71d94f2cc5eb7df215a2",
		// Issue deletion borrows its own write transaction for policy and issue headers.
		"bounded_issue_lifecycle.go": "55ca25ffd7a54684192abb9fafa37c13b4e5fc649b5e899f8b7dcad54ac96790",
		// Attachment visibility binds its owned raw projection only inside its
		// own Project call; the context never reaches request authorization.
		"attachment_visibility_read.go": "afd9a44e5ed2e43fa67f9d85b205ddc7e0893056bacd6d42d546e20e9271035e",
		"issue_read_source.go":          "434b6412f3e6546786feba97a97e5dd5c9c1a726f579949b03bf9d78bf0f9286",
		// Search uses one SQL-only reader for the candidate source, visibility
		// and fill stamp, including canonical-only cache misses. Per-kind
		// readers close before publication. The MySQL batch stays request-local.
		// A search with a pinned reader does not wait for another cache fill.
		"search_metadata.go": "692a244e521b832fde8d9cf8049f7f24fe14d3c57d408108fed99a8521c5308c",
		// Cold-request route: the cold store stays inside its callback.
		"../../cmd/server/oauth_authorized_applications.go": "8a0e9bec2c8ea317de40e3e4872b8587a6930369391d9e70fa7b895c38c94e9a",
		// The issue read owns a SQL transaction and the policy it uses.
		// Sync only borrows the validated request transaction. Cursor rescue runs after releasing the authorized snapshot.
		// The live path masks borrowed labels and only accepts a directory independently verified for this source. Replay still uses the bound source.
		// Live version checks select the critical pool. Sync still calls the snapshot-bound helper directly.
		// A single issue may take its team and absence of grants from its own SQL row. No borrowed data or transaction escapes.
		// Grouped issue bodies and display references are owned values from the same request reader. The snapshot and live version checks still follow hydration.
		"event_access.go":          "82e08293b237ef1c436adadc34f9fecad86a18f3aaae7e2b40cdc74e6fd73374",
		"record_journal.go":        "d171697053d197a6c000b9940d045408037984412c3fd52b7e91b8094f065ec6",
		"sync_changes_snapshot.go": "7fe635fff0e7008ff236b99aab7eed76184c0f83527f54a1fe489c836ca82ac8",
		// Search reuses only the same policy, transaction and workspace binding.
		// Membership entries use the epoch read by the owner of that transaction.
		"search_metadata_cache.go": "c729d2fe8699e38502c9376bb5a7b2bb4a64d01f4e3221ee7932571e6e14c36e",
		// Both logical and resident-policy installs check the sum on the live pool.
		// The helper masks inherited snapshots and retains only the decision, never the reader.
		// Session creation uses the same expected-source swap as summary writes after commit.
		// The retiring base receives a weak link only after an exact summary swap.
		"logical_publication.go": "1d4ed5d2c9734a2407cc3a4083ab5ed2f200a2d8607e8020fe3fbcc388908d5e",
		// The editor reads membership or fold author erasure in its own SQL snapshot.
		// Its application read belongs to the attempt. Only the epoch
		// accompanies the policy to check the notification directory.
		// It takes the installed copy before the snapshot's first read, copies
		// only project IDs from it and releases it before the callback. A title
		// or text save prepared from a copy taken before the read of its stamp
		// keeps that copy until the request's output is closed. The
		// transaction stays with the attempt. The committed overlay derives its
		// lookup indexes from the source it retains, and that source is
		// released with the installation. A confirmed summary successor is
		// retained before commit and released by the same attempt on every exit.
		// Both SQL lookups use the attempt's own transaction. Go consumes
		// each fallback chunk before advancing and retains only keys.
		"document_save_record_fence.go": "cffc4f1119f88a7265db85be20bada1aafc15177f0b91f492ff9a2797c790c0a",
		// The reader closes before the callback, and only the committed
		// overlay can acquire a retained logical source.
		// Authority exports only workspace ID and epoch for the session handoff.
		// Bind the scalar epoch to the existing reader, workspace and stamp without retaining another source.
		// Stage accounting retains only durations and a fixed source label, never the reader or policy.
		// Issue detail compares the request's existing SQL reader, workspace
		// and stamp. It neither installs nor retains the borrowed snapshot.
		"issue_detail_read.go": "65cadffe3146bed717a1abfbdac7da62fac714e45ca8dffefc879de6600689bc",
		// Project detail retains its source before the stamp. The snapshot
		// releases it at transaction end. The detail owner takes a separate
		// reference only after checking the stamp and live project count.
		// Document detail pins a matching generation only for this transaction.
		// Cancellation and transaction teardown share one release. An unmatched
		// source stays private until the connection has been returned.
		"issue_read_snapshot.go": "adb5488d41a52bf08a8824b7952e0e91f048c5c8324dcb95905762997285de98",
		// Insights lends only a SQL reader to the selection and its state lookup.
		"insight_counts.go": "df65186f95fa3afa3d424f697c516726f74fa03973a4c05d6a95311c871f9062",
		// The standalone team query excludes bound readers. Ancestor checks start again in their own transaction.
		"webhook_delivery_read.go": "84353a8f39683c68c417bfaf20886d31347d185077494892414b71976b93f53e",
		// Only a matching database, workspace and repeatable snapshot can supply the viewer again.
		"issue_query_viewer.go": "6eb1ea9545c238e6005b019106d421f8368a2b4f18ac9dcbbbdbac56467ae93c",
		// The review list binds its own SQL reader and owns the policy memo.
		// The shared query copies the team scope. Only decoded reviews outlive the request.
		// Edit preflight filters owned fields and rechecks the live policy.
		// Both favorite layouts return only matching resource IDs.
		// Coding session starts return only the requested IDs after checking the live policy.
		"review_list.go": "da506868fc3137198e85cbd5498264b3b6614457fdaded29076091f301ddd08b",
		// Shared views reject inherited SQL readers. The recovery snapshot
		// releases its connection before the live token and privacy check.
		"bounded_views_personal.go": "b10e9cc293ac2c1d55820be85422ebd3dbe143bda551780310e7af7bbb52a46e",
		// Role lookup rejects a conflicting snapshot and returns owned JSON
		// for up to two workspace users without retaining a reader.
		// One query reads both manifest statuses and reuses the workspace
		// reader when present. Only the statuses leave that snapshot.
		"record_reads.go": "8ce00971869b365af20075c72e72156b925b42a7318884aa8a524450f0c50ed3",
		// Progress owns a repeatable SQL snapshot for the project and its
		// policy. Only the paged points survive rollback and live validation.
		"project_progress_read.go": "d30cc8a0eb24cbb822ffb1fea52ca720f37f539116ba02f7bfc5e9cb387446a5",
		// The attachment principal is read in the same SQLite snapshot as
		// the document. Only the role and team IDs reach the callback.
		"document_attachment_fence.go": "9bda72d6dff6bf34bf4697f545c0201ec8e411fa26e7dae6c4d4abf8e5182bbb",
		// Project resource authorization and final session validation use
		// only the attempt's SQL reader. Neither context escapes to the callback.
		"project_create_fence.go": "7deda33fb7f4263ef0b6d4ceec9bf9f7c84dc879e05e69ca919da30895e8e14f",
		// Summary preparation uses the same pinned reader for three session fields. No new borrowed reader is introduced.
		// Only a summary read in the same fixed snapshot reuses the SQL revision. No source ownership or publication changes.
		// The person an agent run acts for is read through the attempt's own
		// transaction, and both policies end with it. No reader is retained.
		"project_resource_fence.go": "128d8de1eea7fffa777dbf5f4e7c1e8f1a6ae8e73ba7f45bfd91b88186209168",
		// Recipient and chat checks use only the attempt's transaction.
		// The private receiver source owns its pages and is closed before
		// the predicate returns. Only a boolean reaches publication.
		"fenced_webhook.go": "20ae46f783dce7cda1889a8a2049c036bd9b1ae247be000b89afed690b9e39a1",
		// Team settings credential checks use only the writer's SQL reader.
		// The metadata callback never receives that context.
		"team_mutation.go": "dea2e530c0d9ba4e8a5d73ab0d667f9e66135012159d5cb441f1b8b702798845",
		// Borrows policy from the same database and workspace, then returns
		// an owned copy of the viewer and team settings required by the route.
		"legacy_comment_action_read.go": "aaa7405d4c4e7d493a72bde40bd3f575a2ac8aa08274b75998b1f787cbad11ed",
		// Borrows one issue write's policy inputs from the same database and
		// workspace and returns an owned copy of only the named records.
		"legacy_issue_write_authorization.go": "d41b19518097270d1a0e4dd7adcbcd23afb033ebbffc203843d2860147f88223",
		// Each issue edit retains one generation before BeginTx. After the
		// row locks it checks the stamp and coverage before using that copy.
		// The fallback reads project rows in the same transaction.
		"issue_row_inputs.go": "692f0ac2d65f345773773892f25724e04f1ad8838e975d3323f2803d95dc519b",
	}
	want := map[string]int{
		"delivery_context.go:NotificationEmailContentHidden:clear":          1,
		"document_attachment_fence.go:inputs:sql":                           1,
		"document_save_record_fence.go:readSavePrincipal:sql":               1,
		"authz_epoch.go:AuthzEpoch:clear":                                   1,
		"general_bootstrap_read.go:ValidateDelivery:clear":                  1,
		"bounded_issue_lifecycle.go:checkAccess:metadata":                   1,
		"insight_counts.go:QueryInsightCounts:sql":                          1,
		"issue_read_snapshot.go:BeginIssueReadSnapshot:metadata":            1,
		"issue_field_history.go:checkIssueBatchVersions:sql":                1,
		"issue_read_snapshot.go:BeginIssueReadSnapshot:sql":                 1,
		"read_snapshot.go:BeginWorkspaceRead:metadata":                      2,
		"resource_access.go:resolveAccess:sql":                              1,
		"epoch_access.go:LiveEventContext:clear":                            1,
		"query_window_metadata.go:scaleMetadataAt:metadata":                 1,
		"account_read.go:BeginAccountRead:clear":                            1,
		"application_task_context_read.go:projectCountAccess:sql":           1,
		"application_access.go:beginApplicationListRead:sql":                1,
		"attachment_visibility_read.go:Project:metadata":                    1,
		"bootstrap_projection_read.go:beginIssueBootstrapRead:metadata":     2,
		"collaboration_document_read.go:beginCollaborationDocumentRead:sql": 1,
		"collection_snapshot.go:metadataCollectionsInSnapshot:sql":          1,
		"document_auxiliary_read.go:BeginDocumentAuxiliaryRead:sql":         1,
		"document_detail_read.go:documentDetailFromSnapshot:sql":            1,
		"document_directory_read.go:BeginDocumentDirectoryRead:sql":         1,
		"document_read.go:BeginDocumentRead:sql":                            1,
		// ValidateAuthority reads the live stamp and epoch, as AuthzEpoch.
		"document_read.go:ValidateAuthority:clear":                          1,
		"general_bootstrap_read.go:Context:clear":                           1,
		"general_bootstrap_read.go:Context:metadata":                        1,
		"issue_authorization_policy.go:loadPolicy:sql":                      1,
		"issue_authorization_read.go:ValidatePointPolicy:clear":             1,
		"issue_authorization_rows.go:rowSnapshot:sql":                       1,
		"issue_facet_read.go:BeginIssueFacetRead:clear":                     1,
		"legacy_event_policy_read.go:readLegacyEventPolicyRecords:sql":      1,
		"native_reads.go:readResidentPolicy:sql":                            1,
		"notification_query.go:QueryNotifications:sql":                      1,
		"notification_visibility.go:BeginNotificationVisibilityRead:clear":  1,
		"notification_visibility.go:BeginNotificationVisibilityRead:sql":    1,
		"project_progress_read.go:BeginProjectProgressRead:sql":             1,
		"fenced_webhook.go:chatRecipients:sql":                              1,
		"project_create_fence.go:checkSession:sql":                          1,
		"issue_delete_point.go:verifySession:sql":                           1,
		"issue_create_session.go:verify:sql":                                1,
		"project_resource_fence.go:authorize:sql":                           1,
		"project_resource_fence.go:lockRegistration:sql":                    1,
		"project_resource_fence.go:lockPolicy:sql":                          1,
		"project_reads.go:InternalProjectPage:sql":                          1,
		"directory_reads.go:ProjectDirectoryMetadata:metadata":              1,
		"point_authorization.go:beginPointAuthorization:sql":                1,
		"point_authorization.go:pointReadCurrent:clear":                     1,
		"project_detail_read.go:readProjectSnapshot:sql":                    1,
		"project_detail_read.go:validateProjectRead:clear":                  1,
		"project_route_authority.go:projectUpdateReference:sql":             1,
		"snapshot_read.go:snapshotAt:metadata":                              1,
		"read_leaf_rows.go:readLeafBegin:clear":                             1,
		"resource_authorization_read.go:beginResourceAuthorizationRead:sql": 1,
		"resource_directory_read.go:beginResourceDirectoryRead:sql":         1,
		"public_directory_read.go:ProjectedDirectory:sql":                   1,
		"resource_read.go:BeginResourceRead:sql":                            1,
		"review_list.go:readReviewListPage:sql":                             1,
		"sync_requests.go:visitRequest:sql":                                 1,
		"team_mutation.go:mutateTeamMetadata:sql":                           1,
		"triage_suggestion_read.go:ViewerProjectionScope:metadata":          1,
		"triage_suggestion_read.go:projectedWorkspace:metadata":             1,
		"search_metadata.go:beginMetadataSearch:sql":                        1,
	}
	var files []string
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			filename, err := filepath.Rel(root, filepath.Join(root, path))
			if err != nil {
				return err
			}
			files = append(files, filename)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	seen := map[string]bool{}
	closedNames := map[string]bool{
		"workspaceRead": true, "workspaceReadKey": true,
		"BeginWorkspaceRead": true, "BeginGeneralBootstrapRead": true,
		"GeneralBootstrapRead": true, "BeginIssueBootstrapRead": true,
		"ViewerProjectionScope": true, "HydrateWorkspaceMetadata": true,
		"withColdMetadataRequest": true, "projectedWorkspace": true,
		"scaleMetadataAt": true, "snapshotAt": true,
		"snapshotFields": true, "projectedWorkspaceCollections": true,
		"TriageProjectedWorkspace": true,
	}
	for _, filename := range files {
		if strings.HasSuffix(filename, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), filename, raw, 0)
		if err != nil {
			t.Fatal(err)
		}
		usesCarrier := false
		for _, declaration := range parsed.Decls {
			owner := "<package>"
			if function, ok := declaration.(*ast.FuncDecl); ok {
				owner = function.Name.Name
			}
			methods := map[*ast.SelectorExpr]bool{}
			ast.Inspect(declaration, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
						methods[selector] = true
					}
				}
				return true
			})
			ast.Inspect(declaration, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.Ident:
					if closedNames[node.Name] {
						usesCarrier = true
					}
				case *ast.SelectorExpr:
					if filepath.Dir(filename) == "." && node.Sel.Name == "references" && !methods[node] {
						usesCarrier = true
					}
				case *ast.CompositeLit:
					name, ok := node.Type.(*ast.Ident)
					if !ok || name.Name != "workspaceRead" {
						break
					}
					class := "sql"
					if len(node.Elts) == 0 {
						class = "clear"
					} else if _, keyed := node.Elts[0].(*ast.KeyValueExpr); !keyed {
						if len(node.Elts) != 4 {
							t.Fatal("unclassified positional workspaceRead", filename, owner)
						}
						class = "metadata"
					} else {
						for _, element := range node.Elts {
							key, ok := element.(*ast.KeyValueExpr)
							if !ok {
								t.Fatal("mixed workspaceRead literal", filename, owner)
							}
							if name, ok := key.Key.(*ast.Ident); ok && name.Name == "metadata" {
								class = "metadata"
							}
						}
					}
					got[filename+":"+owner+":"+class]++
				}
				return true
			})
		}
		expected, closed := contracts[filename]
		if usesCarrier && !closed {
			t.Fatal("new unclassified snapshot use, alias, capture or references write", filename)
		}
		if closed {
			seen[filename] = true
			if actual := fmt.Sprintf("%x", sha256.Sum256(raw)); actual != expected {
				t.Fatal("production source contract changed; re-audit origins, scope filters and carriers", filename, actual)
			}
		}
	}
	if len(seen) != len(contracts) || !reflect.DeepEqual(got, want) {
		t.Fatal("closed source inventory changed", seen, got, want)
	}
}
