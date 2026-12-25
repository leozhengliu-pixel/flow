import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

const read = name => readFileSync(new URL('../' + name, import.meta.url), 'utf8')

test('write guidance distinguishes an unconfirmed commit from a retryable refusal', () => {
  for (const file of ['docs/api.md', 'docs/sdk.md', 'docs/telemetry.md', 'CHANGELOG.md']) {
    const text = read(file)
    assert.ok(text.split('\n\n').some(p => ['write_unconfirmed', '503', 'Retry-After'].every(key => p.includes(key))), file)
  }
})

test('the public API describes the optional retry header and the commit outcome', () => {
  const spec = JSON.parse(read('docs/openapi.json'))
  const unavailable = spec.components.responses.Unavailable
  assert.match(unavailable?.description ?? '', /write_unconfirmed/)
  assert.ok(unavailable.headers['Retry-After'])
  assert.equal(spec.paths['/api/issues'].post.responses['503'].$ref, '#/components/responses/Unavailable')
})

test('the upgrade guide covers the fields counted by the journal', () => {
  const guide = read('docs/bounded-metadata-activation.md')
  const fields = read('api/internal/store/record_fence_capture.go').match(/var fenceableFields = .*?\{(.*?)\}/)[1]
  for (const field of JSON.parse('[' + fields + ']')) assert.ok(guide.includes('`' + field + '`'), field)
})
