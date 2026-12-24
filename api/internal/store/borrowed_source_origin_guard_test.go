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
	// Summary preparation scans owned account fields. The transaction
	// pointer checks identity only and the fence consumes the account
	// before the callback. A retry builds a fresh fence.
	// The stamp query retains no reader. The save resolves the ID on
	// its retained copy and receives scalar versions, counts and flags.
	// Issue snapshot admission requests only the collection flags.
	// Commit recovery uses workspace keys and the writer's serving store.
	// The foreign registration check reuses the writer transaction only for the home lookup. The fence holds scalar identifiers and an epoch.
	// Both bootstrap reads resolve a trash token only within the projection
	// that owns its source. The filter consumes the grant header in place.
	// Family checks use the current attempt's policy, issue rows and trash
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
	// database.go opens a durable checkpoint connection after the
	// same-database snapshot check and releases it with the transaction.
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
	// server/settings_features.go passes the authorized workspace and actor
	// to owned settings readers and closes the API key reader after encoding.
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
	contracts := map[string]string{
		// A pinned caller never joins another writer's live stamp query.
		"writer_refresh.go": "44a7f8b04d0d5a9b48be7f10a1b2a3ffcae322ff3ef5f90d76998c8f9ffa88b5",
		// The request-local proof requires this database, transaction and
		// workspace. Only scalar revision and epoch survive in the source.
		"live_team_reuse.go": "c6ef6be493e5e437eb1e482e20452e1db65626a4bad1bdbbb3ffd4292196135e",
		// SQL-reader borrower only. The MySQL history check uses the full
		// writer's own transaction and retains no reader or metadata source.
		"workflow_run_write.go": "02044f4cdbc968a5a4bc2dbfadf063bece037056247e2a3516e7f87d8f7ba58f",
		// Async search defers replacement of search rows only. No issue read origin changes.
		"issue_records.go": "e8f199ffaf42b8ac517412414b9dfd2f30d5b9a8bc0e752702f02688c84a002d",
		"issue_query.go":   "6dadaae4de4537374edd547942ade59c6a60f45755c5084177e712fa17c6cfa6",
		// SQL-reader borrower only: it never binds or edits snapshot metadata.
		// Reads the actor index only for the authorized page's IDs.
		"issue_activity_read.go": "8f427d6ec214d12377fd8d53364c2e8ef21724bbed0c5ead92e62cb6ac084bac",
		// Bootstrap bodies reuse the outline's snapshot only for the same
		// database and workspace; the IDs come from the authorized outline.
		"issue_scan.go": "a85513a3b40e6ee81f594607c09e3ae1034210be54ad7756dd5123c2ed4ed646",
		// The result cache only checks for a borrowed snapshot to bypass Redis.
		"shared_result_cache.go": "a8b3776efb34fe28b10957fe5e9e29f064bf2965809262760d29bfa07351afb3",
		// Document detail recovers stale selection from its SQL snapshot, borrowing when available.
		// Caller-owned document selection validates the SQL binding and recovers only at its exact stamp.
		"document_detail_read.go": "389298004321fc3a13c077be9a4051b1ae07ed806d3eeaea384d88b239496f28",
		// Point authorization owns and releases its recovery snapshot before
		// handing off the retained source and principal. Validation reads live.
		"point_authorization.go": "9206b5b1fcfb366014217e012d8e9b6bbd838a643fd9bfc23e1b92e64acfd887",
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
		// The list, count and actor lookup borrow the bound SQL reader only until rows close.
		"notification_query.go":  "8086cc5bd9adf93cb89ca023b44496a5b16a308508a495b5b6d0ace02e0208f0",
		"project_detail_read.go": "b8615d2b7547bf97111a5fbc97913fa5815d928a7145476c1e03640757433749",
		// Account edits keep the existing SQL source and reject identities erased since the prior read.
		"auth.go":                               "ffa35735a1fd05db8b1d1c3b1beeb6a142c29c1bf245b0ffb178f206bdf1a1dd",
		"team_default_favorites.go":             "b95d2818c14457c3c357a77ccf88116567263cd4b55a54a11b2755fbe9acf695",
		"snapshot_buffers.go":                   "fbe25f3f8bb4d94d71cbb83b504021b8556ba7d904dcf67c3d14d3347cc570c0",
		"snapshot_clone.go":                     "bcfe5ca7e770e749bddbd8969eb2efdcf3f321ebf2ed1936c617887092faf271",
		"../../cmd/server/advanced_features.go": "687a21c12048a855482e9f7b60d9bddee514b29d335aa2a36a8b6e772a2f4718",
		"../../cmd/server/loop_settings.go":     "0ba113d212c8ec1821641ec5c8f2b9aa2d70cc209c011f6c8735f808ec8558c7",
		// Comment reauthorization retains scalar identities and the unused write count, never the issue read.
		// Session notifications recheck authority before returning the pinned recipient page.
		"../../cmd/server/main.go":               "4c26f9b3b128927a233222592632aaabdf07c9ff3752428e518e99ff69ecd15e",
		"../../cmd/server/notification_state.go": "4138d523953553f06faf7930e9162a45ef943c6de4345a3a8ce9127e3ec41e9d",
		"../../cmd/server/personal_data.go":      "5fb59ab52bf021aaf426483681da53e265ce8d254564c495ac889f1d30a0048e",
		"../../cmd/server/cold_dispatch.go":      "de00d735cbaf6591548901dcd880ffc7c1a0b41de10ea5103fe532675220fb8a",
		// Background comment-action generator: borrows the issue bootstrap
		// projection for its own run; never reaches request authorization.
		"../../cmd/server/comment_action_writes.go": "5e91ec4b24eadba1376c93e62ee3e0bfd7ffaef9b146f5528987b6af07c5b0b6",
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
		"../../cmd/server/issue_bootstrap_stream.go": "7d1fa802970015b094a9f083e89718d47a8c7313001f949c0ed189b6b1087c85",
		"../../cmd/server/issue_create_targets.go":   "ae31c4be51a160361baa5abc8b6b5f72f0c14de3cd4b1ac25b1ccbbcfc4c0f55",
		// Create policy keeps its installed generation and projection under the returned release.
		"issue_create_policy.go": "116fb1896a77fd4867edebbb7e66eaf1ca65f42c9d4800dab910db0651ecacb4",
		// A point PATCH refreshes from the outer context after the failed read closes.
		// The comment handler returns through the request read cleanup before authenticating again.
		// Registered writes retry their admission after read release and never carry an installed source.
		"../../cmd/server/issue_record_authorization_read.go": "c9528c8476f1ea31b774208e74f371daf04e8dd77c43148e1da5681ab1769e44",
		"../../cmd/server/issue_update_targets.go":            "f97d45f85ef76625541320c76b887643cb0c3f1f2827dd0d7fab2b993920c1df",
		"../../cmd/server/triage_suggestions.go":              "0f7a4536168d55fce0f99108167549aaffc8202e1bf468f09b27f34f8b10d063",
		// Reject a delayed profile edit using the existing callback image before changing the workspace.
		"../../cmd/server/settings_features.go": "0b63aa64ef34877d2fef79fff2313229413b8799c6962ecd7f29d4474e06620b",
		"authz_epoch.go":                        "63d55437bda4d9f8f27f2d7fdc8ca9d0636c07f7af6f1276482d3817f10165af",
		"content_records.go":                    "8835a005ba14b1f8a725eba4407dddf1ac51952f1b1327994f6b31311dcff25e",
		// The transaction-local project marker contains only four record key strings.
		// Search startup checks and transaction-local mode flags carry no workspace read handles.
		// The document admission queue stores keys and waiters, with no borrowed metadata source.
		// The numbering queue holds only committed event IDs and completion signals, never workspace data or readers.
		// Remember explicit read-only repeatable reads on network transactions without retaining or borrowing a source.
		// The load-test hook samples the selected pool without retaining the caller or its source.
		// The numbering pool choice preserves the rejection of bound workspace reads.
		// Issue progress keeps only the explicit project ID on the transaction.
		"database.go":               "8cd99ab79c51160c6585e79ee6d1b060058bf6ade87aadc8e5a4133f61b39737",
		"issue_access_metadata.go":  "6fe2f09b982f1af4191187c89be87b3f6d48b297988e939460796215903d3991",
		"metadata_decode.go":        "7ca68383fe28653b0c742f2148ee24df546ca316c66fde21a207e04cec3c402d",
		"metadata_delta.go":         "aa2f0bc0f323267c127a28815dbbdeb653246ee9bed7589ddba2c25ac495f621",
		"metadata_copy_revision.go": "61cb6f727099f543089b6a8c86b2d06ed166487c8329a3604593804fb03c3789",
		"metadata_mutation.go":      "04ea707fbf318e1a4ed7f32ccb6b9fae1a78538fbe1474c0da381d51cb61255a",
		"metadata_record_scope.go":  "95b5611960f281ee721253a890f9474e039101ce6ce93e5901571004f7afd59e",
		"read_snapshot.go":          "cc14903369aeacba0b8d30fe19573a6f5924790d2a235ed2c71b57bc654756b6",
		// A matching live team proof still reads membership and coverage inside this call’s own repeatable snapshot.
		"resource_access.go": "54812b87d917357878a7d424a7bd31d00dba77542b2514cd506bba95954f3726",
		// Peer freshness reads only a stamp and immutable project boundary
		// under residency.mu. No source or child object escapes the lock.
		// The shared pinned-reader predicate returns only the prior type check. It rejects writer reuse without passing any reader or data.
		// Legacy project events also compare the immutable unsplit fence in place under the same lock. Only a boolean escapes.
		// The probe also returns its epoch, phase, generation and journal gaps as
		// scalars of the same statement. A pinned reader is still refused first.
		"record_peer_state.go": "e92e67f2a7f07b95ebf6b43731051bc48dc0da6ceff62900d2a566e31d14bc32",
		"epoch_access.go":      "3a90a16ace7b653f6269cef736dd758162ea758d5e754508dc3d3804f771903a",
		// Re-audited for #334: a projects manifest past its header budget
		// selects referenced projects from the same locked source copy, after
		// one SQL read of team default favorites. No new carrier or origin.
		"query_window_metadata.go":    "3a23a96ab6827533a8c54a35f1cf247fca7dcf6ada56fd11f0b08ac7a80cf626",
		"record_selection.go":         "8a06f3d5698699c38f9256fad19b92d3ec13bfca59b84be51bfdf43571c79b69",
		"resource_reads.go":           "74ee300ba338bb6977e4165247126f29eef33812c40b1de4ec9743a7ee69d115",
		"issue_authorization_read.go": "24e6c6b404f5e1c5edac08331ecbffc4842fa2d8c5509de752a62f41e9227ac4",
		// Creation binds only the attempt transaction to the membership and session checks. Failed installs mark the same workspace stale under its residency lock.
		// A missing epoch is distinguished from a removed workspace by a separate identity read before the transaction.
		// Session target IDs are copied by value. Project checks use retained inputs and live team scope. The early session lock reads only the bound actor, token and expiry.
		// The delete binding stores scalar IDs and a credential, never a source.
		// Its session validation uses only the current transaction.
		// The locked deletion rechecks coverage and the stamp together without retaining any borrowed values.
		"issue_delete_point.go":                 "7695adaf6f60d320384d3a958a10cde76f1e21371c96bb74c6135189476f6f9f",
		"issue_create_session.go":               "5f45be3f8ef16fc0fba411c72b2d5647a234424ae4d7b6454a9b0159f260692d",
		"issue_create_read.go":                  "2f3b94c3036cb5e4f0c138dcef6393eb112a3c3b9a7deb0fbc6c722617ada196",
		"issue_record_authorization_release.go": "9f812ba7e907bca285aeefa89ff5cbb08825046d045e469336ebb0bd81c2d64d",
		"issue_update_targets.go":               "e4af948df68e5fe37b427de332641dc51511b1348ba53056e200e45e54b5d01b",
		"account_read.go":                       "a3778caaf862c41e4211c7e0685d0a2797219e96227dfc828b769ae110699512",
		"application_access.go":                 "0230ddd7217a5f116728f81bc8d8f8985a56ce44b263a746465ae3e12b006c13",
		// The record check moved to record_json_check.go. Origins and selections are unchanged.
		"application_task_context_read.go": "0270d3a25c4f951fe57896fa77b5afd242bd02c00a24e6302a28d6f115a24c41",
		"bootstrap_content_walk.go":        "de42066b3c23d0054ef7230bf72a965d0d4e5c8fbc02082b3513a0821069a043",
		"bootstrap_issue_walk.go":          "9c8f1ce6ae3e68c1a5226744227ed655e2794da70bda1f86502ab8b81a84251b",
		// The paged bootstrap's body omission is a projection option of the
		// same source (#309): no new origin, scope filter or carrier.
		// Re-audited: the resident image found before the snapshot is used
		// only when its frames match the snapshot's generation, or after
		// residentImageFrom decodes the changed fields of that generation.
		// Session reads require an exact source or recover within the SQL
		// transaction. Decoration uses its existing owned projection.
		"bootstrap_projection_read.go":   "a686812e89750a6942f1b8b0c7ec52d77703d47f27523acd7d5200a3eb7cbc72",
		"collaboration_document_read.go": "ed7765a054725b8cd30871d46e3c349e4589d531f453fa244ba12c1a366b7c08",
		"collection_snapshot.go":         "3b6eedc2bbe27165879a15cb8c6460c2c5d051a93ed6b220485619016ddfd789",
		"cycle_schedule_write.go":        "fc78be65b23ad81b769d8d7700855a13aa8699c01f464bed434f4ef6e2aac1f9",
		"delivery_context.go":            "073360ffef0aaec0ee6c82c7883902908eca34c22b7dd6a53e29d94f06dfb3e1",
		// Preflight does not borrow callback inputs. Timestamp binding ends before each parser lease is released.
		"desktop_ack_write.go": "db0b43f428e99d0cd59eaef71b37b76b70624ad8ca1a0ad6da68c2a4eaf0ebd7",
		// No new origin, scope filter or carrier.
		// Re-audited: a notification also carries its projectId and the updates
		// it names and its creation, archive and deletion times, read by the same
		// two column reads. An issue also carries its team's id, one more column
		// of its display read. A notification or issue that could not be read is
		// named by its id. No new origin, scope filter or carrier.
		"document_auxiliary_read.go":       "d0ad436927ef68730f5da4fc8bcdbee066623771567ed491bf925d70667f1b15",
		"document_directory_read.go":       "48bbd86540a1e4693ef231e893d17165fe6cf8f44f2f79769b231dc083d83aa5",
		"document_read.go":                 "e1e4dbfb75f5bd25658a9221bf6cb09535973cf0a2e3c7f307179d32e263d31c",
		"general_bootstrap_read.go":        "5f593a4b78928e16ebefc92d6ed146df804aa35b333e23ab4c684d0be3fba3ff",
		"installed_resource_point_read.go": "ccbc120b12add2928c5d86c81e2d95b21e42a70ea56554878b67ff4828f18ef7",
		"issue_authorization_policy.go":    "1580f98f592b2487116dc2114bff158b6e65fdf6ecfb51d5eaf7ec37cfd423e2",
		"issue_authorization_rows.go":      "357fb1859481396162323ba41163fb54a25081b129d95b3e04db746835896ea9",
		// Point writes borrow only same-workspace team policy and recheck the
		// live authority after the snapshot closes. An admitted update reads
		// rows of the request's own snapshot and never the installed source.
		"issue_point_authorization.go": "fd532c18749b97bc78576529255af927d59d2566bceb88b3adbbf3c6d6c366a9",
		// The heartbeat keeps its existing snapshot reader when pinned to this
		// database. Otherwise an owned connection measures the pool acquisition.
		"presence_read_timing.go": "ac8e95ed3557883392921ee12388272a153c06ff57862e6b6997833c16c9846d",
		"issue_facet_read.go":     "98b02b88f014f186111efe99880444e103e3b85b2e8ec94e83e2ce1c197f73af",
		// Refresh precedes the timestamp operation. Each attempt releases its parser lease after unbinding the callback inputs.
		// The target check retains only the journal identity and compares the locked issue before content writes.
		"legacy_discussion_write.go":  "1bc3bd43f6f69220b8c57a120670b7d063b3838a1e23fead16a120d8047b3bda",
		"legacy_event_policy_read.go": "109909ff2174f6cb3aa2b639a41eb003b2547e5c0028294bddaefa9e9c3ad4d5",
		"legacy_import_inputs.go":     "0448187a80aeeb2866c106f8a1cb80dc24def6e660e5a7af4bb2006fc0fbb3d6",
		"native_reads.go":             "7009c118759baaa3a026b543e136a56ffeb9297703a370345a55f8e2fcbe55f9",
		"notification_visibility.go":  "1682d1ffb5b2f8a2bc8cd85d9370c5a1b33a1036a597bc49836faad16c9a223d",
		// Notification lists one row through the read's own snapshot and
		// scope filters, and finishes it like Query.
		// Re-audited for #334: referenced project headers decode from the
		// read's own retained source under the same owner and budget.
		"snapshot_read.go": "93bc0a664a4edc48fd6c0085c32c3c6bd403b96feeec948ea1b8fc3acb86e05b",
		// Resolve compact display IDs within the page snapshot and its byte limit.
		// Selected milestone parents retain only SQL-backed page readers and the original transaction until page completion.
		// One check of a raw row also locates its fields; projection reads those ranges from the same page-owned row. Issue counts are timed.
		"project_directory_query.go": "a731cbf91c5899d6cc8adb61cbe18b1f81aa4898f515e63e621e7de57ca02970",
		// The MCP project reader binds its own SQL transaction for the page
		// and linked-document ACLs. It closes SQL before validating access.
		"project_reads.go": "0849b049c0aa356db6ab94b4294a00b1a96ac7491316653ed0cfb4076185b805",
		// The compatibility projection borrows only a same-workspace snapshot.
		// Split deployments use the snapshot-aware reader even before a local install.
		"directory_reads.go": "ddf120de245606b25c161663df8331c6d676ec1084dafa1632801b216d17f380",
		"../../cmd/server/internal_record_requirements.go": "b216ea9613369b6208974d0dd13a9e289f74a92fbd2f76e9a061e22e2b938fc2",
		"read_leaf_rows.go":              "45c2d9bd63bd19145b8c48771aad80470efa4d75d051449d4b4644a09b50e05f",
		"resource_authorization_read.go": "db26a3e40b0a63ed571e9ac88f76c6f4a5fb56ce10dedfd6f0921200ae8aa6db",
		// A resource directory can replace its installed source with owned
		// frames from its SQL snapshot and retain the caller's handoff rules.
		// Document pages and label or initiative pages retain separate SQL bindings.
		// Each borrows only the request transaction through output validation.
		"resource_directory_read.go": "1b8da79b3313cd0d968c988dfd88eb027a98ce26edcba61d8b7681fb1948e362",
		// Directory authorization shares the same SQL stamp check. It borrows
		// only a matching installed generation, with its own projection owner.
		"resource_policy_memo.go": "e95a7ec91784205199355f663973cf774259417b98db844c6481ca6652bd2f33",
		"resource_read.go":        "f294f2812be384d412595c380591f178bb19e515db6892d7515c64c39482629a",
		"former_members.go":       "793dc57c8beb3c01ebde0a809de973ecfa90e6ddec75ac8a2dc4a633b64534d8",
		"sync_requests.go":        "9457a75a494d3015cb9366cc7de07e492e59173210d372c056bd98b9dbb6b201",
		"team_resource_read.go":   "a09dc2550e478bfb3c411bc7100c57dafa6a3c72162ee1924260cff74acebd92",
		"team_member_request.go":  "1f24fc0d5f549dd4ba7231686be8510c191e3994f068e3bc4b33ba9bff6f9457",
		// The directory uses a matching installed source or recovers owned
		// frames from its SQL snapshot. User pages read SQL until FinishSQL.
		// Re-audited: an unscoped normalized recovery may derive the
		// snapshot's generation from the known publication (the incremental
		// reload's builder, exact at the stamp read in the same tx). A scoped
		// recovery still reads SQL. No new carrier or scope filter.
		"public_directory_read.go": "84e70a58230330d4585704d7afaa0532d48af31f970d4987dcf31b998c7c1f63",
		// The states collection is read from the same pinned installed source
		// and carrier as the other projected collections (issue #275).
		"triage_suggestion_read.go": "613d53e728e81c4e496755ad29ae3d8f68371c74d3ff9101ef79d2b9cecdde73",
		// Issue deletion borrows its own write transaction for policy and issue headers.
		"bounded_issue_lifecycle.go": "598b7d0ba1bc8f475c8dfbc4dcee3e47c1984fbfdd90f16f39471f0aaa9d772e",
		// Attachment visibility binds its owned raw projection only inside its
		// own Project call; the context never reaches request authorization.
		"attachment_visibility_read.go": "afd9a44e5ed2e43fa67f9d85b205ddc7e0893056bacd6d42d546e20e9271035e",
		"issue_read_source.go":          "434b6412f3e6546786feba97a97e5dd5c9c1a726f579949b03bf9d78bf0f9286",
		// Search uses one SQL-only reader for the candidate source, visibility
		// and fill stamp, including canonical-only cache misses. Per-kind
		// readers close before publication. The MySQL batch stays request-local.
		// Select compact lead IDs before pagination without loading user profiles.
		"search_metadata.go": "471e0f74fc19b9df94e291999c33d16dce617218587561873b2ccab31771e4db",
		// Cold-request route: the cold store stays inside its callback.
		"../../cmd/server/oauth_authorized_applications.go": "8a0e9bec2c8ea317de40e3e4872b8587a6930369391d9e70fa7b895c38c94e9a",
		// The issue read owns a SQL transaction and the policy it uses.
		// Sync only borrows the validated request transaction. Cursor rescue runs after releasing the authorized snapshot.
		// The live path masks borrowed labels and only accepts a directory independently verified for this source. Replay still uses the bound source.
		// Live version checks select the critical pool. Sync still calls the snapshot-bound helper directly.
		// A single issue may take its team and absence of grants from its own SQL row. No borrowed data or transaction escapes.
		"event_access.go": "6cfb11ebd92a8ded329a00dc515641197480785abeb493c73711833672348d0c",
		// The event-only marker uses transaction evidence without borrowing a read source.
		"record_journal.go":        "b27eebc3499f9b11b9d4d8f3a4c7ea1617a44b1297272a12abcee6548216443f",
		"sync_changes_snapshot.go": "413309dc9b2fcc5c476e011e5f9064358dc12580222e770648327525cb63f16c",
		// Search reuses only the same policy, transaction and workspace binding.
		// Membership entries use the epoch read by the owner of that transaction.
		"search_metadata_cache.go": "6c4c17f334ecd7b78fab28dfa52b42c5aaf7fb24d6567c9f2579ec2d3ee72447",
		// Both logical and resident-policy installs check the sum on the live pool.
		// The helper masks inherited snapshots and retains only the decision, never the reader.
		// Session creation uses the same expected-source swap as summary writes after commit.
		"logical_publication.go": "ab6a119444029903bc1f56ecee31e7579d6c0e663107fe78f97fed977029e123",
		// The editor binds the membership query to its own SQL snapshot.
		// Its application read belongs to the attempt. Only the epoch
		// accompanies the policy to check the notification directory.
		// It takes the installed copy before the snapshot's first read, copies
		// only project IDs from it and releases it before the callback. A title
		// or text save prepared from a copy taken before the read of its stamp
		// keeps that copy until the request's output is closed. The
		// transaction stays with the attempt. The committed overlay derives its
		// lookup indexes from the source it retains, and that source is
		// released with the installation.
		"document_save_record_fence.go": "45c8fc5790da2ab78c85f99930294a55deabf58bbe354a91d5a7e116d0abd49f",
		// The reader closes before the callback, and only the committed
		// overlay can acquire a retained logical source.
		// Authority exports only workspace ID and epoch for the session handoff.
		// Bind the scalar epoch to the existing reader, workspace and stamp without retaining another source.
		// Stage accounting retains only durations and a fixed source label, never the reader or policy.
		// Issue detail compares the request's existing SQL reader, workspace
		// and stamp. It neither installs nor retains the borrowed snapshot.
		"issue_detail_read.go":   "af1a43a8cf2999555ee7a2fd8d401606bed9292b5b65979bc497073576f6bb26",
		"issue_read_snapshot.go": "382e3f31433ff039920ac04c7c19aeea79cf803a820290679b9ee9b30ef00136",
		// The standalone team query excludes bound readers. Ancestor checks start again in their own transaction.
		"webhook_delivery_read.go": "49f53c4c464c1454cf55d46fc72fc55ae6190af6f9fdc001ecf1dc8ed6ab918a",
		// The viewer join requires the same database, workspace and repeatable snapshot.
		"issue_query_viewer.go": "1d07c541347a0e8ceaace910028391b025c4bf2191a177be79ae00e4ec2e7f68",
		// The review list binds its own SQL reader and owns the policy memo.
		// Only decoded reviews outlive the request.
		"review_list.go": "4a085540dabb337cfc7f121c81628ff2b27feecf58ca4837bf733e913f99a395",
		// Shared views reject inherited SQL readers. The recovery snapshot
		// releases its connection before the live token and privacy check.
		"bounded_views_personal.go": "b10e9cc293ac2c1d55820be85422ebd3dbe143bda551780310e7af7bbb52a46e",
		// Role lookup rejects a conflicting snapshot and returns owned JSON
		// for up to two workspace users without retaining a reader.
		// Use one snapshot for summaries, display users and detail before the live access recheck.
		"record_reads.go":          "a13259b4379805b26cf54a1f8f84674cbec4e0da9d5cc05915f507817369cb12",
		"project_split_display.go": "ad43d0b408bb83c610778c806d29a38e859e748c913f03973ead4e2466919dfd",
		// Split comments and revisions use only the caller's transaction.
		// Reject conflicting snapshot bindings and return decoded values only.
		// Paired headers use the same bound read-only snapshot and owner. The ordinary scope check, body decoding and order validation still apply.
		// The optional page owns SQL row copies until the recovery step ends.
		// Only decoded domain values escape. The same transaction, workspace,
		// child identity, decoder allowance and ordering checks still apply.
		"project_split_read_content.go": "3e975e1f89cbab539fbb248253adf05e45a06fb6c0ea2fb0083dfc21a7e672c5",
		// Binds the supplied transaction to the same workspace and SQL snapshot.
		"project_split_read_parent.go": "81701cd419184eaf2867a5772331a868106091a7db066bcc65e6755819831bae",
		// Binds the supplied transaction to the same workspace and SQL snapshot.
		// The cold page is confined to this repeatable transaction and workspace.
		// The parent count and exact key select a singleton. The existing decoder
		// checks its owner and canonical bytes. Only owned milestones escape.
		"project_split_read_milestones.go": "173d5ce4c7099b94fa2b040ad000baa80f5066ed612fcefa086856d4e7111c04",
		// Binds the supplied transaction to the same workspace and SQL snapshot.
		"project_split_read_authority.go": "17205c06089e80298b1972fb9e04d6a0ab5e4798498bf95cad8e243f5292ea4c",
		// Binds the supplied transaction to the same workspace and SQL snapshot.
		"project_split_read_progress.go": "98cb3bbae0973b528a3164afba849b0dfa1e533acd7db297bc1930c478c8c7bb",
		// Reuse a matching caller transaction or open a private read snapshot.
		// The compact header requires the authorized transaction and retains no reader.
		// Resolve both roles from the same authorized snapshot into independent JSON copies.
		"project_split_detail_compact.go": "7b3963e99eb03f043c0029b937fe9ca836149ab727ba19ae675307d4c598e473",
		"project_split_installed.go":      "19b2b570700cf063b7ec27f649138927ed9d24f25fe207f4dbe42b1cf7b49506",
		// Projection checks borrow only the verifier transaction. No data escapes.
		"project_split_verify_readable.go": "d3238b633be78ba6643feeb9a10a039d4b266d4e3ee586c9b6d6f632db3fb1c0",
		// Progress owns a repeatable SQL snapshot for the project and its
		// policy. Only the paged points survive rollback and live validation.
		"project_progress_read.go": "59d21a2813c32105da1323d9f62a25c67646989371cfe2a05100bb761134dba5",
		// Project resource authorization and final session validation use
		// only the attempt's SQL reader. Neither context escapes to the callback.
		"project_create_fence.go": "69f4fb3bf0bfc3fd9ea44d44ff38e65a59ece8c5652f0abf08956dd9cc20096e",
		// Summary preparation uses the same pinned reader for three session fields. No new borrowed reader is introduced.
		// Only a summary read in the same fixed snapshot reuses the SQL revision. No source ownership or publication changes.
		// The person an agent run acts for is read through the attempt's own
		// transaction, and both policies end with it. No reader is retained.
		"project_resource_fence.go": "d684c5053c16e68cb28142f7239f1e25e31d44840c1394868541044d347166ee",
		// Recipient and chat checks use only the attempt's transaction.
		// The private receiver source owns its pages and is closed before
		// the predicate returns. Only a boolean reaches publication.
		"fenced_webhook.go": "4ea9611c533f4d9d9545acaa88fbc94ce9a36f5b5bacb1c16e51596b7c920f8c",
		// Team settings credential checks use only the writer's SQL reader.
		// The metadata callback never receives that context.
		"team_mutation.go": "ce1c668ab282075aa9db68fc1753c8b5787e0439c2a45f9eb64a8ba0775a4bf3",
		// Borrows policy from the same database and workspace, then returns
		// an owned copy of the viewer and team settings required by the route.
		"legacy_comment_action_read.go": "aaa7405d4c4e7d493a72bde40bd3f575a2ac8aa08274b75998b1f787cbad11ed",
		// Borrows one issue write's policy inputs from the same database and
		// workspace and returns an owned copy of only the named records.
		"legacy_issue_write_authorization.go": "d41b19518097270d1a0e4dd7adcbcd23afb033ebbffc203843d2860147f88223",
		// An issue update reads every input from rows of its own transaction.
		// Only the split project readers are bound to it, inside one call, and
		// their decoded project ends with the attempt. No source is installed.
		"issue_row_inputs.go": "48c6c0dcff20988f6003a46aba2b5e014396bd52d28b114d24c68e8019fd7bab",
	}
	want := map[string]int{
		"document_save_record_fence.go:readSavePrincipal:sql":               1,
		"issue_row_inputs.go:completeProject:sql":                           1,
		"authz_epoch.go:AuthzEpoch:clear":                                   1,
		"general_bootstrap_read.go:ValidateDelivery:clear":                  1,
		"bounded_issue_lifecycle.go:checkAccess:metadata":                   1,
		"issue_read_snapshot.go:BeginIssueReadSnapshot:metadata":            1,
		"issue_read_snapshot.go:BeginIssueReadSnapshot:sql":                 1,
		"read_snapshot.go:BeginWorkspaceRead:metadata":                      2,
		"resource_access.go:resolveAccess:sql":                              1,
		"epoch_access.go:LiveEventContext:clear":                            1,
		"query_window_metadata.go:scaleMetadataAt:metadata":                 1,
		"account_read.go:BeginAccountRead:clear":                            1,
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
		"notification_visibility.go:BeginNotificationVisibilityRead:clear":  1,
		"notification_visibility.go:BeginNotificationVisibilityRead:sql":    1,
		"project_split_installed.go:installedProjectDetail:sql":             1,
		"project_split_verify_readable.go:projectSplitReadableShape:sql":    1,
		"project_progress_read.go:BeginProjectProgressRead:sql":             1,
		"fenced_webhook.go:chatRecipients:sql":                              1,
		"project_create_fence.go:lock:sql":                                  1,
		"issue_delete_point.go:verifySession:sql":                           1,
		"issue_create_session.go:verify:sql":                                1,
		"project_resource_fence.go:authorize:sql":                           1,
		"project_resource_fence.go:lockRegistration:sql":                    1,
		"project_resource_fence.go:lockPolicy:sql":                          1,
		"project_reads.go:InternalProjectPage:sql":                          1,
		"directory_reads.go:ProjectDirectoryMetadata:metadata":              1,
		"point_authorization.go:beginPointAuthorization:sql":                1,
		"point_authorization.go:validatePointRead:clear":                    1,
		"project_detail_read.go:readProjectSnapshot:sql":                    1,
		"project_detail_read.go:validateProjectRead:clear":                  1,
		"project_route_authority.go:projectUpdateReference:sql":             1,
		"snapshot_read.go:snapshotAt:metadata":                              1,
		"read_leaf_rows.go:readLeafBegin:clear":                             1,
		"resource_authorization_read.go:BeginResourceAuthorizationRead:sql": 1,
		"resource_directory_read.go:beginResourceDirectoryRead:sql":         1,
		"public_directory_read.go:ProjectedDirectory:sql":                   1,
		"resource_read.go:BeginResourceRead:sql":                            1,
		"record_reads.go:readRecordBatch:sql":                               1,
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
