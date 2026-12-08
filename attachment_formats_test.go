package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func requireRegressionTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "linux" {
		names = append(names, "prlimit")
	}
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s not installed", name)
		}
	}
}

func regressionPDF(objs []string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for i, obj := range objs {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, off := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return b.Bytes()
}
func regressionStream(s string) string {
	return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(s), s)
}
func regressionNativePDF() []byte {
	return regressionPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 6 0 R >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		regressionStream("BT /F1 24 Tf 72 700 Td (Official response number 1234567) Tj ET"),
		regressionStream("BT /F1 24 Tf 72 700 Td (Second page reference number 7654321) Tj ET"),
	})
}
func regressionScanPDF(jpg []byte, w, h int) []byte {
	return regressionPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Im0 4 0 R >> >> /Contents 5 0 R >>",
		fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n%s\nendstream", w, h, len(jpg), jpg),
		regressionStream("q 612 0 0 792 0 0 cm /Im0 Do Q"),
	})
}
func regressionBMP24(img image.Image) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	stride := (w*3 + 3) &^ 3
	raw := make([]byte, 54+stride*h)
	copy(raw, "BM")
	binary.LittleEndian.PutUint32(raw[2:], uint32(len(raw)))
	binary.LittleEndian.PutUint32(raw[10:], 54)
	binary.LittleEndian.PutUint32(raw[14:], 40)
	binary.LittleEndian.PutUint32(raw[18:], uint32(w))
	binary.LittleEndian.PutUint32(raw[22:], uint32(h))
	binary.LittleEndian.PutUint16(raw[26:], 1)
	binary.LittleEndian.PutUint16(raw[28:], 24)
	binary.LittleEndian.PutUint32(raw[34:], uint32(stride*h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bv, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			i := 54 + (h-y-1)*stride + x*3
			raw[i] = byte(bv >> 8)
			raw[i+1] = byte(g >> 8)
			raw[i+2] = byte(r >> 8)
		}
	}
	return raw
}
func TestAttachmentTextRegressionNative(t *testing.T) {
	requireRegressionTools(t, "pdfinfo", "pdftotext")
	ctx := context.Background()
	got, e := extractDocument(ctx, t.TempDir(), "pdf", regressionNativePDF(), attachmentTextArgs{StartPage: 1, PageCount: 1, OCR: "never"})
	if e != nil || !strings.Contains(got, "1234567") || strings.Contains(got, "7654321") || !strings.Contains(got, "start_page=2") {
		t.Fatalf("%v: %s", e, got)
	}
	got, e = extractDocument(ctx, t.TempDir(), "pdf", regressionNativePDF(), attachmentTextArgs{StartPage: 2, PageCount: 1, OCR: "auto"})
	if e != nil || !strings.Contains(got, "7654321") || !strings.Contains(got, "native PDF text") {
		t.Fatalf("%v: %s", e, got)
	}
}
func TestAttachmentTextRegressionOCRFormats(t *testing.T) {
	requireRegressionTools(t, "pdfinfo", "pdftotext", "pdftoppm", "tesseract")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	langs, e := exec.CommandContext(ctx, "tesseract", "--list-langs").Output()
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(langs), "ron") || !strings.Contains(string(langs), "eng") {
		t.Skip("Romanian and English OCR data not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "fixture.pdf")
	if e := os.WriteFile(input, regressionNativePDF(), 0600); e != nil {
		t.Fatal(e)
	}
	prefix := filepath.Join(dir, "fixture")
	if _, e := documentCommand(ctx, dir, documentEnv(dir), documentPageCap, "pdftoppm", "-f", "1", "-l", "1", "-scale-to", "1600", "-png", "-singlefile", input, prefix); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(prefix + ".png")
	if e != nil {
		t.Fatal(e)
	}
	img, e := png.Decode(bytes.NewReader(raw))
	if e != nil {
		t.Fatal(e)
	}
	var jpg bytes.Buffer
	if e = jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 90}); e != nil {
		t.Fatal(e)
	}
	cases := []struct {
		name, kind string
		data       []byte
		mode       string
	}{{"native-force", "pdf", regressionNativePDF(), "always"}, {"png", "png", raw, "auto"}, {"jpeg", "jpeg", jpg.Bytes(), "auto"}, {"bmp", "bmp", regressionBMP24(img), "auto"}, {"scanned-pdf", "pdf", regressionScanPDF(jpg.Bytes(), img.Bounds().Dx(), img.Bounds().Dy()), "auto"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, e := extractDocument(ctx, t.TempDir(), tc.kind, tc.data, attachmentTextArgs{StartPage: 1, PageCount: 1, OCR: tc.mode})
			if e != nil || !strings.Contains(got, "1234567") || !strings.Contains(got, "OCR ron+eng") {
				t.Fatalf("%v: %s", e, got)
			}
			t.Log(strings.TrimSpace(got))
		})
	}
}
func TestAttachmentTextRegressionLimits(t *testing.T) {
	requireRegressionTools(t, "sleep", "printf", "pdfinfo")
	b := &documentBuffer{max: 2}
	if _, e := b.Write([]byte("abc")); e == nil {
		t.Fatal("limit")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, e := documentCommand(ctx, t.TempDir(), documentEnv("/tmp"), 1024, "sleep", "5")
	if e != context.DeadlineExceeded {
		t.Fatalf("deadline: %v", e)
	}
	_, e = documentCommand(context.Background(), t.TempDir(), documentEnv("/tmp"), 4, "printf", "12345")
	if e == nil {
		t.Fatal("command cap")
	}
	if documentKind("application/pdf", []byte("BM")) != "" {
		t.Fatal("mime mismatch")
	}
	if _, e = extractDocument(context.Background(), t.TempDir(), "pdf", []byte("%PDF-1.4 broken"), attachmentTextArgs{StartPage: 1, PageCount: 1, OCR: "auto"}); e == nil {
		t.Fatal("broken PDF accepted")
	}
}
