package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"time"
	"strings"
	"testing"
)

func productOfficeZIP(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, body := range files {
		w, err := z.Create(name)
		if err != nil { t.Fatal(err) }
		if _, err := w.Write([]byte(body)); err != nil { t.Fatal(err) }
	}
	if err := z.Close(); err != nil { t.Fatal(err) }
	return b.Bytes()
}

func TestAttachmentOfficeNative(t *testing.T) {
	doc := productOfficeZIP(t, map[string]string{
		"[Content_Types].xml": "<Types/>",
		"word/document.xml": "<document xmlns:w=\"urn:test\"><w:p><w:r><w:t>Referință 1234567</w:t></w:r></w:p></document>",
		"word/header1.xml": "<hdr xmlns:w=\"urn:test\"><w:p><w:r><w:t>Antet</w:t></w:r></w:p></hdr>",
	})
	if documentKind("application/octet-stream", doc) != "docx" { t.Fatal("DOCX detection") }
	got, err := officeText(context.Background(), doc, "docx")
	if err != nil || !strings.Contains(got, "Referință 1234567") || !strings.Contains(got, "Antet") { t.Fatalf("%v: %s",err,got) }
	sheet := productOfficeZIP(t, map[string]string{
		"[Content_Types].xml":"<Types/>",
		"xl/workbook.xml":"<workbook xmlns:r=\"urn:rels\"><sheets><sheet name=\"Registru\" r:id=\"rId1\"/></sheets></workbook>",
		"xl/_rels/workbook.xml.rels":"<Relationships><Relationship Id=\"rId1\" Type=\"urn:test/worksheet\" Target=\"worksheets/sheet1.xml\"/></Relationships>",
		"xl/sharedStrings.xml":"<sst><si><t>Bujorului</t></si></sst>",
		"xl/worksheets/sheet1.xml":"<worksheet><sheetData><row><c r=\"A1\" t=\"s\"><v>0</v></c><c r=\"B1\"><v>1234567</v></c><c r=\"C1\"><f>SUM(B1)</f><v>1234567</v></c></row></sheetData></worksheet>",
	})
	if documentKind("application/octet-stream", sheet) != "xlsx" { t.Fatal("XLSX detection") }
	got,err=officeText(context.Background(),sheet,"xlsx")
	for _,want:=range []string{"Registru","A1: Bujorului","B1: 1234567","formula: SUM(B1)"}{
		if err!=nil||!strings.Contains(got,want){t.Fatalf("missing %q: %v: %s",want,err,got)}
	}
}

func TestAttachmentIndexProduct(t *testing.T) {
	requireDocumentTools(t,"notmuch","sqlite3","pdfinfo","pdftotext")
	ctx:=context.Background()
	raw:=documentFixturePDF()
	body:=func(id string)string{
		return "From: office@example.com\r\nTo: me@example.com\r\nSubject: Response\r\nMessage-ID: <"+id+">\r\nDate: Tue, 18 Aug 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n--B\r\nContent-Type: text/plain\r\n\r\nSee attached.\r\n--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=response.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(raw)+"\r\n--B--\r\n"
	}
	maildir,index,config:=newFixture(t,map[string][]string{"work/INBOX":{body("a@example.com"),body("b@example.com")}})
	s:=newServer(&Config{},newNotmuch(config),maildir)
	s.index=index
	for _,id:=range []string{"a@example.com","b@example.com"}{
		if _,_,err:=s.attachmentTextTool(ctx,nil,attachmentTextArgs{ID:id,Part:3,OCR:"never"});err!=nil{t.Fatal(err)}
	}
	var counts []struct{Content int; Sources int}
	if err:=s.documentSQL(ctx,false,"SELECT (SELECT count(*) FROM content) AS Content,(SELECT count(*) FROM sources) AS Sources;",&counts);err!=nil{t.Fatal(err)}
	if len(counts)!=1||counts[0].Content!=1||counts[0].Sources!=2{t.Fatalf("dedup: %+v",counts)}
	expr,err:=documentFTSQuery("1234567",false);if err!=nil{t.Fatal(err)}
	hits,err:=s.documentSearch(ctx,expr,10,0)
	if err!=nil||len(hits)!=2{t.Fatalf("hits: %+v %v",hits,err)}
	res,_,err:=s.searchAttachmentsTool(ctx,nil,documentSearchArgs{Text:"1234567",Query:"id:a@example.com"})
	if err!=nil{t.Fatal(err)}
	got:=resultText(t,res)
	if !strings.Contains(got,"a@example.com")||strings.Contains(got,"b@example.com"){t.Fatalf("mail filter: %s",got)}
	r,err:=s.indexDocumentStep(ctx,documentIndexArgs{Query:"from:office@example.com"})
	if err!=nil||r.Status!="indexed"{t.Fatalf("incremental: %+v %v",r,err)}
	// Real Notmuch revision tracking: a frozen snapshot includes both
	// messages; after a tag change the incremental snapshot includes only
	// the changed message.
	dir:=t.TempDir()
	rev,uuid,err:=s.documentCurrentRevision(ctx,dir)
	if err!=nil{t.Fatal(err)}
	state,ids,err:=s.documentBeginSnapshot(ctx,dir,"from:office@example.com",automaticDocumentCursor{},rev,uuid)
	if err!=nil||len(ids)!=2{t.Fatalf("initial snapshot: %+v %v",ids,err)}
	state.Revision=rev
	state.LastFull=time.Now()
	cmd:=exec.Command("notmuch","tag","+document-revision-test","id:b@example.com")
	cmd.Env=append(os.Environ(),"NOTMUCH_CONFIG="+config)
	if b,e:=cmd.CombinedOutput();e!=nil{t.Fatalf("tag fixture: %v: %s",e,b)}
	newRev,newUUID,err:=s.documentCurrentRevision(ctx,dir)
	if err!=nil||newRev<=rev||newUUID!=uuid{t.Fatalf("revision: %d %q %v",newRev,newUUID,err)}
	_,ids,err=s.documentBeginSnapshot(ctx,dir,"from:office@example.com",state,newRev,uuid)
	if err!=nil||len(ids)!=1||canonicalDocumentID(ids[0])!="b@example.com"{t.Fatalf("incremental snapshot: %+v %v",ids,err)}
	// SQLite literals and FTS quoting must not treat a search as SQL.
	expr,err=documentFTSQuery("' OR 1=1; --",true);if err!=nil{t.Fatal(err)}
	if _,err=s.documentSearch(ctx,expr,10,0);err!=nil{t.Fatal(err)}
}
