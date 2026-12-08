package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	documentInputCap = 20 << 20
	documentMetaCap = 4 << 20
	documentPageCap = 256 << 10
	documentMaxPages = 10
	documentMaxPixels = 20_000_000
	documentTimeout = 60 * time.Second
)

// Do not let expensive extraction queue up or block ordinary mail tools.
var documentSlot = make(chan struct{}, 1)

type attachmentTextArgs struct {
	ID string `json:"id" jsonschema:"Message-ID of the message containing the attachment."`
	Part int `json:"part" jsonschema:"Positive MIME part number from show."`
	StartPage int `json:"start_page,omitempty" jsonschema:"First PDF page, 1-based; defaults to 1."`
	PageCount int `json:"page_count,omitempty" jsonschema:"PDF pages to process, defaults to 3, maximum 10. Images have one page."`
	OCR string `json:"ocr,omitempty" jsonschema:"auto (default): OCR PDF pages with little native text and supported images; never: native PDF text only; always: OCR every selected page. OCR uses Romanian and English."`
	Offset int `json:"offset,omitempty" jsonschema:"Byte offset in the result for the same page selection."`
	Limit int `json:"limit,omitempty" jsonschema:"Response bytes, maximum and default 65536."`
	IncludeExcluded bool `json:"include_excluded,omitempty" jsonschema:"Include junk/trash when explicitly requested."`
}

func normalizeDocumentArgs(a *attachmentTextArgs) error {
	if a.Part < 1 { return fmt.Errorf("part must be a positive MIME part number") }
	if a.StartPage == 0 { a.StartPage = 1 }
	if a.PageCount == 0 { a.PageCount = 3 }
	if a.OCR == "" { a.OCR = "auto" }
	if a.StartPage < 1 || a.PageCount < 1 || a.PageCount > documentMaxPages || a.Offset < 0 || a.Limit < 0 {
		return fmt.Errorf("invalid page selection or response window; page_count must be 1..10")
	}
	switch a.OCR {
	case "auto", "never", "always":
		return nil
	default:
		return fmt.Errorf("ocr must be auto, never or always")
	}
}

// Bound decoded MIME and subprocess output, and omit untrusted stderr.
type documentBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *documentBuffer) Write(p []byte) (int, error) {
	if len(p) > b.max-b.buf.Len() {
		return 0, fmt.Errorf("document output exceeds %d bytes", b.max)
	}
	return b.buf.Write(p)
}

func documentCommand(ctx context.Context, dir string, env []string, cap int, name string, args ...string) ([]byte, error) {
	// Linux native parsers run with per-process resource ceilings. This is
	// defense in depth, not a filesystem or network sandbox.
	command := name
	if runtime.GOOS == "linux" && documentParser(name) {
		limiter, err := exec.LookPath("prlimit")
		if err != nil {
			return nil, fmt.Errorf("prlimit is required for document extraction on Linux")
		}
		args = append([]string{"--as=1073741824", "--cpu=45", "--fsize=33554432", "--core=0", "--", name}, args...)
		command = limiter
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	out := &documentBuffer{max: cap}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil { return nil, ctx.Err() }
		return nil, fmt.Errorf("%s failed or exceeded its output limit: %w", name, err)
	}
	return out.buf.Bytes(), nil
}

func documentParser(name string) bool {
	switch name {
	case "pdfinfo", "pdftotext", "pdftoppm", "tesseract":
		return true
	default:
		return false
	}
}

func documentEnv(dir string) []string {
	return []string{"PATH="+os.Getenv("PATH"), "HOME="+dir, "TMPDIR="+dir, "LANG=C.UTF-8", "LC_ALL=C", "OMP_THREAD_LIMIT=1"}
}

// Match MIME and file signature; generic octet-stream is also common.
func documentKind(ctype string, raw []byte) string {
	ct, _, err := mime.ParseMediaType(ctype)
	if err != nil { return "" }
	kind := ""
	switch {
	case bytes.HasPrefix(raw, []byte("%PDF-")): kind = "pdf"
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")): kind = "png"
	case bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}): kind = "jpeg"
	case bytes.HasPrefix(raw, []byte("BM")): kind = "bmp"
	case bytes.HasPrefix(raw, []byte("PK\x03\x04")): kind = officeKind(raw)
	}
	if ct == "application/octet-stream" { return kind }
	if ct == "application/zip" && (kind == "docx" || kind == "xlsx") { return kind }
	switch kind {
	case "pdf": if ct == "application/pdf" { return kind }
	case "docx": if ct == "application/vnd.openxmlformats-officedocument.wordprocessingml.document" { return kind }
	case "xlsx": if ct == "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" { return kind }
	case "png": if ct == "image/png" { return kind }
	case "jpeg": if ct == "image/jpeg" || ct == "image/jpg" { return kind }
	case "bmp": if ct == "image/bmp" || ct == "image/x-bmp" || ct == "image/x-ms-bmp" || ct == "image/x-windows-bmp" { return kind }
	}
	return ""
}

// Bound decoded dimensions before handing images to OCR.
func checkDocumentImage(kind string, raw []byte) error {
	var w, h int64
	if kind == "bmp" {
		if len(raw) < 26 { return fmt.Errorf("invalid BMP header") }
		dib := binary.LittleEndian.Uint32(raw[14:18])
		if dib == 12 {
			w = int64(binary.LittleEndian.Uint16(raw[18:20]))
			h = int64(binary.LittleEndian.Uint16(raw[20:22]))
		} else if dib >= 40 && uint64(dib)+14 <= uint64(len(raw)) {
			w = int64(int32(binary.LittleEndian.Uint32(raw[18:22])))
			h = int64(int32(binary.LittleEndian.Uint32(raw[22:26])))
			if h < 0 { h = -h }
		} else { return fmt.Errorf("unsupported BMP header") }
	} else {
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || format != kind { return fmt.Errorf("invalid image header") }
		w, h = int64(cfg.Width), int64(cfg.Height)
	}
	if w <= 0 || h <= 0 || w > 10000 || h > 10000 || w*h > documentMaxPixels {
		return fmt.Errorf("image exceeds dimension limit (20 megapixels, 10000 pixels per side)")
	}
	return nil
}

func documentPDFPages(info []byte) (int, error) {
	for _, line := range strings.Split(string(info), "\n") {
		if strings.HasPrefix(line, "Pages:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Pages:")))
			if err == nil && n > 0 { return n, nil }
		}
	}
	return 0, fmt.Errorf("could not determine PDF page count")
}

func sparseDocumentText(s string) bool {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) { n++ }
		if n >= 20 { return false }
	}
	return true
}

func documentOCR(ctx context.Context, dir, path string) (string, error) {
	out, err := documentCommand(ctx, dir, documentEnv(dir), documentPageCap, "tesseract", path, "stdout", "-l", "ron+eng")
	return strings.TrimSpace(string(out)), err
}

func extractDocument(ctx context.Context, dir, kind string, raw []byte, a attachmentTextArgs) (string, error) {
	if len(raw) > documentInputCap { return "", fmt.Errorf("attachment exceeds 20 MiB") }
	if kind == "docx" || kind == "xlsx" {
		if a.StartPage != 1 { return "", fmt.Errorf("office documents have one logical page") }
		if a.OCR == "always" { return "", fmt.Errorf("OCR is not supported for office documents") }
		return officeText(ctx, raw, kind)
	}
	if kind != "pdf" {
		if a.StartPage != 1 { return "", fmt.Errorf("images have only one page") }
		if a.OCR == "never" { return "", fmt.Errorf("image requires OCR; use auto or always") }
		if err := checkDocumentImage(kind, raw); err != nil { return "", err }
	}
	// Sender filenames are never paths or command arguments.
	input := filepath.Join(dir, "input."+kind)
	if err := os.WriteFile(input, raw, 0600); err != nil { return "", err }
	if kind != "pdf" {
		txt, err := documentOCR(ctx, dir, input)
		if err != nil { return "", err }
		if txt == "" { txt = "[No readable text recognized.]" }
		return "[Page 1 of 1 | OCR ron+eng; verify numbers and names against the original]\n"+txt, nil
	}
	env := documentEnv(dir)
	info, err := documentCommand(ctx, dir, env, documentPageCap, "pdfinfo", input)
	if err != nil { return "", err }
	total, err := documentPDFPages(info)
	if err != nil { return "", err }
	if a.StartPage > total { return "", fmt.Errorf("start_page exceeds PDF page count (%d)", total) }
	count := min(a.PageCount, total-a.StartPage+1)
	var result strings.Builder
	for i := 0; i < count; i++ {
		p := a.StartPage+i
		num := strconv.Itoa(p)
		var native string
		if a.OCR != "always" {
			txt, err := documentCommand(ctx, dir, env, documentPageCap, "pdftotext", "-f", num, "-l", num, "-layout", "-enc", "UTF-8", input, "-")
			if err != nil { return "", err }
			native = strings.TrimSpace(string(txt))
		}
		txt, method := native, "native PDF text"
		if a.OCR == "always" || (a.OCR == "auto" && sparseDocumentText(native)) {
			prefix := filepath.Join(dir, "page")
			_, err := documentCommand(ctx, dir, env, documentPageCap, "pdftoppm", "-f", num, "-l", num, "-r", "200", "-scale-to", "2000", "-png", "-singlefile", input, prefix)
			if err != nil { return "", err }
			raster := prefix+".png"
			ocr, err := documentOCR(ctx, dir, raster)
			_ = os.Remove(raster)
			if err != nil { return "", err }
			txt, method = ocr, "OCR ron+eng; verify numbers and names against the original"
			if native != "" && a.OCR == "auto" {
				txt = "[Sparse native text]\n"+native+"\n[OCR text]\n"+ocr
			}
		}
		if txt == "" { txt = "[No readable text extracted.]" }
		fmt.Fprintf(&result, "[Page %d of %d | %s]\n%s\n\n", p, total, method, txt)
	}
	if count < total-a.StartPage+1 {
		fmt.Fprintf(&result, "[More PDF pages available: start_page=%d]\n", a.StartPage+count)
	}
	return result.String(), nil
}

func (s *Server) attachmentTextTool(ctx context.Context, _ *mcp.CallToolRequest, a attachmentTextArgs) (*mcp.CallToolResult, any, error) {
	if err := normalizeDocumentArgs(&a); err != nil { return nil, nil, err }
	a.ID = canonicalDocumentID(a.ID)
	q, err := safeDocumentQuery(a.ID)
	if err != nil { return nil, nil, err }
	q, err = s.buildQuery(ctx, q, "", a.IncludeExcluded)
	if err != nil { return nil, nil, err }
	select {
	case documentSlot <- struct{}{}: defer func(){ <-documentSlot }()
	default: return nil, nil, errDocumentBusy
	}
	ctx, cancel := context.WithTimeout(ctx, documentTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "your-mail-document-")
	if err != nil { return nil, nil, err }
	defer os.RemoveAll(dir)
	meta, err := s.documentMeta(ctx, dir, q)
	if err != nil { return nil, nil, err }
	ctype, filename := partContentType(meta, a.Part)
	if ctype == "" { return nil, nil, fmt.Errorf("message or MIME part not found (or excluded)") }
	row,kind,stored,err:=s.extractStoredDocument(ctx,dir,q,documentPart{a.Part,ctype,filename},a,false)
	if err!=nil{return nil,nil,err}
	// Keep the paginated payload stable even when storage is unavailable.
	payload := strings.ToValidUTF8(fmt.Sprintf("Message-ID: %s\nMIME part: %d\nFilename: %s\nFormat: %s\n\n%s", a.ID, a.Part, filename, kind, row.Body),"�")
	limit:=byteLimit(a.Limit)
	// Preserve UTF-8 characters in byte-paginated responses. Invalid caller
	// offsets are rejected instead of silently shifting the continuation.
	if a.Offset<len(payload) && !utf8.RuneStart(payload[a.Offset]) {
		return nil,nil,fmt.Errorf("offset must be at a UTF-8 character boundary")
	}
	if a.Offset<len(payload) && limit<len(payload)-a.Offset {
		end:=a.Offset+limit
		for end>a.Offset && !utf8.RuneStart(payload[end]){end--}
		if end==a.Offset{return nil,nil,fmt.Errorf("limit is too small for the next UTF-8 character")}
		limit=end-a.Offset
	}
	res:=page(payload,a.Offset,limit)
	if !stored && s.index!="" {
		res.Content=append([]mcp.Content{&mcp.TextContent{Text:"Attachment text extracted, but the local search index was not updated."}},res.Content...)
	}
	return res,nil,nil
}
