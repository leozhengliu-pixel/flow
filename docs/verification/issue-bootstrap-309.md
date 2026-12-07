# Paged issue bootstrap (#309)

The three requests in the issue report took 3.29 to 3.82 s in total, including 2.12 to 2.65 s in projection and 2.73 to 3.35 s to first byte. One spent 1.07 s in read admission. [Issue report](https://github.com/leozhengliu-pixel/flow/issues/309)

## Fixture

`TestLoadPagedIssueBootstrap` uses the registered authenticated HTTP route and a gzip client against a scratch MySQL database. It seeds 12,000 issues, 2,321 projects, 78 documents, 210 trash entries and 400 conversations. Each wave starts 24 readers and three writers together, with eight metadata read slots and 24 SQL connections. One writer changes a project and two change issue titles. The test clears the decoded image before each cold wave, then repeats with the same budget for the warm wave. The resident budget is 256 MiB and the bounded budget is 16 MiB.

The harness reads the server's OTLP stages and image outcomes. `response.first_byte` measures when the handler commits its status. The client independently measures receipt of the first response byte and first decoded body byte. Several requests can share the decode sample from one build.

With a disposable MySQL database configured through `FLOW_TEST_DATABASE_DRIVER` and `FLOW_TEST_DATABASE_URL`, run the harness from `api/`.

```sh
~/.flow-local/heavy.sh env GOMAXPROCS=2 go test -p 1 -tags loadtest ./cmd/server \
  -run '^TestLoadPagedIssueBootstrap$' -v -count=1 -timeout 15m
```

## Measurement Status

The baseline (`8969bbd4e`) and candidate (`835ab880e`) load binaries compiled successfully with the same harness. The shared Docker database slot stayed occupied. The wait for it exited `73` before the MySQL container started. The large MySQL before/after timings and dominant image branch remain unverified. The required `TestScale` runs for both packages on MySQL and PostgreSQL are pending.

A reduced SQLite harness smoke completed all four waves with three successful readers and three successful writers per wave. The resident waves served from an image. The bounded waves recorded image oversize refusals and skipped later builds based on that verdict.

## Reproduced rebuild path

An image build pins its source before decoding. An unrelated commit can install a successor with identical projected frame origins before the build finishes. The old publication path required the original source pointer, so it skipped caching the reusable image. Readers pinned to the successor could decode those frames again. A reader that adopted the successor in its SQL policy snapshot also reopened the snapshot even when the image it already held matched.

The cache now accepts a completed projection across an install when its required frame origins still match. A read can keep its policy snapshot when it adopts the matching installed source. The regression test publishes an image after an omitted-field write, verifies zero additional image builds or field decodes, and compares the number of SQL statements to a read that began on the current source. A projected project change prevents publication of the old image.

The handler sends a 64 KiB JSON prefix after the credential and output checks. It spools the remainder within the existing byte budget and releases the producer before replay. The signed and unsigned gzip tests check the decoded prefix and remaining body. The response matrix checks equivalent output across authorization and projection modes.

## Read gate

The bounded route takes a metadata read slot, skips the legacy projection reservation, and holds the slot through projection and encoding. Requests that arrive with all slots occupied queue on the slot channel. Queue time and slot service time have their own stages. The gate caps the paged route's queue wait at two seconds, with an earlier cutoff when the first-byte deadline requires it. The large MySQL run is needed to quantify slot saturation under the requested concurrency.

## Verification

Commands ran from `api/` through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2`. Both external database variables were unset for SQLite.

| Check | Exit |
| --- | ---: |
| `go test -p 1 -count=1 -timeout=20m -run "$selector" ./cmd/server ./internal/store` with the guard and focused selectors below | 0 |
| `go test -race -p 1 ./internal/store -run '^TestScaleResidentBootstrapPublishesAcrossOmittedRevision$' -count=1 -timeout=10m` | 0 |
| `bash ../scripts/ci/go-test-bounded-activation.sh -timeout 25m` | 0 |
| `go vet -p 1 ./...` | 0 |

The combined SQLite test uses these selectors joined with `|`.

```text
Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep
TestIssueBootstrap|TestResidentImage|TestGeneralBootstrapHTTP|TestCompatibilityBootstrap|TestDetachedBootstrapSendsStatusBeforeBody|TestScale(Bootstrap|IssueBootstrap|ResidentBootstrap|Detached|BHTTPSpool|BSigning|BProductionMiddlewareSignsWithoutSpool|Download|Signing|JSONByteDifferential|CancelledJSON)
```
