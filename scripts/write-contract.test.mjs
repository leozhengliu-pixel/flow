import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

const read = name => readFileSync(new URL('../' + name, import.meta.url), 'utf8')

test('issue choices document the archive rule for both sets', () => {
  const guide = read('docs/api.md')
  for (const kind of ['labels', 'subscribers']) {
    const section = guide.split('## Editing issue ' + kind)[1].split('## ')[0]
    assert.match(section, /archived issue[^.]*unchanged/i)
    assert.doesNotMatch(section, /must be editable and unarchived/)
  }
})

test('issue tools explain which lists they replace', () => {
  const tools = JSON.parse(read('api/cmd/server/flow_mcp_tools.json'))
  const properties = name => tools.find(tool => tool.name === 'mcp__flow.' + name).input_schema.properties
  assert.match(properties('save_issue').labels.description ?? '', /replace.*all.*labels/i)
  assert.match(properties('save_subscription').subscribed.description, /other subscribers/i)
})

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

test('the chat controls describe reply targeting and per-step results', () => {
  const { paths } = JSON.parse(read('docs/openapi.json'))
  const session = '/api/agent/sessions/{id}'
  const stop = paths[session + '/stop'].post
  assert.ok(stop.parameters.some(p => p.in === 'query' && p.name === 'messageId' && !p.required))
  assert.ok(stop.responses[204])
  for (const action of ['undo', 'restore']) {
    const op = paths[session + '/messages/{messageId}/' + action].post
    assert.ok(op['x-flow-internal'])
    assert.ok(op.requestBody.content['application/json'].schema.properties.partIds)
    assert.ok(op.responses[200].content['application/json'].schema.properties.outcomes)
    assert.ok(op.responses[409].content['application/json'].schema.properties.current)
  }
})

test('settings describe conflicts and write-only inputs', () => {
  const { paths } = JSON.parse(read('docs/openapi.json'))
  for (const route of ['/api/identity-providers/{id}/verify', '/api/workflow-runs/{runId}/retry',
    '/api/workspaces/{workspaceKey}/invitations/{invitationId}/resend',
    '/api/workspaces/{workspaceKey}/members/{userId}/suspend', '/api/workspaces/{workspaceKey}/members/{userId}/resume']) {
    assert.ok(paths[route].post.responses[409], route)
  }
  const policy = paths['/api/application-policies'].put
  assert.ok(policy.requestBody.content['application/json'].schema.properties.headers.writeOnly)
  assert.ok(policy.responses[200].content['application/json'].schema.properties.headersSaved)
  assert.ok(paths['/api/coding/environments'].post.requestBody.content['application/json'].schema.properties.secrets.writeOnly)
})

test('write conflicts and temporary failures keep their protocol responses', () => {
  const { paths } = JSON.parse(read('docs/openapi.json'))
  assert.ok(paths['/api/issues/{id}'].patch.responses[409])
  assert.ok(paths['/api/documents/{id}'].patch.responses[409])
  for (const route of ['/oauth/token', '/api/oauth/token']) {
    const response = paths[route].post.responses[503]
    assert.ok(response.headers['Retry-After'])
    assert.ok(response.content['application/json'].schema.properties.error_description)
  }
})

test('resource descriptions explain which links and counts are returned', () => {
  const { paths, components: { schemas } } = JSON.parse(read('docs/openapi.json'))
  assert.match(schemas.IssueLabel.properties.issueCount.description, /omitted.*issue/i)
  assert.match(schemas.InitiativeMutationInput.properties.projectIds.description, /first/i)
  assert.match(paths['/api/releases'].get.description, /visible/i)
  assert.match(read('docs/api.md'), /`result` .*`unconfirmed`/)
})

test('checkpoint and upload clients can distinguish changed data from temporary failures', () => {
  const { paths } = JSON.parse(read('docs/openapi.json'))
  const checkpoint = paths['/api/documents/{id}/checkpoint'].patch.responses
  for (const code of [202, 409, 422, 503]) assert.ok(checkpoint[code], String(code))
  assert.ok(paths['/api/files/uploads/{token}'].put.responses[409])
  const scim = paths['/scim/v2/{workspace}/Users/{id}'].patch.responses
  assert.ok(scim[503])
  assert.match(read('docs/document-checkpoints.md'), /write_unconfirmed/)
})

test('workers and workflow clients can distinguish a claim attempt from a workflow retry', () => {
  const { paths, components } = JSON.parse(read('docs/openapi.json'))
  const heartbeat = paths['/internal/agent-runtime/runs/{id}/heartbeat'].post
  assert.ok(heartbeat.parameters.some(p => p.$ref === '#/components/parameters/runAttempt'))
  assert.equal(components.parameters.runAttempt.name, 'Flow-Run-Attempt')
  assert.ok(heartbeat.responses[409])
  assert.ok(heartbeat.responses[503])
  const output = paths['/api/workflow-runs/{runId}/retry'].post.responses[202].content['application/json'].schema.properties.output
  assert.equal(output.properties.occurrenceAttempt.type, 'string')
  assert.equal(output.properties.occurrenceId.type, 'string')
  const notifications = paths['/api/notifications'].get.responses[200].content['application/json'].schema.properties.notifications
  assert.equal(notifications.items.properties.scheduleArchive.type, 'boolean')
})

test('draft listing stays internal to the web app', () => {
  const operation = JSON.parse(read('docs/openapi.json')).paths['/api/drafts'].get
  assert.equal(operation['x-flow-internal'], true)
  assert.ok(!operation['x-flow-typed'])
  assert.doesNotMatch(read('sdk/typescript/src/generated/operations.ts'), /method: "GET", path: "\/api\/drafts"/)
})
