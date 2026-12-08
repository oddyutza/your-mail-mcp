package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type documentPart struct {
	Part int
	MIME string
	Filename string
}

func documentParts(meta []byte) ([]documentPart,error) {
	var v any
	if err := json.Unmarshal(meta,&v); err != nil { return nil,err }
	var parts []documentPart
	var walk func(any)
	walk = func(value any) {
		switch x := value.(type) {
		case []any:
			for _, child := range x { walk(child) }
		case map[string]any:
			if id,ok:=x["id"].(float64);ok {
				ct,_:=x["content-type"].(string)
				name,_:=x["filename"].(string)
				if id>=1 && ct!="" && name!="" {
					if documentCandidate(ct,name) { parts=append(parts,documentPart{int(id),ct,name}) }
				}
			}
			// Only structural children; never descend into arbitrary metadata.
			for _, field := range []string{"body","content"} {
				if children,ok:=x[field].([]any);ok { walk(children) }
			}
		}
	}
	walk(v)
	sort.Slice(parts,func(i,j int)bool{return parts[i].Part<parts[j].Part})
	return parts,nil
}

func documentCandidate(ct,name string) bool {
	ct=strings.ToLower(strings.TrimSpace(strings.SplitN(ct,";",2)[0]))
	switch ct {
	case "application/pdf","image/png","image/jpeg","image/jpg","image/bmp","image/x-bmp","image/x-ms-bmp","image/x-windows-bmp",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return true
	case "application/octet-stream","application/zip":
		switch strings.ToLower(filepath.Ext(name)) {
		case ".pdf",".png",".jpg",".jpeg",".bmp",".docx",".xlsx":return true
		}
	}
	return false
}

func (s *Server) documentMeta(ctx context.Context,dir,q string)([]byte,error) {
	env:=append(documentEnv(dir),"NOTMUCH_CONFIG="+s.nm.config)
	return documentCommand(ctx,dir,env,documentMetaCap,"notmuch","show","--format=json","--body=true","--entire-thread=false",q)
}
func (s *Server) documentRaw(ctx context.Context,dir,q string,part int)([]byte,error) {
	env:=append(documentEnv(dir),"NOTMUCH_CONFIG="+s.nm.config)
	return documentCommand(ctx,dir,env,documentInputCap,"notmuch","show",fmt.Sprintf("--part=%d",part),"--format=raw",q)
}
var documentNextPage=regexp.MustCompile(`\n\[More PDF pages available: start_page=([0-9]+)\]\n$`)
func documentContinuation(body string)int {
	match:=documentNextPage.FindStringSubmatch(body)
	if len(match)!=2{return 0}
	n,_:=strconv.Atoi(match[1])
	return n
}
func canonicalDocumentID(id string) string {
	return strings.TrimSuffix(strings.TrimPrefix(id,"<"),">")
}

// A normal attachment_text request remains usable if optional storage is
// unavailable. A bulk index request must not claim success if persistence fails.
func (s *Server) extractStoredDocument(ctx context.Context,dir,q string, p documentPart, a attachmentTextArgs, requireStore bool)(documentCacheRow,string,bool,error) {
	raw,err:=s.documentRaw(ctx,dir,q,p.Part)
	if err!=nil{return documentCacheRow{},"",false,err}
	kind:=documentKind(p.MIME,raw)
	if kind=="" {return documentCacheRow{},"",false,fmt.Errorf("unsupported attachment format or mismatched file signature")}
	a.ID=canonicalDocumentID(a.ID)
	digest:=documentDigest(raw)
	key:=documentKey(digest,kind,a)
	row,hit,cacheErr:=s.documentCached(ctx,key)
	if cacheErr!=nil && requireStore {return row,kind,false,fmt.Errorf("%w: %v",errDocumentStore,cacheErr)}
	if !hit {
		body,e:=extractDocument(ctx,dir,kind,raw,a)
		if e!=nil{return row,kind,false,e}
		row=documentCacheRow{Body:body,NextPage:documentContinuation(body)}
	}
	stored:=false
	if s.index!="" && len(a.ID)<=1024 {
		e:=s.documentRemember(ctx,key,digest,p.Filename,a,row)
		if e!=nil && requireStore{return row,kind,false,fmt.Errorf("%w: %v",errDocumentStore,e)}
		stored=e==nil
	} else if requireStore {return row,kind,false,errDocumentStore}
	return row,kind,stored,nil
}

type documentSearchArgs struct {
	Text string `json:"text" jsonschema:"Words to match in extracted attachment contents, accent insensitive. All words must match."`
	Phrase bool `json:"phrase,omitempty" jsonschema:"Match the whole text as a phrase instead of ANDing words."`
	Query string `json:"query,omitempty" jsonschema:"Optional Notmuch mail filter, e.g. from:office@example.com and date:2023..2026."`
	Account string `json:"account,omitempty"`
	IncludeExcluded bool `json:"include_excluded,omitempty"`
	Limit int `json:"limit,omitempty" jsonschema:"Maximum candidates per request, default 10, maximum 20."`
	Offset int `json:"offset,omitempty" jsonschema:"Candidate offset returned by the previous request."`
}

func (s *Server) searchAttachmentsTool(ctx context.Context,_ *mcp.CallToolRequest,a documentSearchArgs)(*mcp.CallToolResult,any,error){
	expr,err:=documentFTSQuery(a.Text,a.Phrase);if err!=nil{return nil,nil,err}
	if a.Limit==0{a.Limit=10}
	if a.Limit<1||a.Limit>20||a.Offset<0||a.Offset>10_000_000{return nil,nil,fmt.Errorf("invalid attachment search limit or offset")}
	filter:=strings.TrimSpace(a.Query)
	if filter==""||filter=="*"{filter=""}
	if filter!="" {if err:=validateQuery(filter);err!=nil{return nil,nil,err}}
	if a.Account!=""{if err:=s.knownAccount(a.Account);err!=nil{return nil,nil,err}}
	ctx,cancel:=context.WithTimeout(ctx,45*time.Second);defer cancel()
	rows,err:=s.documentSearch(ctx,expr,a.Limit,a.Offset);if err!=nil{return nil,nil,err}
	dir,err:=os.MkdirTemp("","your-mail-search-");if err!=nil{return nil,nil,err};defer os.RemoveAll(dir)
	type verification struct{valid bool}
	verified:=map[string]verification{}
	hits:=make([]documentHit,0,len(rows))
	unverified:=0
	for _,hit:=range rows {
		if ctx.Err()!=nil{return nil,nil,ctx.Err()}
		key:=fmt.Sprintf("%s:%d:%s",hit.ID,hit.Part,hit.Digest)
		check,ok:=verified[key]
		if !ok {
			q,e:=messageQuery(hit.ID)
			if e!=nil{unverified++;continue}
			if filter!=""{q="("+q+") and ("+filter+")"}
			q,e=s.buildQuery(ctx,q,a.Account,a.IncludeExcluded)
			if e!=nil{return nil,nil,e}
			// Revalidate the live MIME bytes, not just Message-ID. This
			// keeps removed, excluded or changed messages out of results.
			raw,e:=s.documentRaw(ctx,dir,q,hit.Part)
			check=verification{e==nil && documentDigest(raw)==hit.Digest}
			verified[key]=check
		}
		if check.valid{hits=append(hits,hit)}else{unverified++}
	}
	result:=map[string]any{"hits":hits,"candidates_checked":len(rows),"filtered_or_unverifiable":unverified,"coverage":"Only extracted/indexed page ranges are searchable. Use index_attachments to expand coverage."}
	if len(rows)==a.Limit{result["next_offset"]=a.Offset+len(rows)}
	payload,_:=json.Marshal(result)
	return page(string(payload),0,0),nil,nil
}

type documentCursor struct {
	Offset int `json:"message_offset"`
	MessageID string `json:"message_id,omitempty"`
	Part int `json:"part"`
	Page int `json:"start_page"`
}
type documentIndexArgs struct {
	Query string `json:"query" jsonschema:"Explicit Notmuch mail query, e.g. from:office@example.com. Use * only to scan the entire archive."`
	Account string `json:"account,omitempty"`
	Cursor documentCursor `json:"cursor,omitempty" jsonschema:"Pass next_cursor from the previous call, with the same query and account."`
	MaxSteps int `json:"max_steps,omitempty" jsonschema:"Bound the number of indexing steps, default 5, max 20. A step indexes up to three PDF pages or advances past a message."`
}
type documentIndexResult struct {
	Done bool `json:"done"`
	Next documentCursor `json:"next_cursor"`
	ID string `json:"message_id,omitempty"`
	Part int `json:"part,omitempty"`
	Filename string `json:"filename,omitempty"`
	Status string `json:"status"`
	Error string `json:"error,omitempty"`
}
var errDocumentBusy=errors.New("document extractor busy; retry after current request")
var errDocumentStore=errors.New("attachment index storage unavailable")

// One bounded page range per step. No long-running MCP calls, and an
// interrupted step is safe to retry because content/source keys are stable.
func (s *Server) indexDocumentStep(ctx context.Context,a documentIndexArgs)(documentIndexResult,error){
	r:=documentIndexResult{Next:a.Cursor}
	if strings.TrimSpace(a.Query)=="" {return r,fmt.Errorf("an explicit Notmuch query is required")}
	c:=a.Cursor
	if c.Offset<0||c.Offset>10_000_000||c.Part<0||c.Page<0||c.Page>1_000_000{return r,fmt.Errorf("invalid attachment cursor")}
	q,err:=s.buildQuery(ctx,a.Query,a.Account,false);if err!=nil{return r,err}
	if strings.TrimSpace(q)=="*" {q="tag:attachment"}else{q="("+q+") and tag:attachment"}
	select{case documentSlot<-struct{}{}:defer func(){<-documentSlot}();default:return r,errDocumentBusy}
	parent:=ctx
	ctx,cancel:=context.WithTimeout(ctx,documentTimeout);defer cancel()
	dir,err:=os.MkdirTemp("","your-mail-index-");if err!=nil{return r,err};defer os.RemoveAll(dir)
	env:=append(documentEnv(dir),"NOTMUCH_CONFIG="+s.nm.config)
	out,err:=documentCommand(ctx,dir,env,documentMetaCap,"notmuch","search","--format=json","--output=messages","--sort=oldest-first","--limit=1",fmt.Sprintf("--offset=%d",c.Offset),q)
	if err!=nil{return r,err}
	var ids []string
	if err=json.Unmarshal(out,&ids);err!=nil{return r,err}
	if len(ids)==0{r.Done=true;r.Status="scan_complete";return r,nil}
	r.ID=canonicalDocumentID(ids[0])
	if c.MessageID!=""&&c.MessageID!=r.ID{c.Part=0;c.Page=0}
	if len(r.ID)>1024{return r,fmt.Errorf("message ID exceeds document index limit")}
	mq,err:=messageQuery(r.ID);if err!=nil{return r,err}
	mq,err=s.buildQuery(ctx,mq,a.Account,false);if err!=nil{return r,err}
	meta,err:=s.documentMeta(ctx,dir,mq);if err!=nil{return r,err}
	parts,err:=documentParts(meta);if err!=nil{return r,err}
	for _,p:=range parts{
		if p.Part<c.Part{continue}
		start:=1
		if p.Part==c.Part&&c.Page>0{start=c.Page}
		r.Part=p.Part;r.Filename=p.Filename
		args:=attachmentTextArgs{ID:r.ID,Part:p.Part,StartPage:start,PageCount:3,OCR:"auto"}
		row,_,_,e:=s.extractStoredDocument(ctx,dir,mq,p,args,true)
		if e!=nil{
			if errors.Is(e,errDocumentStore)||parent.Err()!=nil{return r,e}
			// Explicit failure, not a silently completed scan. Caller can
			// retry or advance past an unsupported/corrupt attachment.
			r.Status="failed";r.Error=e.Error()
			r.Next=documentCursor{Offset:c.Offset,MessageID:r.ID,Part:p.Part+1,Page:1}
			return r,nil
		}
		r.Status="indexed"
		if row.NextPage>start{r.Next=documentCursor{Offset:c.Offset,MessageID:r.ID,Part:p.Part,Page:row.NextPage}}else{r.Next=documentCursor{Offset:c.Offset,MessageID:r.ID,Part:p.Part+1,Page:1}}
		return r,nil
	}
	r.Status="message_complete";r.Next=documentCursor{Offset:c.Offset+1}
	return r,nil
}

func(s *Server) indexAttachmentsTool(ctx context.Context,_ *mcp.CallToolRequest,a documentIndexArgs)(*mcp.CallToolResult,any,error){
	if a.MaxSteps==0{a.MaxSteps=5}
	if a.MaxSteps<1||a.MaxSteps>20{return nil,nil,fmt.Errorf("max_steps must be 1..20")}
	ctx,cancel:=context.WithTimeout(ctx,45*time.Second);defer cancel()
	steps:=make([]documentIndexResult,0,a.MaxSteps)
	done:=false
	var stopped string
	for i:=0;i<a.MaxSteps;i++{
		if ctx.Err()!=nil{stopped="time budget exhausted; continue using next_cursor";break}
		r,err:=s.indexDocumentStep(ctx,a)
		if err!=nil{
			if len(steps)==0{return nil,nil,err}
			stopped=err.Error();break
		}
		steps=append(steps,r)
		a.Cursor=r.Next
		if r.Done{done=true;break}
	}
	out,_:=json.Marshal(map[string]any{"done":done,"next_cursor":a.Cursor,"steps":steps,"stopped":stopped})
	return page(string(out),0,0),nil,nil
}

func(s *Server) attachmentIndexStatusTool(ctx context.Context,_ *mcp.CallToolRequest,_ struct{})(*mcp.CallToolResult,any,error){
	var rows []map[string]any
	err:=s.documentSQL(ctx,false,"SELECT (SELECT count(*) FROM content) AS unique_ranges,(SELECT count(*) FROM sources) AS source_ranges,(SELECT count(DISTINCT message_id) FROM sources) AS messages;", &rows)
	if err!=nil{return nil,nil,err}
	if len(rows)==0{rows=[]map[string]any{{"unique_ranges":0,"source_ranges":0,"messages":0}}}
	result:=map[string]any{"counts":rows[0],"automatic_query":os.Getenv("ATTACHMENT_INDEX_QUERY"),"coverage":"Indexed ranges only; not a count of all attachments."}
	if f,e:=os.Stat(s.documentDBPath());e==nil{result["database_bytes"]=f.Size()}
	if path:=s.documentDBPath();path!="" {
		if raw,e:=os.ReadFile(filepath.Join(filepath.Dir(path),"cursor.json"));e==nil&&len(raw)<=8192{
			var state any;if json.Unmarshal(raw,&state)==nil{result["automatic_cursor"]=state}
		}
	}
	out,_:=json.Marshal(result);return page(string(out),0,0),nil,nil
}

type automaticDocumentCursor struct{
	Query string `json:"query"`
	Cursor documentCursor `json:"cursor"`
	LastStatus string `json:"last_status"`
	LastUpdate time.Time `json:"last_update"`
	Failures int `json:"failures"`
}

// Automatic indexing is opt-in. It scans oldest first in small resumable
// steps, then repeats the scan to catch late-arriving messages. It never
// runs against an active sync and has no access to the IMAP provider.
func(s *Server) runDocumentIndexer(ctx context.Context){
	query:=strings.TrimSpace(os.Getenv("ATTACHMENT_INDEX_QUERY"))
	if query==""||s.documentDBPath()==""{return}
	interval:=30*time.Second
	if v:=os.Getenv("ATTACHMENT_INDEX_INTERVAL");v!=""{
		d,e:=time.ParseDuration(v);if e!=nil||d<15*time.Second{fmt.Fprintln(os.Stderr,"attachment index: invalid interval (minimum 15s)");return};interval=d
	}
	dir:=filepath.Dir(s.documentDBPath())
	if e:=os.MkdirAll(dir,0700);e!=nil{fmt.Fprintln(os.Stderr,"attachment index: cannot create index directory");return}
	path:=filepath.Join(dir,"cursor.json")
	state:=automaticDocumentCursor{Query:query}
	if raw,e:=os.ReadFile(path);e==nil&&len(raw)<=8192{
		var old automaticDocumentCursor
		if json.Unmarshal(raw,&old)==nil&&old.Query==query{state=old}
	}
	ticker:=time.NewTicker(interval);defer ticker.Stop()
	for{
		select{case <-ctx.Done():return;case <-ticker.C:}
		if s.syncBusy!=nil&&s.syncBusy(){continue}
		ready:=len(s.cfg.Accounts)>0
		status:=s.status()
		for _,account:=range s.cfg.Accounts{if !status[account.Name].Complete{ready=false}}
		if !ready{continue}
		// After a full pass, wait an hour before re-scanning cached ranges.
		if state.LastStatus=="scan_complete"&&time.Since(state.LastUpdate)<time.Hour{continue}
		started:=time.Now()
		// Native text/cache hits are cheap. Process up to ten steps per
		// tick, with a soft wall budget; each individual step has its own
		// hard deadline. Persist progress after each step.
		for i:=0;i<10&&time.Since(started)<25*time.Second;i++{
			if ctx.Err()!=nil{return}
			if s.syncBusy!=nil&&s.syncBusy(){break}
			r,e:=s.indexDocumentStep(ctx,documentIndexArgs{Query:query,Cursor:state.Cursor})
			if e!=nil{
				if !errors.Is(e,errDocumentBusy)&&ctx.Err()==nil{fmt.Fprintln(os.Stderr,"attachment index: step failed")}
				break
			}
			state.Cursor=r.Next;state.LastStatus=r.Status;state.LastUpdate=time.Now().UTC()
			if r.Status=="failed"{state.Failures++;fmt.Fprintln(os.Stderr,"attachment index: one attachment could not be indexed")}
			if r.Done{state.Cursor=documentCursor{}}
			payload,_:=json.Marshal(state)
			f,e:=os.CreateTemp(dir,"cursor-");if e!=nil{break}
			tmp:=f.Name();_,e=f.Write(payload);closeErr:=f.Close()
			if e==nil&&closeErr==nil{e=os.Rename(tmp,path)}
			_ = os.Remove(tmp)
			if e!=nil||closeErr!=nil||r.Done{break}
		}
	}
}
