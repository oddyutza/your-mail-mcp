package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The independent FTS store is deliberately not a Notmuch database. The
// underlying MIME bytes are hashed before reuse; settings and extractor
// version are included so a cached OCR result cannot masquerade as native text.
const documentCacheVersion = "1"
const documentDBName = "attachment-index-v1"
const documentSchema = `
CREATE TABLE IF NOT EXISTS content (
  id INTEGER PRIMARY KEY, key TEXT UNIQUE NOT NULL, digest TEXT NOT NULL, body TEXT NOT NULL, next_page INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sources (
  message_id TEXT NOT NULL, part INTEGER NOT NULL, first_page INTEGER NOT NULL,
  page_count INTEGER NOT NULL, mode TEXT NOT NULL, filename TEXT NOT NULL,
  key TEXT NOT NULL REFERENCES content(key),
  PRIMARY KEY(message_id,part,first_page,page_count,mode)
);
CREATE INDEX IF NOT EXISTS sources_key ON sources(key);
CREATE VIRTUAL TABLE IF NOT EXISTS document_fts USING fts5(
  key UNINDEXED, body, tokenize='unicode61 remove_diacritics 2'
);
`

type documentCacheRow struct {
	Body string `json:"body"`
	NextPage int `json:"next_page"`
}

func documentDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func documentKey(digest, kind string, a attachmentTextArgs) string {
	return fmt.Sprintf("%s:%s:%s:%d:%d:%s", documentCacheVersion, digest, kind, a.StartPage, a.PageCount, a.OCR)
}

// Hex literals are safe for arbitrary Unicode, quotes, NULs and SQLite CLI
// dot commands. No email text, filename or search phrase is interpolated as SQL.
func documentSQLText(s string) string {
	return "CAST(X'"+hex.EncodeToString([]byte(s))+"' AS TEXT)"
}

func (s *Server) documentDBPath() string {
	if s.index == "" { return "" }
	return filepath.Join(s.index, documentDBName, "documents.sqlite3")
}

func (s *Server) documentSQL(ctx context.Context, write bool, sql string, result any) error {
	path := s.documentDBPath()
	if path == "" { return fmt.Errorf("attachment index directory is unavailable") }
	path, err := filepath.Abs(path)
	if err != nil { return err }
	dir := filepath.Dir(path)
	if write {
		if err := os.MkdirAll(dir, 0700); err != nil { return err }
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil { return err }
		if err := f.Close(); err != nil { return err }
	} else {
		if _, err := os.Stat(path); os.IsNotExist(err) { return nil } else if err != nil { return err }
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"-batch", "-bail", "-json", "-init", "/dev/null", "-cmd", ".timeout 3000"}
	if !write { args = append(args, "-readonly") }
	args = append(args, path)
	cmd := exec.CommandContext(ctx, "sqlite3", args...)
	cmd.Env = documentEnv(dir)
	cmd.Dir = dir
	cmd.WaitDelay = 2*time.Second
	if write {
		// 262144 pages at 4096 bytes = 1 GiB. Never evict or rewrite
		// the mail mirror; a full document store fails only its own writes.
		sql = "PRAGMA page_size=4096;\nPRAGMA max_page_count=262144;\nPRAGMA foreign_keys=ON;\nBEGIN IMMEDIATE;\n"+documentSchema+sql+"\nCOMMIT;\n"
	}
	cmd.Stdin = strings.NewReader(sql)
	out := &documentBuffer{max: 8<<20}
	if write { cmd.Stdout = io.Discard } else { cmd.Stdout = out }
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil { return ctx.Err() }
		return fmt.Errorf("attachment SQLite operation failed: %w", err)
	}
	if result != nil && len(bytes.TrimSpace(out.buf.Bytes())) != 0 {
		if err := json.Unmarshal(out.buf.Bytes(), result); err != nil { return fmt.Errorf("invalid attachment index response: %w", err) }
	}
	return nil
}

func (s *Server) documentCached(ctx context.Context, key string) (documentCacheRow, bool, error) {
	var rows []documentCacheRow
	err := s.documentSQL(ctx, false, "SELECT body,next_page FROM content WHERE key="+documentSQLText(key)+";", &rows)
	if err != nil || len(rows) == 0 { return documentCacheRow{}, false, err }
	return rows[0], true, nil
}

func (s *Server) documentRemember(ctx context.Context, key, digest, filename string, a attachmentTextArgs, row documentCacheRow) error {
	k, d, b := documentSQLText(key), documentSQLText(digest), documentSQLText(row.Body)
	sql := fmt.Sprintf("INSERT OR IGNORE INTO content(key,digest,body,next_page) VALUES(%s,%s,%s,%d);\n", k,d,b,row.NextPage)
	sql += fmt.Sprintf("INSERT INTO document_fts(rowid,key,body) SELECT c.rowid,c.key,c.body FROM content c WHERE c.key=%s AND NOT EXISTS(SELECT 1 FROM document_fts f WHERE f.rowid=c.rowid);\n", k)
	sql += fmt.Sprintf("INSERT INTO sources(message_id,part,first_page,page_count,mode,filename,key) VALUES(%s,%d,%d,%d,%s,%s,%s) ON CONFLICT(message_id,part,first_page,page_count,mode) DO UPDATE SET filename=excluded.filename,key=excluded.key;\n", documentSQLText(a.ID),a.Part,a.StartPage,a.PageCount,documentSQLText(a.OCR),documentSQLText(clipDocumentString(filename,512)),k)
	return s.documentSQL(ctx,true,sql,nil)
}

// FTS queries are ANDed literal words (or one quoted phrase). This is
// independent of the optional Notmuch filter and cannot execute SQL.
func documentFTSQuery(input string, phrase bool) (string,error) {
	input = strings.TrimSpace(input)
	if input == "" || len(input) > 512 || strings.ContainsRune(input,0) {
		return "",fmt.Errorf("attachment search text must be 1..512 bytes")
	}
	quote := func(s string) string { return `"`+strings.ReplaceAll(s,`"`,`""`)+`"` }
	if phrase { return quote(input),nil }
	terms := strings.Fields(input)
	if len(terms)>24 { return "",fmt.Errorf("use at most 24 search terms") }
	for i,t := range terms { terms[i]=quote(t) }
	return strings.Join(terms," AND "),nil
}

type documentHit struct {
	ID string `json:"message_id"`
	Part int `json:"part"`
	StartPage int `json:"first_page"`
	PageCount int `json:"page_count"`
	OCR string `json:"mode"`
	Filename string `json:"filename"`
	Digest string `json:"digest"`
	Snippet string `json:"snippet"`
}

func (s *Server) documentSearch(ctx context.Context, expr string, limit, offset int) ([]documentHit,error) {
	var rows []documentHit
	sql := fmt.Sprintf("SELECT s.message_id,s.part,s.first_page,s.page_count,s.mode,substr(s.filename,1,512) AS filename,c.digest,substr(snippet(document_fts,1,'[',']',' ... ',24),1,1000) AS snippet FROM document_fts JOIN sources s ON s.key=document_fts.key JOIN content c ON c.key=s.key WHERE document_fts MATCH %s ORDER BY bm25(document_fts),s.message_id,s.part,s.first_page,s.page_count,s.mode LIMIT %d OFFSET %d;",documentSQLText(expr),limit,offset)
	err := s.documentSQL(ctx,false,sql,&rows)
	return rows,err
}
