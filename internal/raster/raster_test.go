package raster

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// decodeLine is a reference decoder of the PWG PackBits-style line encoding.
func decodeLine(r *bufio.Reader, width, bpp int) ([]byte, error) {
	out := make([]byte, 0, width*bpp)
	for len(out) < width*bpp {
		c, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if c < 128 {
			px := make([]byte, bpp)
			if _, err := io.ReadFull(r, px); err != nil {
				return nil, err
			}
			for i := 0; i <= int(c); i++ {
				out = append(out, px...)
			}
		} else if c > 128 {
			px := make([]byte, (257-int(c))*bpp)
			if _, err := io.ReadFull(r, px); err != nil {
				return nil, err
			}
			out = append(out, px...)
		} else {
			return nil, errors.New("reserved control byte 128")
		}
	}
	if len(out) != width*bpp {
		return nil, errors.New("line overflow")
	}
	return out, nil
}

// decodePage reads one page (header + lines) and returns header fields and lines.
func decodePage(r *bufio.Reader) (map[string]uint32, [][]byte, error) {
	h := make([]byte, headerSize)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, nil, err
	}
	u := func(off int) uint32 { return binary.BigEndian.Uint32(h[off:]) }
	f := map[string]uint32{"width": u(372), "height": u(376), "bpp": u(388) / 8, "bpl": u(392), "cs": u(400),
		"duplex": u(272), "tumble": u(368), "total": u(452), "dpi": u(276), "quality": u(484)}
	if string(bytes.TrimRight(h[0:64], "\x00")) != "PwgRaster" || string(bytes.TrimRight(h[1732:1796], "\x00")) != "iso_a4_210x297mm" {
		return nil, nil, errors.New("bad header strings")
	}
	w, hh, bpp := int(f["width"]), int(f["height"]), int(f["bpp"])
	var lines [][]byte
	for len(lines) < hh {
		rep, err := r.ReadByte()
		if err != nil {
			return nil, nil, err
		}
		l, err := decodeLine(r, w, bpp)
		if err != nil {
			return nil, nil, err
		}
		for i := 0; i <= int(rep); i++ {
			lines = append(lines, l)
		}
	}
	if len(lines) != hh {
		return nil, nil, errors.New("line count mismatch")
	}
	return f, lines, nil
}

func TestEncodeLineRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, bpp := range []int{1, 3} {
		for n := 0; n < 200; n++ {
			w := 1 + rng.Intn(700)
			l := make([]byte, w*bpp)
			for i := 0; i < w; {
				run := 1 + rng.Intn(300)
				px := []byte{byte(rng.Intn(4) * 85), byte(rng.Intn(256)), byte(rng.Intn(2))}
				if rng.Intn(3) == 0 {
					run = 1
					px[0] = byte(rng.Intn(256))
				}
				for k := 0; k < run && i < w; k++ {
					copy(l[i*bpp:], px[:bpp])
					i++
				}
			}
			enc := encodeLine(nil, l, bpp)
			got, err := decodeLine(bufio.NewReader(bytes.NewReader(enc)), w, bpp)
			if err != nil || !bytes.Equal(got, l) {
				t.Fatalf("bpp=%d w=%d: %v", bpp, w, err)
			}
		}
	}
}

func TestBlankPageAndRepeats(t *testing.T) {
	var b bytes.Buffer
	bw := bufio.NewWriter(&b)
	h := pageHeader{dpi: 300, width: 2480, height: 3508, color: true, quality: 4, totalPages: 1, pageSizeName: "iso_a4_210x297mm"}
	if err := writeBlankPage(bw, h); err != nil {
		t.Fatal(err)
	}
	bw.Flush()
	if b.Len() > headerSize+2000 {
		t.Fatalf("blank page too big: %d bytes", b.Len())
	}
	f, lines, err := decodePage(bufio.NewReader(&b))
	if err != nil {
		t.Fatal(err)
	}
	if f["cs"] != 19 || f["bpp"] != 3 || f["bpl"] != 2480*3 || len(lines) != 3508 || lines[100][5] != 0xFF {
		t.Fatalf("header %v", f)
	}
}

func TestBackRotation(t *testing.T) {
	if backRotation("rotated", false) != 180 || backRotation("rotated", true) != 0 ||
		backRotation("normal", false) != 0 || backRotation("manual-tumble", true) != 180 {
		t.Fatal("sheet-back rules")
	}
}

// TestConvertWithMutool needs MuPDF (skipped when mutool is not installed).
func TestConvertWithMutool(t *testing.T) {
	mutool, err := exec.LookPath("mutool")
	if err != nil {
		t.Skip("mutool not installed")
	}
	pdf := filepath.Join(t.TempDir(), "t.pdf")
	// 3 pages: A4 portrait, A4 landscape, Letter portrait
	os.WriteFile(pdf, samplePDF([][2]int{{595, 842}, {842, 595}, {612, 792}}), 0o600)
	info, err := PageInfo(context.Background(), mutool, pdf)
	if err != nil || len(info) != 3 || info[1].Width != 842 {
		t.Fatalf("info %+v %v", info, err)
	}
	var out bytes.Buffer
	n, err := Convert(context.Background(), pdf, info, &out, Options{Mutool: mutool, DPI: 150, Color: false,
		Duplex: true, SheetBack: "rotated", Copies: 2, Pages: []int{1, 2, 3}, Quality: 5})
	if err != nil {
		t.Fatal(err)
	}
	if p := os.Getenv("RASTER_DUMP"); p != "" {
		os.WriteFile(p, out.Bytes(), 0o644)
	}
	if n != 7 { // 3 pages + blank separator + 3 pages
		t.Fatalf("pages = %d", n)
	}
	r := bufio.NewReader(&out)
	sync := make([]byte, 4)
	io.ReadFull(r, sync)
	if string(sync) != "RaS2" {
		t.Fatal("sync word")
	}
	for i := 0; i < n; i++ {
		f, lines, err := decodePage(r)
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		if f["width"] != 1240 || f["height"] != 1754 || f["cs"] != 18 || f["duplex"] != 1 || f["total"] != 7 || f["quality"] != 5 {
			t.Fatalf("page %d header %v", i, f)
		}
		dark := 0
		for _, l := range lines {
			for _, v := range l {
				if v < 128 {
					dark++
				}
			}
		}
		if i == 3 && dark != 0 {
			t.Fatal("separator page not blank")
		}
		if i != 3 && dark == 0 {
			t.Fatalf("page %d empty", i)
		}
	}
	if _, err := r.ReadByte(); err != io.EOF {
		t.Fatal("trailing data")
	}
}

// samplePDF builds a PDF whose pages have a black bar at the top of the content.
func samplePDF(sizes [][2]int) []byte {
	var objs []string
	kids := ""
	for i := range sizes {
		kids += itoa(3+2*i) + " 0 R "
	}
	objs = append(objs, "<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids ["+kids+"] /Count "+itoa(len(sizes))+" >>")
	for i, s := range sizes {
		content := "0 g 50 " + itoa(s[1]-100) + " " + itoa(s[0]-100) + " 50 re f"
		objs = append(objs, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 "+itoa(s[0])+" "+itoa(s[1])+"] /Contents "+itoa(4+2*i)+" 0 R >>",
			"<< /Length "+itoa(len(content))+" >>\nstream\n"+content+"\nendstream")
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := []int{}
	for i, o := range objs {
		offs = append(offs, b.Len())
		b.WriteString(itoa(i+1) + " 0 obj\n" + o + "\nendobj\n")
	}
	x := b.Len()
	b.WriteString("xref\n0 " + itoa(len(objs)+1) + "\n0000000000 65535 f \n")
	for _, o := range offs {
		s := itoa(o)
		for len(s) < 10 {
			s = "0" + s
		}
		b.WriteString(s + " 00000 n \n")
	}
	b.WriteString("trailer\n<< /Size " + itoa(len(objs)+1) + " /Root 1 0 R >>\nstartxref\n" + itoa(x) + "\n%%EOF\n")
	return b.Bytes()
}

func itoa(i int) string {
	if i < 0 {
		return "-" + itoa(-i)
	}
	if i < 10 {
		return string(rune('0' + i))
	}
	return itoa(i/10) + string(rune('0'+i%10))
}

func TestEcoLUT(t *testing.T) {
	if ecoLUT[255] != 255 || ecoLUT[0] != 102 {
		t.Fatalf("white→%d black→%d", ecoLUT[255], ecoLUT[0])
	}
	for v := 1; v < 256; v++ {
		if ecoLUT[v] < ecoLUT[v-1] || ecoLUT[v] < byte(v) {
			t.Fatalf("lut not monotonic/lighter at %d", v)
		}
	}
}
