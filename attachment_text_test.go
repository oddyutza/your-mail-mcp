package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func requireDocumentTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "linux" { names = append(names, "prlimit") }
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil { t.Skipf("%s not installed", name) }
	}
}

// A small real two-page PDF, generated without another dependency.
func documentFixturePDF() []byte {
	stream := func(text string) string {
		s := "BT /F1 24 Tf 72 700 Td ("+text+") Tj ET"
		return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(s), s)
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 6 0 R >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		stream("Official response number 1234567"),
		stream("Second page reference number 7654321"),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for i, obj := range objs {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, off := range offsets[1:] { fmt.Fprintf(&b, "%010d 00000 n \n", off) }
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return b.Bytes()
}

func TestAttachmentTextLimits(t *testing.T) {
	a := attachmentTextArgs{Part: 2}
	if err := normalizeDocumentArgs(&a); err != nil || a.StartPage != 1 || a.PageCount != 3 || a.OCR != "auto" { t.Fatalf("defaults: %+v %v", a, err) }
	for _, a := range []attachmentTextArgs{{Part:0}, {Part:1, PageCount:11}, {Part:1, StartPage:-1}, {Part:1, OCR:"bad"}, {Part:1, Offset:-1}} {
		if normalizeDocumentArgs(&a) == nil { t.Fatalf("accepted invalid args: %+v", a) }
	}
	buf := &documentBuffer{max: 2}
	if _, err := buf.Write([]byte("abc")); err == nil { t.Fatal("output cap ignored") }
	if documentKind("application/pdf", []byte("BM")) != "" { t.Fatal("MIME mismatch accepted") }
	if documentKind("application/octet-stream", []byte("%PDF-1.4")) != "pdf" { t.Fatal("generic PDF not recognized") }
	bmp := make([]byte, 54)
	copy(bmp, "BM")
	binary.LittleEndian.PutUint32(bmp[14:], 40)
	binary.LittleEndian.PutUint32(bmp[18:], 10000)
	binary.LittleEndian.PutUint32(bmp[22:], 10000)
	if checkDocumentImage("bmp", bmp) == nil { t.Fatal("oversized BMP accepted") }
}

func TestAttachmentTextNativePDF(t *testing.T) {
	requireDocumentTools(t, "pdfinfo", "pdftotext")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := extractDocument(ctx, t.TempDir(), "pdf", documentFixturePDF(), attachmentTextArgs{StartPage:1, PageCount:1, OCR:"never"})
	if err != nil { t.Fatal(err) }
	for _, want := range []string{"Page 1 of 2", "native PDF text", "1234567", "start_page=2"} {
		if !strings.Contains(got, want) { t.Fatalf("missing %q: %s", want, got) }
	}
	if strings.Contains(got, "7654321") { t.Fatal("returned unselected page") }
	got, err = extractDocument(ctx, t.TempDir(), "pdf", documentFixturePDF(), attachmentTextArgs{StartPage:2, PageCount:1, OCR:"auto"})
	if err != nil || !strings.Contains(got, "7654321") { t.Fatalf("second page: %s, %v", got, err) }
}

func TestAttachmentTextOCR(t *testing.T) {
	requireDocumentTools(t, "pdfinfo", "pdftoppm", "tesseract")
	ctx, cancel := context.WithTimeout(context.Background(), documentTimeout)
	defer cancel()
	langs, err := exec.CommandContext(ctx, "tesseract", "--list-langs").Output()
	if err != nil { t.Fatal(err) }
	if !strings.Contains(string(langs), "ron") || !strings.Contains(string(langs), "eng") { t.Skip("Romanian and English OCR data not installed") }
	got, err := extractDocument(ctx, t.TempDir(), "pdf", documentFixturePDF(), attachmentTextArgs{StartPage:1, PageCount:1, OCR:"always"})
	if err != nil || !strings.Contains(got, "1234567") || !strings.Contains(got, "OCR ron+eng") { t.Fatalf("PDF OCR: %s, %v", got, err) }
	dir := t.TempDir()
	input := filepath.Join(dir, "fixture.pdf")
	if err := os.WriteFile(input, documentFixturePDF(), 0600); err != nil { t.Fatal(err) }
	prefix := filepath.Join(dir, "fixture")
	if _, err := documentCommand(ctx, dir, documentEnv(dir), documentPageCap, "pdftoppm", "-f", "1", "-l", "1", "-scale-to", "1600", "-png", "-singlefile", input, prefix); err != nil { t.Fatal(err) }
	raw, err := os.ReadFile(prefix+".png")
	if err != nil { t.Fatal(err) }
	got, err = extractDocument(ctx, t.TempDir(), "png", raw, attachmentTextArgs{StartPage:1, PageCount:1, OCR:"auto"})
	if err != nil || !strings.Contains(got, "1234567") { t.Fatalf("image OCR: %s, %v", got, err) }
}

func TestAttachmentTextMIMEIntegration(t *testing.T) {
	requireDocumentTools(t, "notmuch", "pdfinfo", "pdftotext")
	body := "From: office@example.com\r\nTo: me@example.com\r\nSubject: Response\r\nMessage-ID: <official@example.com>\r\nDate: Tue, 18 Aug 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n--B\r\nContent-Type: text/plain\r\n\r\nSee attached.\r\n--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=response.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(documentFixturePDF())+"\r\n--B--\r\n"
	maildir, _, config := newFixture(t, map[string][]string{"work/INBOX": {body}})
	s := newServer(&Config{}, newNotmuch(config), maildir)
	r, _, err := s.attachmentTextTool(context.Background(), nil, attachmentTextArgs{ID:"official@example.com", Part:3, OCR:"never"})
	if err != nil { t.Fatal(err) }
	got := resultText(t, r)
	for _, want := range []string{untrustedOpen, untrustedClose, "response.pdf", "1234567", "7654321"} {
		if !strings.Contains(got, want) { t.Fatalf("missing %q: %s", want, got) }
	}
}
