import assert from 'node:assert/strict'
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'

// Match the conventions for workspace reads and known point reads. Prefixes like `get` and `list` also name local selectors.
const reloadName = /^(?:onReload(?:Workspace\w*|Team\w*)?|on(?:Workspace|Team)Reload|(?:reload|refresh)(?:Workspace|Team|Bootstrap)\w*|fetch(?:Account|Paged|Route)?Bootstrap|listPushSubscriptions|fetchIssueRecord|readLocalIssueManifest|resumeWorkspace|invalidateLocalStoreResponse)$/i
const mutationName = /^(?:(?:on)?(?:accept|create|save|update|add|delete|remove|archive|restore|toggle|revoke|invite|rename|upsert|submit|patch|post|put|mutate|persist|upload|pin|unpin|join|leave|publish|retire|cancel|apply|sync|retry|resume|unlink)[A-Z]|(?:setTeamMembership|loginAccount|tokenAuthLogin|post|patch|put|delete|save|submit|mutate|action|operation|work)$)/
const writeMethod = /^(?:POST|PATCH|PUT|DELETE)$/
const exception = /^\s*\/\/\s*allow-post-write-read:\s*\S.*$/
const authenticationPages = new Set(['AuthPage', 'AuthTokenPage', 'AuthGoogleCallbackPage'])
const postReadEndpoint = /^['"`]\/api\/(?:sync\/(?:batch|page)|issue-records\/(?:visibility|query)|issues\/query)(?:[?'"`]|$)/
const requestName = /^(?:apiFetch|fetch|request|requestRetryingBusy)$/
const isCleanupCall = call => identifier(call.expression) === 'invalidateLocalStoreResponse'
const isAcknowledgment = node => ts.isPropertyAccessExpression(node) && node.name.text === 'acknowledged' && identifier(node.expression) === 'durable'

function identifier(node) {
  if (ts.isIdentifier(node)) return node.text
  if (ts.isPropertyAccessExpression(node)) return node.name.text
  return ''
}

function callsWithin(node, test, enterCallbacks = false) {
  if (!node || ts.isVoidExpression(node)) return
  if (ts.isFunctionLike(node) && !enterCallbacks) return
  if (ts.isCallExpression(node)) {
    if (identifier(node.expression) === 'refreshAfterConfirmedWrite') return
    if (test(node)) return node
    // Inspect the success path here. The rejection callback is inspected as its own function.
    if (ts.isPropertyAccessExpression(node.expression) && node.expression.name.text === 'catch') {
      return callsWithin(node.expression.expression, test, enterCallbacks)
    }
  }
  return ts.forEachChild(node, child => callsWithin(child, test, enterCallbacks))
}

function isWriteOptions(node) {
  const isWriteMethod = value => value && ts.isStringLiteralLike(value) && writeMethod.test(value.text)
  if (ts.isCallExpression(node) && identifier(node.expression) === 'jsonRequest') return isWriteMethod(node.arguments[0])
  return ts.isObjectLiteralExpression(node) && node.properties.some(property => (
    ts.isPropertyAssignment(property) && property.name.getText() === 'method' && isWriteMethod(property.initializer)
  ))
}

function unwrap(node) {
  while (ts.isParenthesizedExpression(node) || ts.isNonNullExpression(node) || ts.isAsExpression(node)) node = node.expression
  return node
}

// Index lexical bindings before walking callers, including helpers declared later in the same scope.
function lexicalBindings(source) {
  const scopes = new WeakMap()
  function index(node, scope) {
    if (ts.isFunctionDeclaration(node) && node.name) scope.set(node.name.text, node)
    if (ts.isFunctionLike(node) || ts.isBlock(node) || ts.isSourceFile(node)) {
      scope = new Map()
      scopes.set(node, scope)
    }
    if (ts.isVariableDeclaration(node) || ts.isParameter(node) || ts.isBindingElement(node) || ts.isImportSpecifier(node)) {
      if (ts.isIdentifier(node.name)) scope.set(node.name.text, ts.isVariableDeclaration(node) ? node.initializer : undefined)
    }
    ts.forEachChild(node, child => index(child, scope))
  }
  index(source)
  return expression => {
    if (!ts.isIdentifier(expression)) return
    for (let node = expression.parent; node; node = node.parent) {
      const scope = scopes.get(node)
      if (scope?.has(expression.text)) return scope.get(expression.text)
    }
  }
}

function exits(node) {
  if (!node) return false
  if (ts.isReturnStatement(node) || ts.isThrowStatement(node)) return true
  if (ts.isBlock(node)) return node.statements.some(exits)
  return ts.isIfStatement(node) && exits(node.thenStatement) && exits(node.elseStatement)
}

function blockWait(node, read) {
  if (ts.isFunctionLike(node)) return
  if (ts.isAwaitExpression(node) || ts.isReturnStatement(node) && node.expression) return read(node.expression)
  return ts.forEachChild(node, child => blockWait(child, read))
}

export function findPostWriteReads(text, file = 'input.tsx') {
  const source = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true)
  const lines = text.split(/\r?\n/)
  const findings = []
  const binding = lexicalBindings(source)
  const lineOf = node => source.getLineAndCharacterOfPosition(node.getStart(source)).line
  const isReloadReference = node => reloadName.test(identifier(node)) || (
    ts.isPropertyAccessExpression(node) && (
      node.name.text === 'reload' && /^(?:documentHost|host)$/.test(identifier(node.expression)) ||
      node.name.text === 'catchUp' && /^(?:syncClient|activeSync)$/.test(identifier(node.expression))
    )
  )
  const isMutationReference = node => mutationName.test(identifier(node))
  const isMutationRequest = call => (
    requestName.test(identifier(call.expression)) && call.arguments[0] &&
    call.arguments[1] && isWriteOptions(binding(call.arguments[1]) ?? call.arguments[1]) &&
    !postReadEndpoint.test(call.arguments[0].getText(source))
  )
  const isPointRequest = call => {
    if (!ts.isIdentifier(call.expression) || !requestName.test(call.expression.text)) return false
    if (call.arguments[0] && postReadEndpoint.test(call.arguments[0].getText(source))) return true
    const init = call.arguments[1]
    if (!init) return true
    const options = binding(init) ?? init
    return ts.isObjectLiteralExpression(options) && !options.properties.some(prop =>
      ts.isSpreadAssignment(prop) || ts.isPropertyAssignment(prop) && prop.name.getText() === 'method' && !/^['"](?:GET|HEAD)['"]$/.test(prop.initializer.getText()),
    )
  }

  function readInContinuation(expression, seen = new Set()) {
    expression = unwrap(expression)
    if (seen.has(expression)) return
    seen.add(expression)
    if (isReloadReference(expression)) return expression
    const bound = binding(expression)
    if (bound) return readInContinuation(bound, seen)
    if (ts.isCallExpression(expression) && identifier(expression.expression) === 'useCallback' && expression.arguments[0]) {
      return readInContinuation(expression.arguments[0], seen)
    }
    if (!ts.isFunctionLike(expression) || !expression.body) return
    const read = value => waitedRead(value, seen)
    return ts.isBlock(expression.body) ? blockWait(expression.body, read) : read(expression.body)
  }

  function waitedRead(expression, seen = new Set()) {
    expression = unwrap(expression)
    if (seen.has(expression)) return
    const branch = new Set(seen).add(expression)
    const bound = binding(expression)
    if (bound && !ts.isAwaitExpression(bound) && !ts.isFunctionLike(bound)) return waitedRead(bound, branch) ? expression : undefined
    let read
    callsWithin(expression, call => {
      if (isPointRequest(call) || readInContinuation(call.expression, branch)) {
        read = call
        return true
      }
      const method = call.expression
      if (!ts.isPropertyAccessExpression(method) || !/^(?:then|catch|finally)$/.test(method.name.text)) return false
      read = waitedRead(method.expression, branch) ??
        (method.name.text !== 'catch' && call.arguments[0] ? readInContinuation(call.arguments[0], branch) : undefined)
      return Boolean(read)
    })
    return read
  }

  const report = (read, wait) => {
    const readLine = lineOf(read)
    let statement = wait
    while (statement.parent && !ts.isStatement(statement)) statement = statement.parent
    if ([lineOf(statement), lineOf(wait), readLine].some(line => exception.test(lines[line - 1] ?? ''))) return
    const finding = { line: readLine + 1, name: identifier(ts.isCallExpression(read) ? read.expression : read) }
    if (!findings.some(item => item.line === finding.line && item.name === finding.name)) findings.push(finding)
  }

  function inspect(node) {
    if (ts.isJsxAttribute(node) && identifier(node.name) === 'onAuthenticated' && authenticationPages.has(identifier(node.parent.parent.tagName))) {
      const callback = node.initializer && ts.isJsxExpression(node.initializer) && node.initializer.expression
      if (callback && readInContinuation(callback)) report(callback, node)
    }
    if (ts.isFunctionLike(node) && node.body) {
      // A transport response handler can receive a 2xx write even though its HTTP method is dynamic.
      let wrote = ts.isCallExpression(node.parent) && ts.isPropertyAccessExpression(node.parent.expression) &&
        node.parent.expression.name.text === 'then' && node.parent.arguments[0] === node && Boolean(callsWithin(node.body, isCleanupCall))
      let receipt
      const reloadAliases = new Set()
      const reloadPromises = new Set()
      const mutationAliases = new Set()
      const mutationPromises = new Set()
      const chainedReads = new Map()
      const reloadReference = expression => isReloadReference(expression) || reloadAliases.has(identifier(expression))
      const isReload = call => reloadReference(call.expression)
      const isMutation = call => !reloadReference(call.expression) && (
        isMutationReference(call.expression) || mutationAliases.has(identifier(call.expression)) || isMutationRequest(call)
      )
      const writesWhileWaiting = expression => isAcknowledgment(unwrap(expression)) ||
        callsWithin(expression, isMutation, true) || mutationPromises.has(identifier(expression))
      const readWait = expression => callsWithin(expression, isReload) ?? waitedRead(expression) ??
        (reloadPromises.has(identifier(expression)) ? expression : undefined)
      const chainedReload = (expression, afterWrite) => {
        let read
        callsWithin(expression, call => {
          const method = call.expression
          if (!ts.isPropertyAccessExpression(method) || !/^(?:then|finally)$/.test(method.name.text) || !call.arguments.length) return false
          if (!afterWrite && !writesWhileWaiting(method.expression)) return false
          const callback = call.arguments[0]
          read = reloadReference(callback) ? callback : readInContinuation(callback)
          return Boolean(read)
        })
        return read
      }
      const parallelRead = expression => {
        let read
        callsWithin(binding(expression) ?? expression, call => {
          if (!ts.isPropertyAccessExpression(call.expression) || identifier(call.expression.expression) !== 'Promise' ||
            !/^(?:all|allSettled)$/.test(call.expression.name.text) || !call.arguments[0] || !ts.isArrayLiteralExpression(call.arguments[0])) return false
          const branches = call.arguments[0].elements
          read = branches.find((branch, index) => readWait(branch) && branches.some((other, pos) => pos !== index && writesWhileWaiting(other)))
          return Boolean(read)
        })
        return read && readWait(read)
      }
      const visit = child => {
        if (ts.isFunctionLike(child)) return
        if (ts.isTryStatement(child)) {
          const before = wrote
          const beforeReceipt = receipt
          visit(child.tryBlock)
          const success = wrote
          const successReceipt = receipt
          if (child.catchClause) {
            wrote = before
            receipt = beforeReceipt
            visit(child.catchClause.block)
          }
          wrote ||= success
          receipt ??= successReceipt
          if (child.finallyBlock) visit(child.finallyBlock)
          return
        }
        if (ts.isIfStatement(child)) {
          visit(child.expression)
          const before = wrote
          const beforeReceipt = receipt
          const condition = unwrap(child.expression)
          const negated = ts.isPrefixUnaryExpression(condition) && condition.operator === ts.SyntaxKind.ExclamationToken
          const check = unwrap(negated ? condition.operand : condition)
          const testsReceipt = receipt && ts.isPropertyAccessExpression(check) && check.name.text === 'ok' && identifier(check.expression) === receipt
          if (testsReceipt && negated) receipt = undefined
          visit(child.thenStatement)
          const thenWrote = !exits(child.thenStatement) && wrote
          const thenReceipt = !exits(child.thenStatement) && receipt
          wrote = before
          receipt = testsReceipt && !negated ? undefined : beforeReceipt
          if (child.elseStatement) visit(child.elseStatement)
          wrote = thenWrote || (!exits(child.elseStatement) && wrote)
          receipt = thenReceipt || (!exits(child.elseStatement) && receipt) || undefined
          return
        }
        if (ts.isVariableDeclaration(child) && ts.isObjectBindingPattern(child.name) && child.initializer) {
          for (const binding of child.name.elements) {
            const name = identifier(binding.propertyName ?? binding.name)
            if (reloadName.test(name) || (name === 'reload' && /^(?:documentHost|host)$/.test(identifier(child.initializer)))) {
              if (ts.isIdentifier(binding.name)) reloadAliases.add(binding.name.text)
            }
          }
        }
        if (ts.isVariableDeclaration(child) && ts.isIdentifier(child.name) && child.initializer) {
          const { name, initializer } = child
          if (ts.isAwaitExpression(initializer) && callsWithin(initializer.expression, call =>
            ts.isPropertyAccessExpression(call.expression) && call.expression.name.text === 'editOutcome' && identifier(call.expression.expression) === 'db',
          )) receipt = name.text
          if (reloadReference(initializer)) reloadAliases.add(name.text)
          if (isMutationReference(initializer) || mutationAliases.has(identifier(initializer))) mutationAliases.add(name.text)
          if (!ts.isAwaitExpression(initializer)) {
            if (readWait(initializer)) reloadPromises.add(name.text)
            if (writesWhileWaiting(initializer)) mutationPromises.add(name.text)
            const chained = chainedReload(initializer, false) ?? chainedReads.get(identifier(initializer))
            if (chained) chainedReads.set(name.text, chained)
          }
        }
        if (ts.isAwaitExpression(child) || (ts.isReturnStatement(child) && child.expression && !ts.isAwaitExpression(child.expression))) {
          const chained = chainedReload(child.expression, wrote) ?? chainedReads.get(identifier(child.expression))
          const mixed = parallelRead(child.expression)
          const read = chained ?? mixed ?? ((wrote || receipt) ? readWait(child.expression) : undefined)
          if (read) report(read, child)
          if (writesWhileWaiting(child.expression)) wrote = true
          return
        }
        // Event handlers often discard the chain, but its error or completion callback still owns the UI outcome.
        if (ts.isVoidExpression(child)) {
          const chain = unwrap(child.expression)
          if (ts.isCallExpression(chain) && ts.isPropertyAccessExpression(chain.expression) &&
            /^(?:then|catch|finally)$/.test(chain.expression.name.text) && chain.arguments[0]) {
            const callback = chain.arguments[0]
            if (ts.isArrowFunction(callback) && (ts.isBlock(callback.body) ? !callback.body.statements.length : identifier(callback.body) === 'undefined')) return
            const read = chainedReload(chain.expression.expression, wrote) ?? parallelRead(chain.expression.expression)
            if (read) report(read, child)
          }
          return
        }
        ts.forEachChild(child, visit)
      }
      if (ts.isBlock(node.body)) ts.forEachChild(node.body, visit)
      else {
        const chained = chainedReload(node.body, wrote) ?? parallelRead(node.body)
        const read = chained ?? (wrote ? readWait(node.body) : undefined)
        if (read) report(read, node.body)
        else visit(node.body)
      }
    }
    ts.forEachChild(node, inspect)
  }
  inspect(source)
  return findings
}

function selfTest() {
  const bad = `async function save() {
    await run(() => createDocument(input))
    await Promise.all([other(), reloadWorkspaceMetadata(key)])
  }`
  assert.deepEqual(findPostWriteReads(bad), [{ line: 3, name: 'reloadWorkspaceMetadata' }])
  assert.equal(findPostWriteReads(`async () => { await updateTeam(input); return props.onReload?.() }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await save(); await reloadWorkspaceMetadata(key) }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await apiFetch(url, { method: 'PUT' }); await reloadTeamMembership(team) }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await request(url, jsonRequest('PATCH', changes)); await reloadTeamMetadata() }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { const refresh = props.onReload; await addIssue(input); await refresh() }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { const write = api.createProject; const pending = write(input); await pending; await onReloadWorkspace() }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await uploadFile(input); const refreshed = documentHost.reload(); await refreshed }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { const { reload: refresh } = documentHost; await deleteDocument(id); await refresh() }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await createIssue(input).then(onReloadWorkspace) }`).length, 1)
  assert.equal(findPostWriteReads(`const save = async () => createIssue(input).then(onReloadWorkspace)`).length, 1)
  assert.equal(findPostWriteReads(`async () => { const save = updateTeam(input).then(() => onReload()); return save }`).length, 1)
  assert.equal(findPostWriteReads(bad.replace('    await Promise', '    // allow-post-write-read: obtain the revision required by the next write\n    await Promise')).length, 0)
  assert.equal(findPostWriteReads(bad.replace('    await Promise', '    // allow-post-write-read:\n    await Promise')).length, 1)
  assert.equal(findPostWriteReads(`async () => { await fetchBootstrap(key); await createDocument(input); refreshAfterConfirmedWrite(() => onReload()); }`).length, 0)
  assert.equal(findPostWriteReads(`async () => { await createDocument(input); const load = async () => { await onReload() }; }`).length, 0)
  assert.equal(findPostWriteReads(`async () => { await Promise.all([reloadWorkspaceMetadata(key), createDocument(input)]) }`).length, 1)
  assert.equal(findPostWriteReads(`async () => { await createIssue(input).then(() => { refreshAfterConfirmedWrite(onReload) }) }`).length, 0)

  const count = text => findPostWriteReads(text).length
  assert.equal(count(`const remove = () => deletePushSubscription(id).then(() => listPushSubscriptions()).catch(showError)`), 1)
  assert.equal(count(`const remove = () => { void deletePushSubscription(id).then(load).catch(showError) }
    async function load() { setDevices(await listPushSubscriptions()) }`), 1)
  assert.equal(count(`const remove = () => { void deletePushSubscription(id).then(load).catch(() => undefined) }
    async function load() { setDevices(await listPushSubscriptions()) }`), 0)
  assert.equal(count(`const remove = () => { void deletePushSubscription(id).then(listPushSubscriptions).then(closeDialog) }`), 1)
  assert.equal(count(`const remove = () => { void Promise.all([deletePushSubscription(id), listPushSubscriptions()]).finally(unlock) }`), 1)
  assert.equal(count(`async () => { try { await updateIssue(id) } finally { await request(\`/api/issue-records/\${id}\`) } }`), 1)
  assert.equal(count(`async () => { try { await updateIssue(id) } catch (error) { if (error.status === 409) await request('/api/issue-records/1') } }`), 0)
  assert.equal(count(`async () => { const read = request('/api/issue-records/1', { method: 'GET' });
    const init = jsonRequest('PATCH', changes); await request(url, init); await read }`), 1)
  assert.equal(count(`async () => { const pending = Promise.allSettled([updateIssue(id), request(url, { signal })]); await pending }`), 1)
  assert.equal(count(`async () => { await Promise.all([request('/api/sync/batch', jsonRequest('POST', ids)), fetchBootstrap(key)]) }`), 0)
  assert.equal(count(`async () => { await Promise.all([request('/api/sync/batch', jsonRequest('POST', ids)), updateIssue(id)]) }`), 1)
  assert.equal(count(`async () => { await getList().catch(async () => { await db.removeSlice(key) }); return readLocalIssueManifest() }`), 0)
  assert.equal(count(`async () => { await resumeWorkspace(scope); await readLocalIssueManifest() }`), 0)
  assert.equal(count(`async () => { await updateIssue(id); await syncClient.catchUp() }`), 1)
  assert.equal(count(`function App() {
    const load = useCallback(async () => { const account = await fetchAccountBootstrap(); setAccount(account) }, [])
    return <AuthPage onAuthenticated={async () => { await load(); navigate('/') }} />
  }`), 1)
  assert.equal(count(`const load = async () => setAccount(await fetchAccountBootstrap());
    const finish = () => { navigate('/'); refreshAfterConfirmedWrite(load) };
    const page = <AuthTokenPage onAuthenticated={finish} />`), 0)
  assert.equal(count(`async () => { const receipt = await db.editOutcome(id); if (!receipt) return;
    if (receipt.ok) resolve(await request(path)); else reject(); }`), 1)
  assert.equal(count(`async () => { const receipt = await db.editOutcome(id); if (!receipt) return;
    if (receipt.ok) { resolve(receipt); refreshAfterConfirmedWrite(() => request(path)); return }
    if (receipt.status === 409) reject(await request(path)); }`), 0)
  assert.equal(count(`const edit = () => durable.acknowledged.then(async () => fetchIssueRecord(id))`), 1)
  const slowCleanup = `const fetchResponse = () => send(url, init).then(response => {
    const clearing = invalidateLocalStoreResponse(url, response, key)
    if (clearing) return clearing.then(() => response)
    return response
  })`
  assert.equal(count(slowCleanup), 1)
  assert.equal(count(slowCleanup.replace('if (clearing) return clearing.then(() => response)', `if (clearing) {
      // allow-post-write-read: only unsuccessful responses and reads await cleanup
      if (!response.ok || init.method === 'GET') return clearing.then(() => response)
      refreshAfterConfirmedWrite(() => clearing)
    }`)), 0)
}

selfTest()
const root = fileURLToPath(new URL('../src/', import.meta.url))
for (const file of readdirSync(root, { recursive: true }).sort()) {
  if (!/\.(?:ts|tsx)$/.test(file) || /\.(?:test|spec|d)\.(?:ts|tsx)$/.test(file)) continue
  for (const { line, name } of findPostWriteReads(readFileSync(join(root, file), 'utf8'), file)) {
    console.error(`src/${file}:${line}: ${name} holds up a confirmed write. Use refreshAfterConfirmedWrite or add // allow-post-write-read: <reason>.`)
    process.exitCode = 1
  }
}
