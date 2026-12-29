import { execFileSync } from 'node:child_process'
import { readFile, readdir, writeFile } from 'node:fs/promises'
import path from 'node:path'
import process from 'node:process'

// Builds docs/openapi.json (OpenAPI 3.1):
// - the route inventory, scanned from every mux.Handle/HandleFunc in api/cmd/server;
// - typed operations and component schemas for the public contract, reflected
//   from the Go types by `go run ./cmd/openapi-schema` (api/internal/publicapi);
// - shared error, pagination and rate-limit components and security schemes.
// `--check` fails when the committed file is stale.

const root = path.resolve(import.meta.dirname, '..')
const apiDir = path.join(root, 'api')
const serverDir = path.join(apiDir, 'cmd/server')
const outputPath = path.join(root, 'docs/openapi.json')
const webCreateRoutesPath = path.join(root, 'web/src/lib/api-create-routes.generated.ts')
const packageJSON = JSON.parse(await readFile(path.join(root, 'web/package.json'), 'utf8'))
const routes = []

for (const entry of await readdir(serverDir, { withFileTypes: true })) {
  if (!entry.isFile() || !entry.name.endsWith('.go') || entry.name.endsWith('_test.go')) continue
  const source = await readFile(path.join(serverDir, entry.name), 'utf8')
  for (const match of source.matchAll(/mux\.Handle(?:Func)?\(\s*"([A-Z]+)\s+([^"?]+)(?:\?[^" ]*)?"/g)) {
    routes.push({ method: match[1].toLowerCase(), routePath: match[2], source: entry.name })
  }
}

const contract = JSON.parse(execFileSync('go', ['run', './cmd/openapi-schema'], { cwd: apiDir, encoding: 'utf8', maxBuffer: 64 << 20, env: { ...process.env, GOFLAGS: process.env.GOFLAGS ?? '' } }))

for (const key of ['addedLabelIds', 'removedLabelIds', 'addedSubscriberIds', 'removedSubscriberIds']) contract.schemas.IssueUpdateInput.properties[key] = { items: { type: 'string' }, type: 'array' }
for (const key of ['clearLabels', 'clearSubscribers']) contract.schemas.IssueUpdateInput.properties[key] = { const: true, type: 'boolean' }
const errorResponse = { $ref: '#/components/responses/Error' }
const internalRoutes = new Set(contract.internalRoutes)
const untypedRoutes = []
routes.sort((left, right) => left.routePath.localeCompare(right.routePath) || left.method.localeCompare(right.method))
const paths = {}
for (const route of routes) {
  const operations = paths[route.routePath] ??= {}
  if (operations[route.method]) continue
  const typed = contract.operations[`${route.method} ${route.routePath}`]
  if (typed) {
    const responses = { ...typed.responses, 503: { $ref: '#/components/responses/Unavailable' } }
    operations[route.method] = { ...typed, responses, 'x-flow-source': route.source }
    continue
  }
  const parameters = [...route.routePath.matchAll(/\{([^}]+)\}/g)].map(match => ({ name: match[1], in: 'path', required: true, schema: { type: 'string' } }))
  if (route.routePath === '/api/realtime/events' && route.method === 'get') {
    parameters.push({ name: 'workspaceId', in: 'query', description: 'The ID of the loaded workspace. A different workspace at this address returns 404.', schema: { type: 'string' } })
  }
  if (!internalRoutes.has(`${route.method.toUpperCase()} ${route.routePath}`)) {
    untypedRoutes.push(`${route.method.toUpperCase()} ${route.routePath}`)
  }
  operations[route.method] = {
    operationId: operationID(route.method, route.routePath),
    tags: [routeTag(route.routePath)],
    summary: `${route.method.toUpperCase()} ${route.routePath}`,
    description: 'Internal route of the Flow web app and administration. It is not part of the typed public contract and may change without notice.',
    ...(parameters.length ? { parameters } : {}),
    responses: {
      '2XX': {
        description: 'Success. The response is not described by this document.',
        content: { 'application/json': { schema: {} } },
      },
      default: errorResponse,
    },
    'x-flow-internal': true,
    'x-flow-source': route.source,
  }
}
if (untypedRoutes.length) {
  console.error(`Routes without a contract that are not declared internal (add an Operation in api/internal/publicapi/contract.go or list them in internal_routes.go):\n${untypedRoutes.map(route => `  ${route}`).join('\n')}`)
  process.exit(1)
}
for (const key of Object.keys(contract.operations)) {
  const [method, routePath] = key.split(' ')
  if (!paths[routePath]?.[method]) {
    console.error(`publicapi.Operations lists ${method.toUpperCase()} ${routePath}, but no server route matches it`)
    process.exit(1)
  }
}
const createRoutes = [...contract.createRoutes].sort()
for (const routePath of createRoutes) {
  const operation = paths[routePath]?.post
  if (!operation) throw new Error(`No POST operation for create route ${routePath}`)
  operation.parameters = [...(operation.parameters ?? []), { $ref: '#/components/parameters/idempotencyKey' }]
}

const jsonBody = schema => ({ 'application/json': { schema } })
const objectBody = properties => ({ content: jsonBody({ type: 'object', properties }) })
// The groups route stays internal. Share the versioned response model with SDK consumers.
{
  const groups = paths['/api/issue-records/groups'].get
  const text = { type: 'string' }, flag = { type: 'boolean' }, count = { type: 'integer', minimum: 1 }
  const object = properties => ({ type: 'object', required: Object.keys(properties), properties })
  const array = items => ({ type: 'array', items })
  const margin = array(object({ key: text, count }))
  const kind = { enum: ['insightCountsV1'] }, slice = { enum: ['status', 'statusType', 'priority'] }, segment = { enum: ['priority', 'none'] }
  contract.schemas.InsightCountsV1 = { oneOf: [
    object({ kind, complete: { enum: [false] }, fallback: { enum: ['pages'] } }),
    object({ kind, complete: { enum: [true] }, slice, segment, issueCount: { type: 'integer', minimum: 0 },
      rows: margin, segments: margin, cells: array(object({ row: text, segment: text, count })),
      states: array(object({ id: text, name: text, type: text, color: text })) }),
  ] }
  groups.description += '\n\nFor aggregate=insightCountsV1, groupBy=none, slice and segment are required. ' +
    'Supply each query parameter at most once. Use archived=false (default) or archived=all. ' +
    'Example request\n\nGET /api/issue-records/groups?aggregate=insightCountsV1&groupBy=none&slice=status&segment=priority'
  groups.parameters = Object.entries({ aggregate: { enum: ['estimatePoints', 'insightCountsV1'] }, groupBy: text, slice, segment,
    hideEmptySlice: flag, hideEmptySegment: flag, archived: text, teamId: text, includeSubTeams: flag, stateId: text, projectId: text, filter: text, q: text, releaseId: text })
    .map(([name, schema]) => ({ name, in: 'query', schema }))
  groups.responses['2XX'] = { description: 'Issue groups or a complete count chart or page fallback for insightCountsV1.',
    content: jsonBody({ oneOf: [object({ groups: array({ type: 'object' }) }), { $ref: '#/components/schemas/InsightCountsV1' }] }) }
}
contract.schemas.ImportJobStatus = { type: 'object', required: ['id', 'status'], properties: {
  id: { type: 'string' }, status: { type: 'string' }, error: { type: 'string' },
  rowsTotal: { type: 'integer', minimum: 0, description: 'Input row count, including skipped rows. Can be present without `rows`. Omitted when zero.' },
  suggestedRows: { type: 'integer', minimum: 1, description: 'Older jobs may include an unverified estimate. Do not use it to choose a file size.' },
} }
const importJob = { $ref: '#/components/schemas/ImportJobStatus' }
paths['/api/imports'].get.responses['2XX'] = { description: 'Import jobs.', content: jsonBody({ type: 'array', items: importJob }) }
paths['/api/imports/{id}'].get.responses['2XX'] = { description: 'Import job.', content: jsonBody(importJob) }
for (const path of ['/api/imports/preview', '/api/imports/{id}/commit', '/api/migrations/preview', '/api/migrations/{id}/execute']) {
  paths[path].post.responses[413] = { $ref: '#/components/responses/InvalidInput' }
}
const retryHeaders = { 'Retry-After': { $ref: '#/components/headers/Retry-After' } }
const unavailable = { $ref: '#/components/responses/Unavailable' }
const restError = description => ({ description, content: jsonBody({ $ref: '#/components/schemas/Error' }) })

for (const path of ['/api/issues/{id}', '/api/issues/{id}/comments/{commentId}', '/api/documents/{id}', '/api/projects/{id}', '/api/initiatives/{id}']) {
  paths[path].patch.responses[409] = restError('Concurrent change. Check the current record before submitting another edit.')
}

paths['/api/issues/{id}/comment-actions/{actionId}'].post.responses[409] = restError('The proposal is stale or was resolved differently.')
paths['/api/files/uploads/{token}'].put.responses[409] = restError('Another upload is using this token or the upload could not be completed.')
paths['/api/webhooks/{id}/deliveries/{deliveryId}/redeliver'].post.responses[409] = restError('This delivery cannot be retried in its current state.')
for (const method of ['put', 'delete']) {
  paths['/api/teams/{id}/members/{userId}'][method].responses[409] = restError('The membership or team policy prevents this change.')
}
paths['/api/documents/{id}/checkpoint'].patch.responses = {
  202: { description: 'Checkpoint committed.', ...objectBody({ receipt: { type: 'string' } }) },
  409: restError('The document checkpoint changed. Refresh the base before saving.'),
  422: restError('Checkpoint unavailable or invalid. Send a full snapshot.'),
  503: unavailable, default: errorResponse,
}

// These controls remain internal. Describe the fields clients use to select and confirm changes.
const history = paths['/api/agent/sessions'].get
history.parameters = [{ name: 'cursor', in: 'query', allowEmptyValue: true, description: 'Start with an empty cursor. Follow nextCursor until empty. Omit cursor for all active chats as an array in stored order with inline messages.', schema: { type: 'string' } }]
history.responses = { 200: { description: 'Without a cursor, all active chats in stored order. Cursor pages return up to 100 chats, newest first. Short chats stay complete. Large or offloaded chats omit messages and feedback and set messagesOmitted.', content: jsonBody({ oneOf: [{ type: 'array', items: { type: 'object' } }, { type: 'object', properties: { items: { type: 'array', items: { type: 'object' } }, nextCursor: { type: 'string' } }, required: ['items', 'nextCursor'] }] }) }, 503: unavailable, default: errorResponse }
const chat = '/api/agent/sessions/{id}'
const stop = paths[chat + '/stop'].post
stop.parameters.push({ name: 'messageId', in: 'query', description: 'Stop only this assistant reply. Omit to stop the running reply in this chat.', schema: { type: 'string' } })
stop.responses = { 204: { description: 'Stop requested, or no matching reply is running.' }, 503: unavailable, default: errorResponse }
for (const action of ['undo', 'restore']) {
  const operation = paths[chat + '/messages/{messageId}/' + action].post
  operation.requestBody = objectBody({
    partIds: { type: 'array', items: { type: 'string' }, description: 'Tool-call parts on the card. Omit or send an empty list for all eligible changes in the reply.' },
  })
  const session = { type: 'object', properties: {
    outcomes: { type: 'object', additionalProperties: { type: 'string' }, description: 'Result by part ID. Check each step, including skipped fields and changes that could not be confirmed.' },
  }, required: ['outcomes'] }
  operation.responses = {
    200: { description: 'Updated session. Some steps may have failed.', content: jsonBody(session) },
    409: { description: 'The reply is still running, another action is in progress or no step succeeded. Check current.outcomes when present.', content: jsonBody({ allOf: [{ $ref: '#/components/schemas/Error' }], properties: { current: session } }) },
    503: unavailable, default: errorResponse,
  }
}

const workspace = '/api/workspaces/{workspaceKey}'
const invitation = workspace + '/invitations/{invitationId}'
const invitationConflict = restError('The invitation is no longer pending. Refresh the list.')
paths[invitation].delete.responses[409] = invitationConflict
paths[invitation + '/resend'].post.responses[409] = invitationConflict
for (const action of ['suspend', 'resume']) {
  paths[workspace + '/members/{userId}/' + action].post.responses[409] = restError('Member status changed. Refresh the list.')
}
paths['/api/identity-providers/{id}/verify'].post.responses[409] = restError('The provider changed during verification. Verify it again.')
const workflowRun = { type: 'object', properties: {
  attempt: { type: 'integer', description: 'A targeted retry increments the last attempt for its occurrence. Different occurrences can share the same attempt number.' },
  output: { type: 'object', additionalProperties: { type: 'string' }, properties: {
    occurrenceId: { type: 'string', description: 'Groups retries of the same occurrence. Older runs can omit this field.' },
    occurrenceAttempt: { type: 'string', description: 'Attempt number for this occurrence on failure, starting at 1.' },
  } },
} }
paths['/api/workflow-runs'].get.responses = {
  200: { description: 'Workflow history.', content: jsonBody({ type: 'array', items: workflowRun }) },
  503: unavailable, default: errorResponse,
}
paths['/api/workflow-runs/{runId}/retry'].post.responses = {
  202: { description: 'Retry of this occurrence.', content: jsonBody(workflowRun) },
  409: restError('This run or a retry for the same occurrence already succeeded.'),
  503: unavailable, default: errorResponse,
}
for (const resource of ['projects', 'initiatives', 'documents']) {
  paths[`/api/${resource}/{id}/history`].get.responses['2XX'].description = 'Use limit (default 50) and pass nextCursor as cursor. Browser sessions receive up to 200 rows per page. Other callers receive up to 100.'
}
paths['/api/issue-records/{id}/related'].get.responses['2XX'].description = 'Array of visible issues from the first 500 related IDs. No continuation.'
paths['/api/issue-records/search-ids'].get.responses['2XX'].description = 'Up to 20,000 matching IDs. The default limit is 5,000 and applies also to limits outside 1-20,000. Check truncated for more matches. There is no cursor.'
paths['/api/loops/{id}/runs/{runId}/events'].get.responses['2XX'].description = 'Array of up to 1,000 events in sequence order. Pass the last seq as after for later events. There is no continuation flag.'
paths['/api/events'].get.responses['2XX'].description = 'Up to 500 domain events per aggregate, oldest first (default 100). Pass X-Next-Cursor as cursor to continue.'
paths['/api/notifications'].get.parameters = [{ name: 'skipUnreadCount', in: 'query', description: 'On a cursor page, omit unreadCount when true. Defaults to false.', schema: { type: 'boolean', default: false } }]
paths['/api/notifications'].get.parameters.unshift({ name: 'cursor', in: 'query', description: 'Pass the previous page’s nextCursor to load the next page.', schema: { type: 'string' } })
paths['/api/notifications'].get.responses = {
  200: { description: 'Use limit (default 100) and pass nextCursor as cursor. Browser sessions receive up to 500 notifications per page. Other callers receive up to 100.', ...objectBody({
    notifications: { type: 'array', items: { type: 'object', properties: {
      scheduleArchive: { type: 'boolean', description: 'True for a project update reminder archived by a schedule change. Returning to the previous schedule can restore it.' },
    } } },
    unreadCount: { type: 'integer', description: 'The count covers unread notifications across Inbox pages. A nonempty cursor with `skipUnreadCount=true` omits it. Browser requests for a specific `id` or `pendingDesktop=true` skip the count calculation and return zero when the field is present.' }, nextCursor: { type: 'string' }, hasMore: { type: 'boolean' },
  }) },
  503: unavailable, default: errorResponse,
}
paths['/api/account/settings'].patch.requestBody = objectBody({
  interfaceTheme: { type: 'string', description: 'Follow system records an explicit choice. System preference is the default.' },
  expectedInterfaceTheme: { type: 'string', description: 'Send the previously saved theme, including Follow system. A mismatch returns the saved settings without applying the patch.' },
})
const policy = paths['/api/application-policies'].put
policy.requestBody = objectBody({
  id: { type: 'string', description: 'Reuse the connector ID on retries.' },
  kind: { type: 'string', enum: ['mcp', 'oauth'] }, name: { type: 'string' }, url: { type: 'string' },
  headers: { type: 'object', writeOnly: true, maxProperties: 16, additionalProperties: { type: 'string' }, description: 'Authentication headers for a new MCP connector. Requires an interactive session. Retry the same registration with the same ID.' },
})
policy.responses = {
  200: { description: 'Saved application policy.', ...objectBody({ id: { type: 'string' }, headersSaved: { type: 'boolean', description: 'True when Flow saved the supplied nonempty set of headers.' } }) },
  409: restError('The connector settings differ from the existing registration.'),
  503: unavailable, default: errorResponse,
}
const environment = paths['/api/coding/environments'].post
environment.requestBody = objectBody({
  repository: { type: 'string' },
  secrets: { type: 'array', writeOnly: true, maxItems: 100, description: 'Saved together with the environment. Each name must be unique.', items: {
    type: 'object', properties: { name: { type: 'string' }, value: { type: 'string' } }, required: ['name', 'value'],
  } },
})
environment.responses = {
  201: { description: 'Created environment. Secret values are never returned.', ...objectBody({
    secrets: { type: 'array', items: { type: 'object', properties: {
      name: { type: 'string' }, createdAt: { type: 'string', format: 'date-time' }, createdBy: { type: 'string' },
    } } },
  }) },
  409: restError('The repository already has an active environment or a secret name is in use.'),
  503: unavailable, default: errorResponse,
}

for (const [path, operations] of Object.entries(paths)) {
  if (path.startsWith('/internal/agent-runtime/runs/{id}/')) {
    for (const operation of Object.values(operations)) {
      operation.parameters.push({ $ref: '#/components/parameters/runAttempt' })
      operation.responses[409] = { $ref: '#/components/responses/RunConflict' }
      operation.responses[503] = { $ref: '#/components/responses/RunUnavailable' }
    }
  }
  if (!path.startsWith('/scim/v2/')) continue
  for (const operation of Object.values(operations)) {
    operation.responses[503] = { $ref: '#/components/responses/ScimUnavailable' }
    operation.responses.default = { $ref: '#/components/responses/ScimError' }
  }
}

const tokenResponse = { type: 'object', properties: {
  access_token: { type: 'string' }, token_type: { const: 'Bearer' }, expires_in: { type: 'integer' },
  scope: { type: 'string' }, refresh_token: { type: 'string' }, actor: { enum: ['app', 'user'] }, subject_user_id: { type: 'string' }, app_user_id: { type: 'string' },
}, required: ['access_token', 'token_type', 'expires_in', 'scope'] }
const oauthError = { description: 'OAuth error (RFC 6749): `error` is the code, `error_description` the message.', content: { 'application/json': { schema: { type: 'object', properties: { error: { type: 'string' }, error_description: { type: 'string' } }, required: ['error'] } } } }
const oauthUnavailable = { ...oauthError, description: 'Temporary failure (temporarily_unavailable). Respect Retry-After when present. Without it the exchange may have completed.', headers: retryHeaders }
paths['/oauth/register'].post.responses[503] = oauthUnavailable
for (const tokenPath of ['/oauth/token', '/api/oauth/token']) {
  const operation = paths[tokenPath]?.post
  if (!operation) continue
  operation.security = []
  operation.tags = ['oauth']
  operation.summary = 'Exchange or refresh an OAuth token'
  operation.description = 'OAuth authorization-code, refresh-token and opt-in app-actor client-credentials grants. Confidential clients authenticate with HTTP Basic or form fields.'
  operation.requestBody = { required: true, content: { 'application/x-www-form-urlencoded': { schema: {
    type: 'object', required: ['grant_type'], properties: {
      grant_type: { enum: ['authorization_code', 'refresh_token', 'client_credentials'] }, client_id: { type: 'string' }, client_secret: { type: 'string', writeOnly: true },
      code: { type: 'string' }, redirect_uri: { type: 'string', format: 'uri' }, code_verifier: { type: 'string', writeOnly: true }, refresh_token: { type: 'string', writeOnly: true }, scope: { type: 'string' },
    },
  } } } }
  operation.responses = { 200: { description: 'OAuth token response. Access tokens are secrets and should not be logged.', content: jsonBody(tokenResponse) }, 400: oauthError, 401: oauthError, 429: { $ref: '#/components/responses/RateLimited' }, 503: oauthUnavailable }
}
if (paths['/api/oauth/token']?.post) {
  paths['/api/oauth/token'].post.deprecated = true
  paths['/api/oauth/token'].post.operationId = 'post_api_oauth_token_legacy'
  paths['/api/oauth/token'].post.description += ' Deprecated alias of POST /oauth/token.'
}
for (const publicPath of ['/oauth/register', '/oauth/revoke']) {
  if (paths[publicPath]?.post) paths[publicPath].post.security = []
}
for (const mcpPath of ['/mcp', '/mcp/readonly']) {
  for (const operation of Object.values(paths[mcpPath] ?? {})) {
    operation.tags = ['mcp']
    operation.description = 'Model Context Protocol (Streamable HTTP, JSON-RPC 2.0). Authenticate with an API key or OAuth access token; see docs/api.md#mcp-server. Errors follow JSON-RPC, not the REST envelope.'
  }
}
const developerToken = paths['/api/oauth-applications/{id}/developer-token']?.post
if (developerToken) {
  developerToken.security = [{ sessionCookie: [] }]
  developerToken.description = 'Requires an interactive workspace owner/admin session. App tokens never inherit the issuing administrator role.'
  developerToken.requestBody = { required: true, content: { 'application/json': { schema: { type: 'object', properties: { actor: { enum: ['app', 'user'], default: 'app' }, scopes: { type: 'array', items: { type: 'string' }, minItems: 1 } } } } } }
  developerToken.responses = { 200: { description: 'One-time developer access token, valid for one hour.', content: { 'application/json': { schema: tokenResponse } } }, default: errorResponse }
}
const rotateSecret = paths['/api/oauth-applications/{id}/rotate-secret']?.post
if (rotateSecret) {
  rotateSecret.security = [{ sessionCookie: [] }]
  rotateSecret.description = 'Rotate the client secret and immediately invalidate existing client-credentials tokens. The new secret is returned once.'
}

// Hand-documented platform routes are part of the public surface.
for (const documented of [['post', '/oauth/token'], ['post', '/api/oauth/token'], ['post', '/oauth/register'], ['post', '/oauth/revoke'], ['post', '/mcp'], ['post', '/mcp/readonly'], ['post', '/api/oauth-applications/{id}/developer-token'], ['post', '/api/oauth-applications/{id}/rotate-secret']]) {
  const operation = paths[documented[1]]?.[documented[0]]
  if (operation) delete operation['x-flow-internal']
}
for (const mcpPath of ['/mcp', '/mcp/readonly']) {
  for (const operation of Object.values(paths[mcpPath] ?? {})) delete operation['x-flow-internal']
}

const rateLimitHeader = (description, format) => ({ description, schema: { type: 'integer', ...(format ? { format } : {}) } })
const errorContent = { 'application/json': { schema: { $ref: '#/components/schemas/Error' } } }
const errorResponseFor = (description, extraHeaders = {}) => ({ description, headers: extraHeaders, content: errorContent })
const scimErrorContent = { 'application/scim+json': { schema: { type: 'object', properties: {
  schemas: { type: 'array', items: { type: 'string' } }, status: { type: 'string' }, detail: { type: 'string' }, scimType: { type: 'string' },
}, required: ['schemas', 'status', 'detail'] } } }
const scopes = contract.scopes

// A list refusal has its own window, independent of the hourly headers.
const listDefinitions = {}
const listHeaders = { ...retryHeaders }
for (const [field, meaning] of Object.entries({
  Limit: 'Fixed window limit in pages plus effective requested rows per session, credential or anonymous address.',
  Remaining: 'List points remaining on refusal (zero).',
  Reset: 'End of the fixed list window in UTC epoch milliseconds.',
})) {
  const name = 'X-RateLimit-List-' + field
  listDefinitions[name] = rateLimitHeader(meaning, field === 'Reset' ? 'int64' : undefined)
  listHeaders[name] = { $ref: '#/components/headers/' + name }
}
for (const resource of ['Users', 'Groups', 'Schemas', 'ResourceTypes']) {
  paths['/scim/v2/{workspace}/' + resource].get.responses[429] = { description: 'List read limit exceeded with refusal enabled. The default is to signal only.', headers: listHeaders, content: scimErrorContent }
}
for (const path of ['issue-records/groups', 'notifications', 'release-ci/releases', 'auth/providers', 'sync/records', 'oauth/installation-teams', 'coding/repositories']) {
  paths['/api/' + path].get.responses[429] = { $ref: '#/components/responses/RateLimited' }
}

const document = {
  openapi: '3.1.0',
  info: {
    title: 'Flow API',
    version: packageJSON.version,
    summary: 'REST API of the Flow issue tracker',
    description: [
      'Flow\'s HTTP API. Typed operations (with request and response schemas reflected from the server\'s Go types) form the public contract; every other route is listed as an inventory entry that may change.',
      '',
      'Authenticate with a personal API key or an OAuth access token in `Authorization: Bearer <token>`; tokens select their workspace. Browser sessions send the `X-Workspace-Key` header.',
      'Team-restricted credentials intersect the owner\'s access with the selected teams for records, referenced IDs and counts. A selected policy with no teams grants no team content. Application scopes also narrow references; unrestricted credentials keep their owner\'s access.',
      'Lists return connections (`nodes`, `pageInfo`) paged with `first`/`after` or `last`/`before`, ordered newest first by `orderBy` (createdAt or updatedAt), filtered with a `filter` object.',
      'Routes marked `x-flow-internal` serve the web app and are not part of the contract. Payloads Flow sends to webhook endpoints are described in the `webhooks` section.',
      'REST errors use `error`, `code`, `type` and `requestId`. Check the current record after a 409 conflict. A temporary refusal can return 503 with Retry-After. A 503 with code write_unconfirmed omits Retry-After because the change may have committed. Requests are rate limited per user or application (X-RateLimit-* headers, HTTP 429 with type RATELIMITED).',
      'Encode path parameters once. Routing and authorization use the once-decoded values. Flow checks each decoded path for dot segments, backslashes, controls, quotes and semicolons. Only the first pass allows escaped slashes and the documented punctuation exceptions. No percent escape (a percent sign followed by two hex digits) may remain after five passes. Invalid paths return HTTP 400 before routing with JSON error type INVALID_INPUT and code invalid_path on every endpoint, including OAuth, SCIM and MCP. See docs/configuration.md#request-paths.',
      'The API is unversioned: changes are additive, deprecated operations are flagged and kept for at least six months. See docs/api.md.',
    ].join('\n'),
    license: { name: 'Proprietary' },
  },
  servers: [{ url: '{origin}', description: 'Your Flow deployment', variables: { origin: { default: 'http://127.0.0.1:8080', description: 'Scheme, host and port of the Flow server (FLOW_APP_URL).' } } }],
  tags: [
    { name: 'webhooks', description: 'Webhook management, the delivery log, and the payloads Flow sends (see the `webhooks` section of this document and docs/webhooks.md).' },
    { name: 'identity', description: 'Who the caller is and which workspace they act in.' },
    { name: 'files', description: 'Uploads, downloads and signed file URLs.' },
    { name: 'attachments', description: 'File and link attachments on issues.' },
    { name: 'customers', description: 'Customers and customer requests (needs).' },
    { name: 'audit', description: 'Workspace audit log.' },
    { name: 'oauth', description: 'OAuth 2.0 authorization server.' },
    { name: 'oauth-applications', description: 'OAuth applications of the workspace: configuration, manifests, installs and credentials (workspace admins or the admin scope; see docs/oauth.md).' },
    { name: 'mcp', description: 'Model Context Protocol server.' },
  ],
  paths,
  webhooks: contract.webhooks,
  components: {
    schemas: contract.schemas,
    parameters: {
      runAttempt: { name: 'Flow-Run-Attempt', in: 'header', description: 'Send the attempts value from the current worker claim. Earlier workers may omit it.', schema: { type: 'integer', minimum: 1 } },
      idempotencyKey: { name: 'Idempotency-Key', in: 'header', description: 'Use one unique key of up to 160 bytes per create submission. A 503 with Retry-After can mean the original request is still running or its result is temporarily unavailable. Wait and retry with the same key. Public create receipts are retained for 24 hours.', schema: { type: 'string', minLength: 1, maxLength: 160 } },
      first: { name: 'first', in: 'query', description: 'Requested rows after `after` (1-250, default 50). Returns at most 100. Alias: limit.', schema: { type: 'integer', minimum: 1, maximum: 250, default: 50 } },
      after: { name: 'after', in: 'query', description: 'Return nodes after this cursor (pageInfo.endCursor). Alias: cursor.', schema: { type: 'string' } },
      last: { name: 'last', in: 'query', description: 'Requested rows before `before` (1-250). Returns at most 100.', schema: { type: 'integer', minimum: 1, maximum: 250 } },
      before: { name: 'before', in: 'query', description: 'Return nodes before this cursor (pageInfo.startCursor).', schema: { type: 'string' } },
      connection: { name: 'connection', in: 'query', description: 'Set to `1` to get the connection form with default paging. Routes that predate connections answer with their original array or page unless first, last, after, before, orderBy or connection=1 is given.', schema: { type: 'string', enum: ['1', 'true'] } },
      includeArchived: { name: 'includeArchived', in: 'query', description: 'Include archived resources.', schema: { type: 'boolean', default: false } },
    },
    headers: {
      'X-RateLimit-Requests-Limit': rateLimitHeader('Requests allowed per hour for this credential.'),
      'X-RateLimit-Requests-Remaining': rateLimitHeader('Requests left in the bucket.'),
      'X-RateLimit-Requests-Reset': rateLimitHeader('When the request bucket is full again (UTC epoch milliseconds).', 'int64'),
      'X-Complexity': rateLimitHeader('Complexity points this request cost.'),
      'X-RateLimit-Complexity-Limit': rateLimitHeader('Complexity points allowed per hour.'),
      'X-RateLimit-Complexity-Remaining': rateLimitHeader('Complexity points left in the bucket.'),
      'X-RateLimit-Complexity-Reset': rateLimitHeader('When the complexity bucket is full again (UTC epoch milliseconds).', 'int64'),
      'Retry-After': rateLimitHeader('Seconds to wait before retrying.'),
      ...listDefinitions,
    },
    responses: {
      Error: errorResponseFor('Error envelope.'),
      RunUnavailable: { description: 'Temporary worker request failure. Wait the indicated number of seconds when Retry-After is present.', headers: retryHeaders, ...objectBody({ error: { type: 'string' } }) },
      RunConflict: { description: 'The worker no longer holds this attempt or the run no longer accepts the operation.', ...objectBody({ error: { type: 'string' } }) },
      ScimError: { description: 'SCIM error.', content: scimErrorContent },
      ScimUnavailable: { description: 'Wait for Retry-After when present. If the write is unconfirmed, check the resource before retrying.', headers: retryHeaders, content: scimErrorContent },
      InvalidInput: errorResponseFor('INVALID_INPUT: the request was malformed or failed validation.'),
      AuthenticationError: errorResponseFor('AUTHENTICATION_ERROR: missing, invalid or expired credentials.'),
      Forbidden: errorResponseFor('FORBIDDEN or FEATURE_NOT_ACCESSIBLE: the caller may not access this resource.'),
      NotFound: errorResponseFor('NOT_FOUND: the resource does not exist or is not visible to the caller.'),
      Unavailable: errorResponseFor('UNAVAILABLE. Retry-After gives the delay for a temporary refusal. With code write_unconfirmed the header is absent and the write may have committed. Check the resource before retrying.', retryHeaders),
      RateLimited: errorResponseFor('RATELIMITED. Hourly budgets apply independently. The list guard signals only by default. With refusal enabled, exceeding the list budget returns list headers. Retry the same cursor after at least Retry-After seconds.', listHeaders),
    },
    securitySchemes: {
      sessionCookie: { type: 'apiKey', in: 'cookie', name: 'flow_clone_session', description: 'First-party browser session (send X-Workspace-Key).' },
      bearerApiKey: { type: 'http', scheme: 'bearer', description: 'Personal API key (flow_api_…) or OAuth access token (flow_oauth_…).' },
      oauth2: {
        type: 'oauth2',
        description: 'OAuth 2.0 with PKCE. `actor=app` on the authorize URL installs an application actor; client credentials issue app tokens.',
        flows: {
          authorizationCode: { authorizationUrl: '/oauth/authorize', tokenUrl: '/oauth/token', refreshUrl: '/oauth/token', scopes },
          clientCredentials: { tokenUrl: '/oauth/token', scopes },
        },
      },
    },
  },
  security: [{ sessionCookie: [] }, { bearerApiKey: [] }, { oauth2: ['read'] }],
}

const output = `${JSON.stringify(document, null, 2)}\n`
const webCreateRoutes = `// Generated by scripts/generate-openapi.mjs.\nexport const createRoutes = ${JSON.stringify(createRoutes, null, 2)}\n`
if (process.argv.includes('--check')) {
  const current = await readFile(outputPath, 'utf8').catch(() => '')
  if (current !== output) {
    console.error('docs/openapi.json is stale. Run: node scripts/generate-openapi.mjs')
    process.exit(1)
  }
  if (await readFile(webCreateRoutesPath, 'utf8').catch(() => '') !== webCreateRoutes) {
    console.error('The web create route inventory is stale. Run: node scripts/generate-openapi.mjs')
    process.exit(1)
  }
} else {
  await writeFile(outputPath, output)
  await writeFile(webCreateRoutesPath, webCreateRoutes)
  console.log(`Wrote ${Object.keys(paths).length} paths (${Object.keys(contract.operations).length} typed operations, ${Object.keys(contract.schemas).length} schemas) to ${path.relative(root, outputPath)}`)
}

function routeTag(routePath) {
  const segment = routePath.split('/').filter(Boolean).find(part => part !== 'api' && !part.startsWith('{'))
  return segment || 'root'
}

function operationID(method, routePath) {
  const parts = routePath.split('/').filter(Boolean).filter(part => part !== 'api').map(part => part.replace(/[{}]/g, ''))
  return [method, ...parts].join('_').replace(/[^a-zA-Z0-9_]/g, '_')
}
