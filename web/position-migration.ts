import { readFileSync } from 'node:fs'
import { createHash } from 'node:crypto'

// Recheck the identity guarantees and differential tests before changing the 3.0.10 digest.
// The name carries the rewrite, because the dev server keeps its bundled packages until a plugin name changes.
export const positionMigration = () => ({
  name: `flow-position-migration-${createHash('sha256').update(String(rewritePositionMigration)).digest('hex').slice(0, 8)}`,
  enforce: 'pre' as const,
  load(id: string) {
    const path = id.split(/[?#]/, 1)[0].replaceAll('\\', '/')
    if (!/\/@tiptap\/y-tiptap\/dist\/.*\.[cm]?js$/.test(path)) return
    if (!path.endsWith('/dist/index.js') || /[?#]/.test(id)) throw new Error('Expected the standard ESM binding')
    const code = readFileSync(id, 'utf8')
    if (createHash('sha256').update(code).digest('hex') !== '050de77f3c6aab61c1e92830c3ef4406151cbeecb200cc84b5d68c12af2af169')
      throw new Error('Review position migration for the new binding')
    return { code: rewritePositionMigration(code), map: { mappings: '' } }
  },
})

export function rewritePositionMigration(code: string) {
  const replacements = [
    ['const getPositionContent = (fragment, doc)', `
        const singleRun = ({_start: item}) =>
          item && !item.right && !item.deleted && item.content instanceof Y.ContentString ? item : null;
        const getPositionContent = (fragment, doc, step)`],
    ['getPositionContent(binding.type, transaction.before)', `getPositionContent(binding.type, transaction.before,
        !transaction.getMeta("appendedTransaction") && transaction.steps.length === 1 && transaction.steps[0])`],
    // A single insertion maps every code unit outside its paragraph by the same delta.
    ['const text = getTextCharacters(shared, offset);', `
        const item = singleRun(shared);
        if (step?.constructor === ReplaceStep && step.from === step.to && type.parent === fragment &&
            type.length === 1 && node.childCount === 1 && node.firstChild.isText &&
            (step.from < offset || step.from > offset + node.content.size) &&
            shared._item && item && item.content.str === node.firstChild.text) {
          characters.push({ client: item.id.client, clock: item.id.clock, type: shared._item.id,
            position: offset, run: item.content.str });
          offset += item.length;
          return;
        }
        const text = getTextCharacters(shared, offset);`],
    // Expand the original snapshot before mapping an appended transaction.
    ['const mapPositionMigration =', `
        const expandRun = c => c.run ? Array.from({length: c.run.length}, (_, i) => ({
          client: c.client, clock: c.clock + i, type: c.type, position: c.position + i, text: c.run[i]
        })) : c;
        const mapPositionMigration =`],
    ['source.characters.map((character)', '(pending ? source.characters.flatMap(expandRun) : source.characters).map((character)'],
    // Verify actual identities after reconciliation, including the parent position
    // checked by syncPositionElement. Any uncertainty restores the full pass.
    ['const desired = new Map(plan.characters', `
        const stable = new Set();
        if (plan.characters.some(c => c.run)) {
          const children = fragment.toArray(), blocks = new Map();
          const positions = new Map(plan.nodes.map(n => [n.id, n.position]));
          plan.doc.forEach((node, pos, i) => {
            const block = children[i];
            if (!(block instanceof Y.XmlElement) || positions.get(block._item.id) !== pos ||
                block.length !== 1 || node.childCount !== 1 || !node.firstChild.isText) return;
            blocks.set(pos + 1, [block.get(0), node.firstChild.text]);
          });
        // Earlier unsynchronized edits can leave other source characters needing the same destinations.
          let end = 0;
          const valid = plan.characters.every(c => {
            if (c.position === null || c.position < end) return false;
            end = c.position + (c.run?.length ?? 1);
            if (!c.run) return true;
            const [text, value] = blocks.get(c.position) || [];
            if (!(text instanceof Y.XmlText) || text._item.id !== c.type || value !== c.run) return false;
            const item = singleRun(text);
            if (!item || item.content.str !== c.run || !Y.compareIDs(item.id, c)) return false;
            stable.add(text);
            return true;
          });
          if (!valid) stable.clear();
          plan = {...plan, characters: valid ? plan.characters.filter(c => !c.run) : plan.characters.flatMap(expandRun)};
        }
        const desired = new Map(plan.characters`],
    ['const characters = syncPositionText(', 'const characters = stable.has(shared) ? [] : syncPositionText('],
    // Index live string items once. Resolve only clocks reached by history edges.
    ['getTextCharacters(child).forEach((character) => {', `
        const item = singleRun(child);
        if (item) return targets.set(item, typeId);
        getTextCharacters(child).forEach((character) => {`],
    ['connections.forEach((_, start)', `
        identities.forEach((id, key) => {
          if (live.has(key) || !Number.isSafeInteger(id.clock) || id.clock < 0 || id.clock >= Y.getState(doc.store, id.client)) return;
          const type = live.get(Y.getItem(doc.store, id));
          if (type) live.set(key, {client: id.client, clock: id.clock, type});
        });
        connections.forEach((_, start)`],
    ['//# sourceMappingURL=index.js.map', ''],
  ] as const
  for (const [source, replacement] of replacements) {
    const start = code.indexOf(source)
    if (start < 0 || start !== code.lastIndexOf(source)) {
      throw new Error(`Expected exactly once in the position binding: ${source}`)
    }
    code = code.slice(0, start) + replacement + code.slice(start + source.length)
  }
  return code
}
