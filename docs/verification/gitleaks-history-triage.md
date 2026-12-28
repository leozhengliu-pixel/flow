# Weekly secret scan triage

Reviewed all 134 findings from the December 7, 2026 scheduled Security run. Of
those, 71 were reachable from main and 63 came from other fetched refs.
[Security job 146680159964](https://github.com/leozhengliu-pixel/flow/actions/runs/47834059491/job/146680159964)

| Class | Findings | Evidence |
| --- | ---: | --- |
| (a) Test fixtures and synthetic matches | 131 | 130 test fixtures, including local IDs, mock credentials, a digest pin, a WebP image and a signing-key placeholder. One match was a Go field selector in a numeric bounds check. |
| (b) Documentation placeholders | 3 | The scanner matched terms in the `reason` fields of connector and webhook inventory entries. |
| (c) Potential credentials | 0 | No findings require owner review for rotation. |

## Potential credentials

None.

## Historical baseline

Each reviewed entry has a commit, file, rule and starting line. New commits at
the same locations are eligible for detection by the same rules.
[.gitleaksignore](../../.gitleaksignore)

- `fd54018aed9f65263f9690dc17258bd623cd3155:api/cmd/server/reviews_api_test.go:generic-api-key:41` uses a short GitLab token fixture with a sample host in an in-process integration request. Its payload has 11 characters after the provider prefix.
- `06549f46979fd4a434869034a67e70f6681e9679:web/src/components/settings/personal-settings.test.tsx:private-key:216` uses the same placeholder in the signing-key form and its mocked request assertion. The decoded OpenSSH body is three bytes and `ssh-keygen` rejected it.
- `2bf654bee29a5acf6d15a3317cf04e3a464a01a4:api/internal/store/scale_p21_legacy_content_image.go:generic-api-key:275` matches a numeric field selector used to validate a staged row's byte count.
- `fbb944bf24f37a8814e800fc171180a4eccf5aa5:api/cmd/server/mixed_collation_test.go:generic-api-key:63` matches a map of table names to the MySQL collations a test expects. Reviewed on 2026-12-28 after the scheduled scan reported it.

## Local verification

Used Gitleaks v8.24.3, the version in the scheduled job. The Linux x64 archive
matched the SHA-256 checksum in the official release manifest.
[Gitleaks v8.24.3 release](https://github.com/gitleaks/gitleaks/releases/tag/v8.24.3)

The local scan used the full histories of 59 origin branches and two tags, with
main at `8969bbd4e6cec4e02e9501ec359b61d32323b7b2`. Both runs used the repository's
`.gitleaks.toml` and the action's default Git history scope.

| Check | Commits scanned | Findings | Exit |
| --- | ---: | ---: | ---: |
| `gitleaks detect --redact=100 --exit-code=2` before the baseline | 3,196 | 134, matching the CI artifact fingerprint for fingerprint | 2 |
| `gitleaks detect --redact=100 --exit-code=2` with the baseline | 3,196 | 0 | 0 |
| `scripts/ci/check-gitleaks.sh` | | A newly staged key at the historical Go path and line triggered `generic-api-key` | 0 |
