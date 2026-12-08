package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const documentSnapshotCap = 16 << 20

type automaticDocumentCursor struct {
	Query string `json:"query"`
	Scope string `json:"scope"`
	UUID string `json:"uuid"`
	Revision uint64 `json:"completed_revision"`
	ScanRevision uint64 `json:"scan_revision"`
	SnapshotHash string `json:"snapshot_hash,omitempty"`
	FullScan bool `json:"full_scan"`
	LastFull time.Time `json:"last_full_scan"`
	Cursor documentCursor `json:"cursor"`
	LastStatus string `json:"last_status"`
	LastUpdate time.Time `json:"last_update"`
	Failures int `json:"failures"`
	Total int `json:"snapshot_messages"`
}

func documentReadFile(path string, cap int64) ([]byte,error) {
	st,err:=os.Stat(path)
	if err!=nil{return nil,err}
	if st.Size()>cap{return nil,fmt.Errorf("attachment index state file exceeds limit")}
	return os.ReadFile(path)
}

func documentAtomicFile(path string, data []byte) error {
	f,err:=os.CreateTemp(filepath.Dir(path),".document-state-")
	if err!=nil{return err}
	tmp:=f.Name()
	defer os.Remove(tmp)
	_,err=f.Write(data)
	if err==nil{err=f.Sync()}
	closeErr:=f.Close()
	if err!=nil{return err}
	if closeErr!=nil{return closeErr}
	return os.Rename(tmp,path)
}

func saveDocumentState(path string, state automaticDocumentCursor) error {
	raw,err:=json.Marshal(state)
	if err!=nil{return err}
	return documentAtomicFile(path,raw)
}

func documentRevision(raw []byte)(uint64,string,error){
	fields:=strings.Fields(string(raw))
	if len(fields)!=3{return 0,"",fmt.Errorf("unexpected notmuch count --lastmod output")}
	// Notmuch prints count, UUID, revision. Accept the alternate numeric
	// field order as well, but require a nonnumeric UUID.
	if _,err:=strconv.ParseUint(fields[0],10,64);err!=nil{return 0,"",fmt.Errorf("invalid notmuch message count")}
	for _,pair:=range [][2]int{{2,1},{1,2}}{
		n,err:=strconv.ParseUint(fields[pair[0]],10,64)
		uuid:=fields[pair[1]]
		if err==nil && len(uuid)==36 && strings.Count(uuid,"-")==4{
			valid:=true
			for _,r:=range uuid{if !strings.ContainsRune("0123456789abcdefABCDEF-",r){valid=false;break}}
			if valid{return n,uuid,nil}
		}
	}
	return 0,"",fmt.Errorf("invalid notmuch database revision")
}

func (s *Server) documentCurrentRevision(ctx context.Context,dir string)(uint64,string,error){
	ctx,cancel:=context.WithTimeout(ctx,15*time.Second);defer cancel()
	env:=append(documentEnv(dir),"NOTMUCH_CONFIG="+s.nm.config)
	raw,err:=documentCommand(ctx,dir,env,4096,"notmuch","count","--lastmod","*")
	if err!=nil{return 0,"",err}
	return documentRevision(raw)
}

// Freeze the candidate IDs before extracting anything. A changing Notmuch
// offset cannot then cause silent skips while a large archive is being read.
// The watermark is advanced only after the whole snapshot has been processed.
func(s *Server) documentBeginSnapshot(ctx context.Context,dir,query string,state automaticDocumentCursor,rev uint64,uuid string)(automaticDocumentCursor,[]string,error){
	full:=state.UUID!=uuid||state.Revision>rev||state.LastFull.IsZero()||time.Since(state.LastFull)>=7*24*time.Hour
	if state.UUID!=uuid||state.Revision>rev{state.Revision=0}
	q,err:=s.buildQuery(ctx,query,"",false)
	if err!=nil{return state,nil,err}
	if strings.TrimSpace(q)=="*"{q="tag:attachment"}else{q="("+q+") and tag:attachment"}
	if !full && state.Revision<rev{
		q=fmt.Sprintf("(%s) and lastmod:%d..%d",q,state.Revision+1,rev)
	}
	ctx,cancel:=context.WithTimeout(ctx,30*time.Second);defer cancel()
	env:=append(documentEnv(dir),"NOTMUCH_CONFIG="+s.nm.config)
	raw,err:=documentCommand(ctx,dir,env,documentSnapshotCap,"notmuch","--uuid="+uuid,"search","--format=json","--output=messages","--sort=oldest-first",q)
	if err!=nil{return state,nil,err}
	var ids []string
	if err=json.Unmarshal(raw,&ids);err!=nil{return state,nil,err}
	for _,id:=range ids{if strings.TrimSpace(id)==""{return state,nil,fmt.Errorf("empty message ID in notmuch snapshot")}}
	state.UUID=uuid
	state.ScanRevision=rev
	state.FullScan=full
	state.SnapshotHash=documentDigest(raw)
	state.Total=len(ids)
	state.Cursor=documentCursor{}
	state.LastStatus="snapshot_ready"
	state.LastUpdate=time.Now().UTC()
	if err=documentAtomicFile(filepath.Join(dir,"snapshot.json"),raw);err!=nil{return state,nil,err}
	if err=saveDocumentState(filepath.Join(dir,"cursor.json"),state);err!=nil{return state,nil,err}
	return state,ids,nil
}

// The optional worker never opens an IMAP connection. It checkpoints each
// bounded extraction and uses database revisions for subsequent scans.
func(s *Server) runDocumentIndexer(ctx context.Context){
	query:=strings.TrimSpace(os.Getenv("ATTACHMENT_INDEX_QUERY"))
	if query==""||s.documentDBPath()==""{return}
	if len(query)>4096{fmt.Fprintln(os.Stderr,"attachment index: automatic query exceeds 4096 bytes");return}
	interval:=30*time.Second
	if v:=os.Getenv("ATTACHMENT_INDEX_INTERVAL");v!=""{
		d,err:=time.ParseDuration(v)
		if err!=nil||d<15*time.Second{fmt.Fprintln(os.Stderr,"attachment index: invalid interval (minimum 15s)");return}
		interval=d
	}
	dir:=filepath.Dir(s.documentDBPath())
	if err:=os.MkdirAll(dir,0700);err!=nil{fmt.Fprintln(os.Stderr,"attachment index: cannot create index directory");return}
	cursorPath:=filepath.Join(dir,"cursor.json")
	snapshotPath:=filepath.Join(dir,"snapshot.json")
	state:=automaticDocumentCursor{Query:query}
	var ids []string
	if raw,err:=documentReadFile(cursorPath,65536);err==nil{
		var old automaticDocumentCursor
		if json.Unmarshal(raw,&old)==nil&&old.Query==query{state=old}
	}
	if state.SnapshotHash!=""{
		raw,err:=documentReadFile(snapshotPath,documentSnapshotCap)
		if err!=nil||documentDigest(raw)!=state.SnapshotHash||json.Unmarshal(raw,&ids)!=nil||len(ids)!=state.Total||state.Cursor.Offset<0||state.Cursor.Offset>len(ids){
			state.SnapshotHash="";state.Cursor=documentCursor{};ids=nil
		}
	}
	ticker:=time.NewTicker(interval);defer ticker.Stop()
	for{
		select{case <-ctx.Done():return;case <-ticker.C:}
		if s.syncBusy!=nil&&s.syncBusy(){continue}
		ready:=len(s.cfg.Accounts)>0
		status:=s.status()
		for _,account:=range s.cfg.Accounts{if !status[account.Name].Complete{ready=false}}
		if !ready{continue}
		scope:=documentDigest([]byte(s.excludeClause()))
		rev,uuid,err:=s.documentCurrentRevision(ctx,dir)
		if err!=nil{if ctx.Err()==nil{fmt.Fprintln(os.Stderr,"attachment index: cannot read database revision")};continue}
		if state.Scope!=scope||state.UUID!=""&&state.UUID!=uuid||state.Revision>rev||state.ScanRevision>rev{
			state=automaticDocumentCursor{Query:query,Scope:scope,UUID:uuid}
			ids=nil
		}
		if state.SnapshotHash==""{
			if state.UUID==uuid&&state.Revision==rev&&!state.LastFull.IsZero()&&time.Since(state.LastFull)<7*24*time.Hour{continue}
			next,list,e:=s.documentBeginSnapshot(ctx,dir,query,state,rev,uuid)
			if e!=nil{if ctx.Err()==nil{fmt.Fprintln(os.Stderr,"attachment index: cannot prepare snapshot")};continue}
			state,ids=next,list
		}
		started:=time.Now()
		for i:=0;i<10&&time.Since(started)<25*time.Second;i++{
			if ctx.Err()!=nil{return}
			if s.syncBusy!=nil&&s.syncBusy(){break}
			if state.Cursor.Offset>=len(ids){
				next:=state
				next.Revision=state.ScanRevision
				if next.FullScan{next.LastFull=time.Now().UTC()}
				next.SnapshotHash="";next.Cursor=documentCursor{};next.LastStatus="scan_complete";next.LastUpdate=time.Now().UTC()
				if saveDocumentState(cursorPath,next)==nil{state=next;ids=nil;_ = os.Remove(snapshotPath)}
				break
			}
			r,e:=s.indexDocumentStep(ctx,documentIndexArgs{Query:query,Cursor:state.Cursor,snapshotID:ids[state.Cursor.Offset]})
			if e!=nil{
				if ctx.Err()==nil&&e!=errDocumentBusy{fmt.Fprintln(os.Stderr,"attachment index: step failed")}
				break
			}
			next:=state
			next.Cursor=r.Next;next.LastStatus=r.Status;next.LastUpdate=time.Now().UTC()
			if r.Status=="failed"{next.Failures++;fmt.Fprintln(os.Stderr,"attachment index: one attachment could not be indexed")}
			if saveDocumentState(cursorPath,next)!=nil{fmt.Fprintln(os.Stderr,"attachment index: checkpoint failed");break}
			state=next
		}
	}
}
