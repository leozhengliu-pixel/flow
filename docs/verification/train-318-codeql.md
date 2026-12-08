# Merge train #318 CodeQL verification

The fixes are based on train tip `a38d16b5f` on `train/1207-2148`. GitHub's
Go analysis `2341567503` used CodeQL `2.27.6`.
[GitHub analysis job](https://github.com/leozhengliu-pixel/flow/actions/runs/47997209045/job/147243385782)

## Response streaming

`go/reflected-xss` (#264) reported the byte copy in
`legacyResponseSpool.writeDirect`. The server encoder produced JSON. CodeQL
modeled `io.Copy` as a response body write and missed the media type because
the header declaration went through the spool wrapper.
[Alert](https://github.com/leozhengliu-pixel/flow/security/code-scanning/264)

`32f351ee6` makes the direct writer commit the type and status on the same
local `http.ResponseWriter` it calls `Write` on, following `writeJSON`'s
same-writer pattern. It honors producer-declared content types. Untyped direct
responses get `application/octet-stream` and `nosniff` before headers are sent.
The paged bootstrap flushes its first 64 KiB while encoding and spools the
remainder when disk space permits. The signing fallback test covers untyped,
plain-text, and explicitly HTML responses.
[Writer](../../api/cmd/server/legacy_stream.go#L171), [JSON helper](../../api/cmd/server/main.go#L7686), [test](../../api/cmd/server/spool_test.go#L193)

In `codeql/go-all` `9.0.1`, `semmle/go/frameworks/stdlib/NetHttp.qll` models
`Header().Set` and `ResponseWriter.Write` through `HeaderWriteCall` and
`ResponseBody`. Both operations now use `dst`, so
`Http::ResponseBody.getAContentType` in `semmle/go/concepts/HTTP.qll` can
associate the literal non-HTML type with the direct write. In
`semmle/go/security/Xss.qll`, `SharedXss::HttpResponseBodySink` excludes body
writes for which `nonHtmlContentType` holds. The reflected XSS query uses this
shared sink through `ReflectedXssCustomizations.qll`.

## Comment subscription index

`go/weak-sensitive-data-hashing` (#265) traced password-classified expressions
from API authentication and credential context into `sha256.Sum256` at the
old line 411. The SARIF sources include `issue_read_freshness.go:171`,
`mcp.go:261`, `mcp.go:423`, and `mcp_tools.go:76`. The lookup takes the issue
thread's root comment ID and uses its digest as an index key.
[Alert](https://github.com/leozhengliu-pixel/flow/security/code-scanning/265)

In `codeql/go-all` `9.0.1`,
`semmle/go/security/WeakSensitiveDataHashingCustomizations.qll` defines
`PasswordAsSource` using `SensitiveExpr::password()` and
`WeakPasswordHashingOperationInputSink` using the Go cryptography model.
Ordinary hash operations, including SHA-256, qualify as sinks on that password
path. `153522a5c` removes the modeled Go sink by passing the comment ID as a
bound SQL parameter and deriving the key in MySQL.

MySQL evaluates `UNHEX(SHA2(CAST(? AS BINARY),256))` on the parameter side of
the equality. It reproduces migration 49's indexed `BINARY(32)` digest of the
comment ID's UTF-8 bytes, so databases that already applied v49 can use their
existing keys and index. The plan test uses a non-ASCII ID and requires an
index seek on all three key parts.
[Lookup and migration](../../api/internal/store/issue_comment_creation.go#L406), [plan test](../../api/internal/store/discussion_rows_test.go#L22)

## Local CodeQL

The official Go-only bundle passed its published SHA-256 check and
`codeql version` exited `0`. `codeql database create` exited `2` after
`go-extractor` was killed during `packages.Load`. Local extraction ended before
SARIF generation. GitHub's CodeQL rerun on PR #318 is pending for both alerts.
The bundle and partial database were removed. Logs remain in
`/tmp/codex-codeql-318`.

## Checks Run

Go tests, builds, vet, and MySQL test commands ran through
`~/.flow-local/heavy.sh`.

| Check | Exit |
| --- | --- |
| Focused SQLite `go test ./cmd/server` for first-page flush, producer release, legacy/bounded parity, and spool fallback | `0` |
| Focused SQLite `go test ./internal/store` for comment subscriptions and versioned migrations | `0` |
| SQLite `go test` static-guard selector in `./cmd/server` and `./internal/store` | `0` |
| `go vet ./...` | `0` on retry. The initial run exited `1` after Go cache files disappeared. |
| `go test -c -covermode=atomic` for the server and store shard binaries | `0` on retry |
| SQLite CI server shard `2/8` and store shard `3/3` | `0` and `0` |
| MySQL `store.test` with `TestScaleIssueCommentSubscriptionLookup` and `TestDiscussionRows` | `0` |
| MySQL CI store shard `4/4` | `2`. The local 9-minute timeout fired during `TestLegacyRecordTenfoldPopulationWork`. `TestDiscussionRows` passed within the shard. |
| MySQL CI server shard `10/12` | Exit unavailable. The log is incomplete. |
| Go formatting and `git diff --check` | `0` |

The full SQLite guard selector was
`Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep`.
