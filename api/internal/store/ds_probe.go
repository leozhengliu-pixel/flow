package store
import(
"context"
"fmt"
"runtime"
"strings"
"sync"
"sync/atomic"
"strconv"
)
type dsKey struct{}
type DSProbe struct { Name string; Last string; Since int }
func (p *DSProbe) Context(ctx context.Context)context.Context{return context.WithValue(ctx,dsKey{},p)}
func dsProbe(ctx context.Context)*DSProbe{p,_:=ctx.Value(dsKey{}).(*DSProbe);return p}
var dsActive atomic.Bool
var dsMu sync.Mutex
var dsHeld sync.Map
func dsG()string{var b [64]byte;n:=runtime.Stack(b[:],false);return strings.Fields(string(b[:n]))[1]}
func dsLock(m *coldWriteMutex){if dsActive.Load(){dsHeld.Store(m,dsG())}}
func dsUnlock(m *coldWriteMutex){dsHeld.Delete(m)}
func dsOwn()string{g:=dsG();own:="0";dsHeld.Range(func(_,v any)bool{if g==v{own="1";return false};return true});return own}
type dsWrite struct{name string;rev int64;inCommit bool}
var dsCurrent map[*sqlTx]*dsWrite
var dsCommits []dsWrite
var dsCounts map[string]int
func DSStart(){dsMu.Lock();defer dsMu.Unlock();dsCurrent=map[*sqlTx]*dsWrite{};dsCommits=nil;dsCounts=map[string]int{};dsActive.Store(true)}
func DSStop()string{dsActive.Store(false);dsMu.Lock();defer dsMu.Unlock();return fmt.Sprint(dsCounts)}
func dsPath(ctx context.Context,o bool,step string){
 if dsActive.Load(){if p:=dsProbe(ctx);p!=nil && strings.HasPrefix(p.Name,"E"){k:=fmt.Sprintf("%s%t%s",step,o,dsOwn());dsMu.Lock();dsCounts[k]++;dsMu.Unlock()}}
}
func dsStack() string{
 var pcs [48]uintptr
 n:=runtime.Callers(2,pcs[:]); frames:=runtime.CallersFrames(pcs[:n])
 for {f,more:=frames.Next()
 for _,v:=range []string{"commitRows","CreateProjectRecord","writeProjectSummary","mutateIssueDiscussion","createIssueRows","updateIssueRows","createBoundedIssueRecords","UpdateIssueRecord","mutateBoundedIssueDiscussion","mutateBoundedScopedImage","MutateIssueCommentCreation","sequenceBatch","sequenceEvents","writeSmallRecord","writeBoundedProject","CreateIssueRecords","mutateBoundedPortfolio","MutateWorkspace"}{if strings.Contains(f.Function,"."+v){return v}}
 if !more {break}}
 return "other"
}
func dsTag(tx *sqlTx){
 if !dsActive.Load(){return}
 if tx.dsName!=""{return}
 p:=dsProbe(tx.context());route:="?";if p!=nil{route=p.Name}
 fn:=dsStack();if tx.numbering{fn="number"}
 lock:=dsOwn()
 tx.dsName=route+"/"+fn+lock
}
func dsBegin(tx *sqlTx){
 if !dsActive.Load(){return}
 dsTag(tx)
 dsMu.Lock();defer dsMu.Unlock()
 if dsCurrent[tx]!=nil{return}
 dsCurrent[tx]=&dsWrite{name:tx.dsName}
 if !tx.numbering {dsCounts[tx.dsName[:1]+tx.dsName[strings.Index(tx.dsName,"/"):]]++}
}
func dsBase(ctx context.Context){if p:=dsProbe(ctx);p!=nil{dsMu.Lock();p.Since=len(dsCommits);dsMu.Unlock()}}
func dsBefore(tx *sqlTx){
 if !dsActive.Load(){return}
 dsMu.Lock();defer dsMu.Unlock()
 if w:=dsCurrent[tx];w!=nil{
  w.inCommit=true;if tx.dsMeta{w.rev=-1}
  for _,c:=range tx.metadataCommitStamps{if c.ownAdvance>0{w.rev=c.value.revision}}
 }
}
func dsEnd(tx *sqlTx,success bool){
 if !dsActive.Load(){return}
 dsMu.Lock();defer dsMu.Unlock()
 if w:=dsCurrent[tx];w!=nil{if success{dsCommits=append(dsCommits,*w)};delete(dsCurrent,tx)}
}
func dsLost(tx *sqlTx,code string,base,final int64){
 p:=dsProbe(tx.context());if p==nil || !strings.HasPrefix(p.Name,"E"){return}
 dsMu.Lock();defer dsMu.Unlock();wr:=tx.dsName
 s:=wr+" "+code
 if code=="stamp"{s+=fmt.Sprintf("%d-%d",base,final)}
 for t,w:=range dsCurrent{if tx!=t && (code!="stamp" || w.inCommit){s+=" @"+w.name;if w.inCommit{s+="~"}}}
 for i:=p.Since;i<len(dsCommits);i++{w:=dsCommits[i];if code=="stamp" && w.rev==0{continue};s+=" +"+w.name+"."+strconv.FormatInt(w.rev,10)}
 p.Last=s
}
