from pathlib import Path
import json,sys
base=Path.cwd()
d=base.parent/'timing'
d.mkdir()
overlay={}
def probe(file,pairs,extra=''):
 p=base/file
 t=p.read_text()
 for a,b in pairs:
  assert t.count(a)==1,(p,a,t.count(a))
  t=t.replace(a,b)
 out=d/p.name
 out.write_text(t+extra)
 overlay[str(p)]=str(out)
def start(k,n,prefix=''):
 return k,prefix+'SaveTimingMark(ctx,'+str(n)+')\n'+k
def finish(k,n,prefix=''):
 return k,k+'\n'+prefix+'SaveTimingMark(ctx,'+str(n)+')'
probe('internal/store/resident_document_write.go',[
 ('release, err := s.db.documentSaves.lockContext(wait, workspace)', '''SaveTimingMark(ctx,1)
	release, err := s.db.documentSaves.lockContext(wait, workspace)
	SaveTimingMark(ctx,2)'''),
 ('err = edit.prepare(ctx, payload, mutate, webhookEnabled)', '''SaveTimingMark(ctx,4)
	err = edit.prepare(ctx, payload, mutate, webhookEnabled)
	SaveTimingMark(ctx,7)'''),
 ('err = edit.commit(ctx, outcome)', '''SaveTimingMark(ctx,8)
	err = edit.commit(ctx, outcome)
	SaveTimingMark(ctx,11)'''),
 ('func (e *residentDocumentEdit) lockEditorSaveEpoch(ctx context.Context, tx *sqlTx) error {','''func (e *residentDocumentEdit) lockEditorSaveEpoch(ctx context.Context, tx *sqlTx) error {
	SaveTimingMark(ctx,9)
	defer SaveTimingMark(ctx,10)'''),
 start('if err := e.lockEditorSave(ctx, tx); err != nil {',17),
 start('if err := e.writeRows(ctx, tx); err != nil {',18),
 start('return e.commitEditorSave(ctx, tx, baseStamp, outcome)',19),
],'''
type saveTimingKey struct{}
type SaveTiming struct {
 Start time.Time
 Marks [21]int64
 Attempts [3]int
 Guard [2]int
 Slow [3]int64
 mu sync.Mutex
}
func TrackSaveTiming(ctx context.Context, t *SaveTiming) context.Context {
 return context.WithValue(ctx,saveTimingKey{},t)
}
func SaveTimingMark(ctx context.Context,i int) {
 t,_:=ctx.Value(saveTimingKey{}).(*SaveTiming)
 if t==nil{return}
 t.mu.Lock()
 defer t.mu.Unlock()
 if i==21 {
  if t.Marks[9]>t.Marks[10]{t.Guard[1]++}else{t.Guard[0]++}
  return
 }
 if i==1{t.Attempts[0]++}
 if i==4{t.Attempts[1]++}
 if i==8{t.Attempts[2]++}
 t.Marks[i]=time.Since(t.Start).Nanoseconds()
}
func measureSaveSQL(ctx context.Context,kind int64)func(){
 t,_:=ctx.Value(saveTimingKey{}).(*SaveTiming)
 if t==nil{return func(){}}
 start:=time.Now()
 return func(){
  n:=time.Since(start).Nanoseconds()
  if n < 1000000{return}
  t.mu.Lock()
  if n>t.Slow[0]{t.Slow=[3]int64{n,kind,start.Sub(t.Start).Nanoseconds()}}
  t.mu.Unlock()
 }
}
func (t *SaveTiming) Values() []int64 {
 t.mu.Lock()
 defer t.mu.Unlock()
 v:=append([]int64{},t.Marks[:]...)
 for _,i:=range t.Attempts{v=append(v,int64(i))}
 for _,i:=range t.Guard{v=append(v,int64(i))}
 return append(v,t.Slow[:]...)
}
''')
file='internal/store/document_save_record_fence.go'
k='func (e *residentDocumentEdit) recheckDocumentAccess(ctx context.Context, a *smallRecordAttempt) error {'
target='if authority := writeAuthorityFrom(ctx); authority != nil {\n\t\tif authority.workspace'
probe(file,[
 start(target,5),
 start('if e.store.webhookConfigured() {',6),
 start('initial, _, err := e.saveAccessStamp(ctx)',13),
 start('if err := e.readSaveSnapshot(ctx, tx); err != nil {',14),
 start('return e.runCallback(ctx, payload, mutate, webhook, data.ViewerRole, data.ViewerTeamIDs, e.actor.ID != "")',15),
 start('if !e.installSave(ctx, capture) {',20),
]+([finish(k,21)] if k in Path(file).read_text() else []))
probe('cmd/server/route_write_mode.go',[
 ('err = authority.CheckDeadline()', 'err = authority.CheckDeadline()\n\t\t\tstore.SaveTimingMark(r.Context(),3)')])
file='internal/store/database.go'
keys=['func (d *sqlDatabase) BeginTx(', 'func (d *sqlDatabase) QueryRowContext(', 'func (d *sqlDatabase) QueryContext(', 'func (d *sqlDatabase) ExecContext(', 'func (tx *sqlTx) QueryRowContext(', 'func (tx *sqlTx) QueryContext(', 'func (tx *sqlTx) ExecContext(']
s=Path(file).read_text().splitlines()
pairs=[]
for n,prefix in enumerate(keys,1):
 key,=[line for line in s if line.startswith(prefix)]
 assert key.endswith('{') and 'ctx context.Context' in key
 pairs.append((key,key+'\n\tdefer measureSaveSQL(ctx,'+str(n)+')()'))
probe(file,pairs)
probe('cmd/server/document_save_budget_test.go',[
 ('start := make(chan struct{})','start := make(chan struct{})\n\torigin:=time.Now()'),
 ('if inserted, err := repo.AppendDocumentCollaborationUpdate(', 'appendBegan:=time.Now()\n\t\t\t\tif inserted, err := repo.AppendDocumentCollaborationUpdate('),
 ('input := map[string]any{"content": content,', 'appendCost:=time.Since(appendBegan)\n\t\t\t\tinput := map[string]any{"content": content,'),
 ('began := time.Now()\n\t\t\t\thandler.ServeHTTP(w, r)', '''clock:=&store.SaveTiming{}
				r=r.WithContext(store.TrackSaveTiming(r.Context(),clock))
				began := time.Now()
				clock.Start=began
				handler.ServeHTTP(w, r)'''),
 ('elapsed := time.Since(began)', '''elapsed := time.Since(began)
				values:=clock.Values()
				values[0]=began.Sub(origin).Nanoseconds()
				values[16]=appendCost.Nanoseconds()
				values[12]=elapsed.Nanoseconds()
				fmt.Printf("TIMED %d %d %v\\n", writer,n,values)''')])
(d/'overlay.json').write_text(json.dumps({'Replace':overlay}))

