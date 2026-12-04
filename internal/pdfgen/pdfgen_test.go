package pdfgen

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/eraby-fr/ape_printer/internal/pdfinfo"
)

func writeJPEG(t *testing.T, dir string, img image.Image) string {
	f, err := os.CreateTemp(dir, "p-*.jpg")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	gray := writeJPEG(t, dir, image.NewGray(image.Rect(0, 0, 248, 351)))
	rgb := writeJPEG(t, dir, image.NewRGBA(image.Rect(0, 0, 250, 350)))
	p1, err := Inspect(gray, 30)
	if err != nil || !p1.Gray || p1.Width != 248 {
		t.Fatalf("inspect gray: %+v %v", p1, err)
	}
	p2, err := Inspect(rgb, 30)
	if err != nil || p2.Gray {
		t.Fatalf("inspect rgb: %+v %v", p2, err)
	}
	var out bytes.Buffer
	if err := Write(&out, []Page{p1, p2, p1}); err != nil {
		t.Fatal(err)
	}
	pdf := out.Bytes()
	if !pdfinfo.HasSignature(pdf) || pdfinfo.CountPages(pdf) != 3 {
		t.Fatalf("pages = %d", pdfinfo.CountPages(pdf))
	}
	if !bytes.Contains(pdf, []byte("/DeviceGray")) || !bytes.Contains(pdf, []byte("/DeviceRGB")) {
		t.Fatal("color spaces")
	}
	// xref offsets must point at "N 0 obj"
	s := string(pdf)
	x := strings.Index(s, "xref\n")
	lines := strings.Split(s[x:], "\n")[3:]
	for i := 0; i < 11; i++ {
		var off int
		for _, ch := range lines[i][:10] {
			off = off*10 + int(ch-'0')
		}
		if !strings.HasPrefix(s[off:], itoaN(i+1)+" 0 obj") {
			t.Fatalf("xref entry %d points to %q", i+1, s[off:off+10])
		}
	}
	if _, err := Inspect(filepath.Join(dir, "missing.jpg"), 300); err == nil {
		t.Fatal("missing file accepted")
	}
	bad := filepath.Join(dir, "bad.jpg")
	os.WriteFile(bad, []byte("<html>"), 0o600)
	if _, err := Inspect(bad, 300); err == nil {
		t.Fatal("non-JPEG accepted")
	}
}

func itoaN(n int) string { return strconv.Itoa(n) }

func TestRotateAndExif(t *testing.T) {
	dir := t.TempDir()
	p, err := Inspect(writeJPEG(t, dir, image.NewGray(image.Rect(0, 0, 40, 60))), 30)
	if err != nil {
		t.Fatal(err)
	}
	p.Rotate = 180
	var pdf bytes.Buffer
	if err := Write(&pdf, []Page{p}); err != nil || !bytes.Contains(pdf.Bytes(), []byte("/Rotate 180")) {
		t.Fatalf("pdf rotate: %v", err)
	}
	var j bytes.Buffer
	if err := CopyJPEG(&j, p); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(j.Bytes(), []byte("Exif\x00\x00MM")) {
		t.Fatal("no exif")
	}
	if _, err := jpeg.Decode(bytes.NewReader(j.Bytes())); err != nil {
		t.Fatalf("jpeg with exif unreadable: %v", err)
	}
	if bytes.Index(j.Bytes(), []byte("JFIF")) > bytes.Index(j.Bytes(), []byte("Exif")) {
		t.Fatal("JFIF must stay first")
	}
}
