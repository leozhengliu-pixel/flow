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
	// SQLite editor save admission owns only workspace keys and waiters.
	// A test observer of a statement's written bytes reads only the count.
	// WAL search routing runs after an inherited reader check. It selects a
	// pool for store-owned reads without binding workspace metadata.
	// Sharing DSN parsing with offline maintenance adds no snapshot carrier.
	// Post-commit event numbering shares the context but owns no document write.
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
	// write context. The writers compare it
	// with a scalar read in their own transaction. The links themselves change
	// in the data the mutation owns.
	// A team's move and creation, and a new membership, read the parent teams'
	// settings and the caller's roles with their own transaction and keep only
	// these values until it ends.
	contracts := map[string]string{
		// SQL-reader borrower only: it never binds or edits snapshot metadata.
		"workflow_run_write.go": "d918540e782a3d0c9906ff504d286fe96f44b9826bb718f68ac525719dbc1910",
		"issue_records.go":      "7bbc9ef2e7d50997dd5bb6fe83456fd713731b5f3caf1977bfbd28400452721c",
		"issue_query.go":        "6dadaae4de4537374edd547942ade59c6a60f45755c5084177e712fa17c6cfa6",
		// Reads the actor index only for the authorized page's IDs.
		"issue_activity_read.go": "8f427d6ec214d12377fd8d53364c2e8ef21724bbed0c5ead92e62cb6ac084bac",
		// Bootstrap bodies reuse the outline's snapshot only for the same
		// database and workspace; the IDs come from the authorized outline.
		"issue_scan.go": "a85513a3b40e6ee81f594607c09e3ae1034210be54ad7756dd5123c2ed4ed646",
		// The result cache only checks for a borrowed snapshot to bypass Redis.
		"shared_result_cache.go": "a8b3776efb34fe28b10957fe5e9e29f064bf2965809262760d29bfa07351afb3",
		// Document detail recovers stale selection from its SQL snapshot, borrowing when available.
		"document_detail_read.go": "a064ff6516505a5346da18f4785c27ff7343f375d76415a09a256015f889d1b5",
		// Point authorization owns and releases its recovery snapshot before
		// handing off the retained source and principal. Validation reads live.
		"point_authorization.go": "e576511be26e3f0bf8baaeeee7f1cd647259e9e0795dd4fdbb68eea826cd6024",
		// Update diff checks own a repeatable read for the explicitly named
		// reference. Only the authorization result survives the rollback.
		// A cold update source may come from a concurrent request's build;
		// it is keyed by the metadata revision of this request's snapshot,
		// the route reference and the selected headers, never the principal.
		"project_route_authority.go": "fabfbaffd47077a2c4e8a3ac07efe8a01d1e7028ef4fd2fa7ba8216f40d7c4dc",
		// Project detail borrows only a matching SQL reader and clears it for
		// live compatibility validation. The handoff carries the owned detail
		// and scalar proof. Snapshot policy callbacks are cleared before return.
		"project_detail_read.go":                 "a03706a760b419a0e3a3777c2ecfe328d1f4a4708f84c0872b78d6367d7831a0",
		"auth.go":                                "b33cd5ca03f8d50a8a09007a01161df42310b8751bb5754568cba14cbb19cb69",
		"team_default_favorites.go":              "b95d2818c14457c3c357a77ccf88116567263cd4b55a54a11b2755fbe9acf695",
		"snapshot_buffers.go":                    "fbe25f3f8bb4d94d71cbb83b504021b8556ba7d904dcf67c3d14d3347cc570c0",
		"snapshot_clone.go":                      "bcfe5ca7e770e749bddbd8969eb2efdcf3f321ebf2ed1936c617887092faf271",
		"../../cmd/server/advanced_features.go":  "4365112b2d2609065b96b87467822f430ba47e3541b3b1093326969d74826054",
		"../../cmd/server/loop_settings.go":      "0ba113d212c8ec1821641ec5c8f2b9aa2d70cc209c011f6c8735f808ec8558c7",
		"../../cmd/server/main.go":               "b6315641e7ec89b454165e8081ffa20619b1ff99ee79b37a48b9630a82aa489a",
		"../../cmd/server/notification_state.go": "4138d523953553f06faf7930e9162a45ef943c6de4345a3a8ce9127e3ec41e9d",
		"../../cmd/server/personal_data.go":      "c52e659da1572243bd182b96fd147074b11ed6ee2785e6aff34a7073230c9b54",
		"../../cmd/server/cold_dispatch.go":      "de00d735cbaf6591548901dcd880ffc7c1a0b41de10ea5103fe532675220fb8a",
		// Background comment-action generator: borrows the issue bootstrap
		// projection for its own run; never reaches request authorization.
		"../../cmd/server/comment_action_writes.go": "5e91ec4b24eadba1376c93e62ee3e0bfd7ffaef9b146f5528987b6af07c5b0b6",
		"../../cmd/server/general_bootstrap.go":     "66e11178fd59da25a719369681091ed836e4980b009d765fc8fdacd9aab04508",
		// The bootstrap batch publishes only the encoded body and delivery
		// stamps, after the owned read and its SQL snapshot have closed.
		// Leaving bodies out (#309) clones the read's project and document
		// slices before clearing them, so the borrowed image is never written.
		// A bounded read is asked to leave them out of its own projection
		// (a context flag only; no new source, scope filter or carrier).
		"../../cmd/server/issue_bootstrap_stream.go": "57983101c6154328269825e5f1e60fa590f62be73e4933471fe4b85a18a0d22b",
		"../../cmd/server/issue_create_targets.go":   "c8388a8f95c5cfb9c8d9771677cc490af631738391bdb5766b2dc1e3ca78218b",
		// Create policy keeps its installed generation and projection under the returned release.
		"issue_create_policy.go": "116fb1896a77fd4867edebbb7e66eaf1ca65f42c9d4800dab910db0651ecacb4",
		// A point PATCH refreshes from the outer context after the failed read closes.
		"../../cmd/server/issue_record_authorization_read.go": "d311eae85ba49281556135427538e84e18d8bda6065b836e3a2a54e94ae61a70",
		"../../cmd/server/issue_update_targets.go":            "9fcac2945c623d8824262201006ba806f9cbcb28c117c8bd020c45bfca7ab673",
		"../../cmd/server/triage_suggestions.go":              "0f7a4536168d55fce0f99108167549aaffc8202e1bf468f09b27f34f8b10d063",
		"../../cmd/server/settings_features.go":               "c860866b70819ba9deeaab344bdc07ef9bef3aeb89dae51fea0691b4d3dba034",
		"authz_epoch.go":                                      "773419b1b3789c03a7f211362417a2155b3344aadb637001336a1034f184bc77",
		"content_records.go":                                  "4ad2a35105f7ee1c1b5712ba146ddd4d93b63da6d085a6106ef74bcce65cad28",
		"database.go":                                         "c72288054e7e91a99f035b2deaceaad869deed0d20bace2ac4cb36cf9f883192",
		"issue_access_metadata.go":                            "71db28ad3a29958bc2bd2ccfbd4b743dbfdbea62b44878d1d59c3c3d7fa9ee13",
		"metadata_decode.go":                                  "7ca68383fe28653b0c742f2148ee24df546ca316c66fde21a207e04cec3c402d",
		"metadata_delta.go":                                   "8f37beba9fe0d11948ddced8c29ab457ac59feb44b7fce4b8ec7f385fc4506c1",
		"metadata_copy_revision.go":                           "266d1711d5a5fe2d1639ac70c2fbaa3305b2387b6f7f1cdb657ebdbe7274e078",
		"metadata_mutation.go":                                "905159711c2de3b893acda444fe8e95f8ca19e8651b6600fd8c2311b3d441f4d",
		"metadata_record_scope.go":                            "dcd4cd515740832caf2e9f25434b7fdc81e181114e51da92e6bce97b25d9407c",
		"read_snapshot.go":                                    "cc14903369aeacba0b8d30fe19573a6f5924790d2a235ed2c71b57bc654756b6",
		"resource_access.go":                                  "ac48d542a5824d64e8a7102aef7777936b90b72c161f4fa3e5e52a14e0d96f4a",
		"record_peer_state.go":                                "aabfdf46597e6f84410c9eb70367cc7d3bde01ac0dcd3510b761d8c7feaa173e",
		"epoch_access.go":                                     "3a90a16ace7b653f6269cef736dd758162ea758d5e754508dc3d3804f771903a",
		// Re-audited for #334: a projects manifest past its header budget
		// selects referenced projects from the same locked source copy, after
		// one SQL read of team default favorites. No new carrier or origin.
		"query_window_metadata.go":              "3a23a96ab6827533a8c54a35f1cf247fca7dcf6ada56fd11f0b08ac7a80cf626",
		"record_selection.go":                   "8a06f3d5698699c38f9256fad19b92d3ec13bfca59b84be51bfdf43571c79b69",
		"resource_reads.go":                     "74ee300ba338bb6977e4165247126f29eef33812c40b1de4ec9743a7ee69d115",
		"issue_authorization_read.go":           "84757706e36bbdedcaee67e5744c7fd79b24707d27b5eb0e5c2e6b09f60b65cc",
		"issue_create_read.go":                  "2f3b94c3036cb5e4f0c138dcef6393eb112a3c3b9a7deb0fbc6c722617ada196",
		"issue_record_authorization_release.go": "9f812ba7e907bca285aeefa89ff5cbb08825046d045e469336ebb0bd81c2d64d",
		"issue_update_targets.go":               "6f8158f72b939dadc5a948dbc759a5c59e6243977ec7457ef2b0a21c37e13814",
		"account_read.go":                       "a3778caaf862c41e4211c7e0685d0a2797219e96227dfc828b769ae110699512",
		"application_access.go":                 "e0e1cdb0a17841655f17f93590c572d71925e98711f10a9ca4adfcc54960d4cf",
		// The record check moved to record_json_check.go. Origins and selections are unchanged.
		"application_task_context_read.go": "0270d3a25c4f951fe57896fa77b5afd242bd02c00a24e6302a28d6f115a24c41",
		"bootstrap_content_walk.go":        "de42066b3c23d0054ef7230bf72a965d0d4e5c8fbc02082b3513a0821069a043",
		"bootstrap_issue_walk.go":          "9c8f1ce6ae3e68c1a5226744227ed655e2794da70bda1f86502ab8b81a84251b",
		// The paged bootstrap's body omission is a projection option of the
		// same source (#309): no new origin, scope filter or carrier.
		// Re-audited: the resident image found before the snapshot is used
		// only when its frames match the snapshot's generation, or after
		// residentImageFrom decodes the changed fields of that generation.
		// No new origin, scope filter or carrier.
		"bootstrap_projection_read.go":   "d2d2be57f329ff23e7ebd6a2bc53bfe368bc624faf42bf18d718344f14814ec0",
		"collaboration_document_read.go": "ed7765a054725b8cd30871d46e3c349e4589d531f453fa244ba12c1a366b7c08",
		"collection_snapshot.go":         "3b6eedc2bbe27165879a15cb8c6460c2c5d051a93ed6b220485619016ddfd789",
		"cycle_schedule_write.go":        "ddd1ebc07ce3ee1404aa8fa631d23e0401d2c7ea158c3cd330f0777cd7a47a21",
		// Re-audited: a notification also carries its projectId and the updates
		// it names and its creation, archive and deletion times, read by the same
		// two column reads. An issue also carries its team's id, one more column
		// of its display read. A notification or issue that could not be read is
		// named by its id. No new origin, scope filter or carrier.
		"delivery_context.go":              "073360ffef0aaec0ee6c82c7883902908eca34c22b7dd6a53e29d94f06dfb3e1",
		"desktop_ack_write.go":             "648ddb81d533fc6b472999d5e07eba9b2f494ae72b9633ac97fbcec4e79607ad",
		"document_auxiliary_read.go":       "d0ad436927ef68730f5da4fc8bcdbee066623771567ed491bf925d70667f1b15",
		"document_directory_read.go":       "943ec82afbed8c4e6900d16b76beb22aa765a3e0c9029f5abe4dd5c0b115af26",
		"document_read.go":                 "e1e4dbfb75f5bd25658a9221bf6cb09535973cf0a2e3c7f307179d32e263d31c",
		"general_bootstrap_read.go":        "5f593a4b78928e16ebefc92d6ed146df804aa35b333e23ab4c684d0be3fba3ff",
		"installed_resource_point_read.go": "552c7a491378a72c00de202b0ead97b7f946884ac79e6922c9aac764701eabaf",
		"issue_authorization_policy.go":    "c66e70c912e84061ef7ebafb6d11213bcad9bc895caa6cd5b6c77c2a3bba3e69",
		"issue_authorization_rows.go":      "357fb1859481396162323ba41163fb54a25081b129d95b3e04db746835896ea9",
		// Point writes borrow only same-workspace team policy and recheck the
		// live authority after the snapshot closes.
		"issue_point_authorization.go": "b3c15a72b7d379f2d874e31bcb8a9452bbc3b2f63401a3bcf13e19b61e93e33c",
		// The heartbeat keeps its existing snapshot reader when pinned to this
		// database. Otherwise an owned connection measures the pool acquisition.
		"presence_read_timing.go":     "ac8e95ed3557883392921ee12388272a153c06ff57862e6b6997833c16c9846d",
		"issue_facet_read.go":         "98b02b88f014f186111efe99880444e103e3b85b2e8ec94e83e2ce1c197f73af",
		"legacy_discussion_write.go":  "55473e2af1e5e010664041b3b349d945e27d9bcf41228f467f27ec7e254377f7",
		"legacy_event_policy_read.go": "109909ff2174f6cb3aa2b639a41eb003b2547e5c0028294bddaefa9e9c3ad4d5",
		"legacy_import_inputs.go":     "0448187a80aeeb2866c106f8a1cb80dc24def6e660e5a7af4bb2006fc0fbb3d6",
		"native_reads.go":             "49cf50ee1b6ffa13c8be9f8257dba853b3a073ca48efa3f217d8f5de1b54fbda",
		// Notification lists one row through the read's own snapshot and
		// scope filters, and finishes it like Query.
		"notification_visibility.go": "1682d1ffb5b2f8a2bc8cd85d9370c5a1b33a1036a597bc49836faad16c9a223d",
		// Re-audited for #334: referenced project headers decode from the
		// read's own retained source under the same owner and budget.
		"snapshot_read.go": "93bc0a664a4edc48fd6c0085c32c3c6bd403b96feeec948ea1b8fc3acb86e05b",
		// One check of a raw row also locates its fields; projection reads those ranges from the same page-owned row. Issue counts are timed.
		"project_directory_query.go": "97d4eec505c17bb85632e051b12322864020639bbf4417ac71c2ab27b46ff15c",
		// The MCP project reader binds its own SQL transaction for the page
		// and linked-document ACLs. It closes SQL before validating access.
		"project_reads.go": "0849b049c0aa356db6ab94b4294a00b1a96ac7491316653ed0cfb4076185b805",
		// The compatibility projection borrows only a same-workspace snapshot.
		"directory_reads.go": "52b8034c947e394339cd6309d488b363ba1976490d5da93441875c533faafc02",
		"../../cmd/server/internal_record_requirements.go": "67841d4184be9746ab20e02120ffdd41437bb21476c12f13a3ce20372793e073",
		"read_leaf_rows.go":              "45c2d9bd63bd19145b8c48771aad80470efa4d75d051449d4b4644a09b50e05f",
		"resource_authorization_read.go": "497c488e0a52c65662f60aef9c7972481af69368fd30f62eff54f36ed5466339",
		// A resource directory can replace its installed source with owned
		// frames from its SQL snapshot and retain the caller's handoff rules.
		"resource_directory_read.go": "a516844446e9abbe5960cb8f9e27504273292d36ece03bcd6b492d0b7111c7fa",
		// Directory authorization shares the same SQL stamp check. It borrows
		// only a matching installed generation, with its own projection owner.
		"resource_policy_memo.go": "40982d79445f467a188ba9a15a6d76c4ea97fdfa1d975b9994b6c7f8528838f1",
		"resource_read.go":        "6d32f884e86e41f9574d25c11f40331dfb9d5e8168a6ebd0933133bb9536c67c",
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
		"public_directory_read.go": "2e8c7ebfbe8120d54548442e896a07eea5812d165652780061a9a4be69521d09",
		// The states collection is read from the same pinned installed source
		// and carrier as the other projected collections (issue #275).
		"triage_suggestion_read.go": "613d53e728e81c4e496755ad29ae3d8f68371c74d3ff9101ef79d2b9cecdde73",
		// Issue deletion borrows its own write transaction for policy and issue headers.
		"bounded_issue_lifecycle.go": "d8eb814807e9c684f232f53409fb149324086c68470f0272b46b189ae15f6ac1",
		// Attachment visibility binds its owned raw projection only inside its
		// own Project call; the context never reaches request authorization.
		"attachment_visibility_read.go": "afd9a44e5ed2e43fa67f9d85b205ddc7e0893056bacd6d42d546e20e9271035e",
		"issue_read_source.go":          "434b6412f3e6546786feba97a97e5dd5c9c1a726f579949b03bf9d78bf0f9286",
		// Search binds its local SQL reader for bounded candidates and catalog coverage.
		// Batched visibility uses that reader and retains only selected results.
		"search_metadata.go": "651195470a3d51e51815e2cc490a54fc5d566f0bd1e474a5ca1e574df179e4f7",
		// Cold-request route: the cold store stays inside its callback.
		"../../cmd/server/oauth_authorized_applications.go": "8a0e9bec2c8ea317de40e3e4872b8587a6930369391d9e70fa7b895c38c94e9a",
		// The issue read owns a SQL transaction and the policy it uses.
		"issue_read_snapshot.go": "13cae7fbe50f86fd6f36302adfeb909a0277ea3af6a0b03c3330b974d27c3414",
		// The standalone team query excludes bound readers. Ancestor checks start again in their own transaction.
		"webhook_delivery_read.go": "e137ca57f3443b7ee1b04598bf3fa71283765e181e39fcf3f1cec5b3ee1853df",
		// The viewer join checks the issue snapshot, database and workspace. It returns owned profile and membership values.
		"issue_query_viewer.go": "018f3e34c178e5107a6746e0b68c36f91d6386b5a74b52b2a22a830015ede7e7",
		// The review list binds its own SQL reader and owns the policy memo.
		// Only decoded reviews outlive the request.
		"review_list.go": "4a085540dabb337cfc7f121c81628ff2b27feecf58ca4837bf733e913f99a395",
		// Shared views reject inherited SQL readers. The recovery snapshot
		// releases its connection before the live token and privacy check.
		"bounded_views_personal.go": "8b250d491377bb8d20b8f530c8a2146927eb0c96600426c411760a88cc81e3f6",
		// Progress owns a repeatable SQL snapshot for the project and its
		// policy. Only the paged points survive rollback and live validation.
		"project_progress_read.go": "5d2bd375a1495cbbc3aa6c2be1846de311b080ceeecf4f84ef8483ce3dcf7930",
		// Team settings credential checks use only the writer's SQL reader.
		// The metadata callback never receives that context.
		"team_mutation.go": "def08f689f2e173fe80c83dcaee3c08eafa32b52bb2924f0cf53544a521764c4",
		// Borrows policy from the same database and workspace, then returns
		// an owned copy of the viewer and team settings required by the route.
		"legacy_comment_action_read.go": "aaa7405d4c4e7d493a72bde40bd3f575a2ac8aa08274b75998b1f787cbad11ed",
		// Borrows one issue write's policy inputs from the same database and
		// workspace and returns an owned copy of only the named records.
		"legacy_issue_write_authorization.go": "d41b19518097270d1a0e4dd7adcbcd23afb033ebbffc203843d2860147f88223",
	}
	want := map[string]int{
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
		"native_reads.go:readResidentResourcePolicy:sql":                    1,
		"notification_visibility.go:BeginNotificationVisibilityRead:clear":  1,
		"notification_visibility.go:BeginNotificationVisibilityRead:sql":    1,
		"project_progress_read.go:BeginProjectProgressRead:sql":             1,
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
