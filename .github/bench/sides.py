"""sides.py <a|b|c> <source root>: changes the checkout of a measuring build. Never committed.
a, b, c: the rig's driver writes start and length of every document save. c also: a save does not look for projects that
name the document (the scan in the preparation), and the check in the slot does not compare its own scan with it."""
import sys
side, root = sys.argv[1], sys.argv[2]
def edit(path, pairs):
    text = open(root+'/'+path).read()
    for old, new in pairs:
        assert text.count(old) == 1, (path, text.count(old), old[:70])
        text = text.replace(old, new)
    open(root+'/'+path, 'w').write(text)
if side in 'ab':
    line = '\t\td.opStats(name).add(code, elapsed, cause, err != nil, timeout, example, vu.random)\n'
    edit('api/cmd/server/loadrig_drive_test.go', [(line, line+'''\t\tif name == "document.update" {
\t\t\tfmt.Fprintf(os.Stderr, "loadrig save start=%d ns=%d code=%d replica=%d\\n", began.UnixNano(), elapsed.Nanoseconds(), code, slices.Index(d.bases, base))
\t\t}
''')])
if side == 'c':  # On top of b.
    edit('api/internal/store/document_save_record_fence.go', [
        ('''\t\tscan := time.Now()
\t\treverse, err := e.reverseProjects(ctx, tx)
\t\tcountSaveStage("scan-prepare", scan, err)
\t\tif err != nil {
\t\t\treturn err
\t\t}
\t\te.saveFence.reverse = reverse
\t\tids = append(ids, reverse...)
''', ''),
        ('\t\t\tif !slices.Equal(reverse, f.reverse) {\n', '\t\t\tif f.reverse != nil && !slices.Equal(reverse, f.reverse) {\n')])
print('sides.py: changed for', side)
