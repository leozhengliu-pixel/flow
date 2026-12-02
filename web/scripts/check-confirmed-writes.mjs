import assert from 'node:assert/strict'
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'

// Match the workspace-read convention and the write wrappers used by the web app.
const reloadName = /^(?:onReload(?:Workspace\w*|Team\w*)?|on(?:Workspace|Team)Reload|(?:reload|refresh)(?:Workspace|Team|Bootstrap)\w*|fetch(?:Paged|Route)?Bootstrap)$/i
const mutationName = /^(?:(?:on)?(?:accept|create|save|update|add|delete|remove|archive|restore|toggle|revoke|invite|rename|upsert|submit|patch|post|put|mutate|persist|upload|pin|unpin|join|leave|publish|retire|cancel|apply|sync|retry|resume|unlink)[A-Z]|(?:setTeamMembership|post|patch|put|delete|save|submit|mutate|action|operation|work)$)/
const writeMethod = /^(?:POST|PATCH|PUT|DELETE)$/
const exception = /^\s*\/\/\s*allow-post-write-read:\s*\S.*$/

function identifier(node) {
  if (ts.isIdentifier(node)) return node.text
  if (ts.isPropertyAccessExpression(node)) return node.name.text
  return ''
}

function callsWithin(node, test, enterCallbacks = false) {
  if (ts.isFunctionLike(node) && !enterCallbacks) return
  if (ts.isCallExpression(node) && test(node)) return node
  return ts.forEachChild(node, child => callsWithin(child, test, enterCallbacks))
}

function isWriteOptions(node) {
  const isWriteMethod = value => value && ts.isStringLiteralLike(value) && writeMethod.test(value.text)
  if (ts.isCallExpression(node) && identifier(node.expression) === 'jsonRequest') return isWriteMethod(node.arguments[0])
  return ts.isObjectLiteralExpression(node) && node.properties.some(property => (
    ts.isPropertyAssignment(property) && property.name.getText() === 'method' && isWriteMethod(property.initializer)
  ))
}

export function findPostWriteReads(text, file = 'input.tsx') {
  const source = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true)
  const lines = text.split(/\r?\n/)
  const findings = []
  const lineOf = node => source.getLineAndCharacterOfPosition(node.getStart(source)).line
  const isReloadReference = node => reloadName.test(identifier(node)) || (
    ts.isPropertyAccessExpression(node) && node.name.text === 'reload' && /^(?:documentHost|host)$/.test(identifier(node.expression))
  )
  const isMutationReference = node => mutationName.test(identifier(node))
  const isMutationRequest = call => (
    /^(?:apiFetch|fetch|request)$/.test(identifier(call.expression)) &&
    call.arguments.some(isWriteOptions)
  )

  function inspect(node) {
    if (ts.isFunctionLike(node) && node.modifiers?.some(modifier => modifier.kind === ts.SyntaxKind.AsyncKeyword) && node.body) {
      let wrote = false
      const reloadAliases = new Set()
      const reloadPromises = new Set()
      const mutationAliases = new Set()
      const mutationPromises = new Set()
      const chainedReads = new Map()
      const reloadReference = expression => isReloadReference(expression) || reloadAliases.has(identifier(expression))
      const isReload = call => reloadReference(call.expression)
      const isMutation = call => isMutationReference(call.expression) || mutationAliases.has(identifier(call.expression)) || isMutationRequest(call)
      const writesWhileWaiting = expression => callsWithin(expression, isMutation, true) || mutationPromises.has(identifier(expression))
      const readInContinuation = expression => {
        if (reloadReference(expression)) return expression
        if (!ts.isArrowFunction(expression) && !ts.isFunctionExpression(expression)) return
        if (!ts.isBlock(expression.body)) return callsWithin(expression.body, isReload)
        const visitWait = child => {
          if (ts.isFunctionLike(child)) return
          if (ts.isAwaitExpression(child) || ts.isReturnStatement(child) && child.expression) return callsWithin(child.expression, isReload)
          return ts.forEachChild(child, visitWait)
        }
        return ts.forEachChild(expression.body, visitWait)
      }
      const chainedReload = (expression, afterWrite) => {
        let read
        callsWithin(expression, call => {
          const method = call.expression
          if (!ts.isPropertyAccessExpression(method) || method.name.text !== 'then' || !call.arguments.length) return false
          if (!afterWrite && !writesWhileWaiting(method.expression)) return false
          read = readInContinuation(call.arguments[0])
          return Boolean(read)
        })
        return read
      }
      const report = (read, wait) => {
        const readLine = lineOf(read)
        let statement = wait
        while (statement.parent !== node && !ts.isStatement(statement)) statement = statement.parent
        if ([lineOf(statement), lineOf(wait), readLine].some(line => exception.test(lines[line - 1] ?? ''))) return
        findings.push({ line: readLine + 1, name: identifier(read.expression ?? read) })
      }
      const visit = child => {
        if (ts.isFunctionLike(child)) return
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
          if (reloadReference(initializer)) reloadAliases.add(name.text)
          if (isMutationReference(initializer) || mutationAliases.has(identifier(initializer))) mutationAliases.add(name.text)
          if (!ts.isAwaitExpression(initializer)) {
            if (callsWithin(initializer, isReload) || reloadPromises.has(identifier(initializer))) reloadPromises.add(name.text)
            if (writesWhileWaiting(initializer)) mutationPromises.add(name.text)
            const chained = chainedReload(initializer, false) ?? chainedReads.get(identifier(initializer))
            if (chained) chainedReads.set(name.text, chained)
          }
        }
        if (ts.isAwaitExpression(child) || (ts.isReturnStatement(child) && child.expression && !ts.isAwaitExpression(child.expression))) {
          const read = callsWithin(child.expression, isReload) ?? (reloadPromises.has(identifier(child.expression)) ? child.expression : undefined)
          const chained = chainedReload(child.expression, wrote) ?? chainedReads.get(identifier(child.expression))
          if (chained) report(chained, child)
          else if (wrote && read) report(read, child)
          if (writesWhileWaiting(child.expression)) wrote = true
          // The children of Promise.all are concurrent. The next statement runs after both.
          return
        }
        ts.forEachChild(child, visit)
      }
      if (ts.isBlock(node.body)) ts.forEachChild(node.body, visit)
      else {
        const chained = chainedReload(node.body, false)
        if (chained) report(chained, node.body)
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
  assert.equal(findPostWriteReads(`async () => { await Promise.all([reloadWorkspaceMetadata(key), createDocument(input)]) }`).length, 0)
  assert.equal(findPostWriteReads(`async () => { await createIssue(input).then(() => { refreshAfterConfirmedWrite(onReload) }) }`).length, 0)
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
