// Package pdfgen assembles JPEG images into a PDF, streaming the JPEG data
// as-is (DCTDecode): no image decoding, constant memory.
package pdfgen

import (
	"bufio"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"io"
	"os"
)

// Page is one JPEG file with its pixel size and resolution.
type Page struct {
	Path   string `json:"-"`
	Width  int    `json:"width"`  // pixels
	Height int    `json:"height"` // pixels
	DPI    int    `json:"dpi"`
	Gray   bool   `json:"gray"`
	Rotate int    `json:"rotate"` // 0 or 180: display rotation (back sides of some duplex feeders)
}

// Inspect reads the JPEG header of path.
func Inspect(path string, dpi int) (Page, error) {
	f, err := os.Open(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(bufio.NewReader(f))
	if err != nil {
		return Page{}, errors.New("image JPEG invalide")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 20000 || cfg.Height > 20000 {
		return Page{}, errors.New("dimensions d'image invalides")
	}
	if cfg.ColorModel == color.CMYKModel {
		return Page{}, errors.New("JPEG CMJN non pris en charge")
	}
	return Page{Path: path, Width: cfg.Width, Height: cfg.Height, DPI: dpi, Gray: cfg.ColorModel == color.GrayModel}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Write writes a PDF with one page per image, each page sized to the image
// at its resolution.
func Write(w io.Writer, pages []Page) error {
	if len(pages) == 0 {
		return errors.New("aucune page")
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	cw := &countingWriter{w: bw}
	// object numbers: 1 catalog, 2 pages, then per page: page, contents, image
	nObj := 2 + 3*len(pages)
	offsets := make([]int64, nObj+1)
	obj := func(n int, body string) {
		offsets[n] = cw.n
		fmt.Fprintf(cw, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	fmt.Fprint(cw, "%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for i := range pages {
		kids += fmt.Sprintf("%d 0 R ", 3+3*i)
	}
	obj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, len(pages)))
	for i, p := range pages {
		dpi := p.DPI
		if dpi <= 0 {
			dpi = 300
		}
		wPt := float64(p.Width) * 72 / float64(dpi)
		hPt := float64(p.Height) * 72 / float64(dpi)
		pageN, contN, imgN := 3+3*i, 4+3*i, 5+3*i
		rot := ""
		if p.Rotate != 0 {
			rot = fmt.Sprintf(" /Rotate %d", p.Rotate)
		}
		obj(pageN, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f]%s /Resources << /XObject << /Im0 %d 0 R >> >> /Contents %d 0 R >>",
			wPt, hPt, rot, imgN, contN))
		content := fmt.Sprintf("q %.2f 0 0 %.2f 0 0 cm /Im0 Do Q", wPt, hPt)
		obj(contN, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))

		f, err := os.Open(p.Path)
		if err != nil {
			return err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		cs := "/DeviceRGB"
		if p.Gray {
			cs = "/DeviceGray"
		}
		offsets[imgN] = cw.n
		fmt.Fprintf(cw, "%d 0 obj\n<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n",
			imgN, p.Width, p.Height, cs, st.Size())
		_, err = io.Copy(cw, f)
		f.Close()
		if err != nil {
			return err
		}
		fmt.Fprint(cw, "\nendstream\nendobj\n")
	}
	xref := cw.n
	fmt.Fprintf(cw, "xref\n0 %d\n0000000000 65535 f \n", nObj+1)
	for i := 1; i <= nObj; i++ {
		fmt.Fprintf(cw, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(cw, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", nObj+1, xref)
	return bw.Flush()
}

// exif180 is a minimal APP1/Exif segment carrying Orientation = 3 (rotate 180°).
var exif180 = []byte{
	0xFF, 0xE1, 0x00, 0x22, 'E', 'x', 'i', 'f', 0, 0,
	'M', 'M', 0x00, 0x2A, 0x00, 0x00, 0x00, 0x08, // TIFF header, IFD at 8
	0x00, 0x01, // one entry
	0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01, 0x00, 0x03, 0x00, 0x00, // Orientation = 3
	0x00, 0x00, 0x00, 0x00, // no next IFD
}

// CopyJPEG writes the JPEG file of p to w; a page with Rotate = 180 gets an
// Exif orientation tag (lossless: the image data is not touched).
func CopyJPEG(w io.Writer, p Page) error {
	f, err := os.Open(p.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if p.Rotate != 180 {
		_, err = io.Copy(w, f)
		return err
	}
	soi := make([]byte, 2)
	if _, err := io.ReadFull(f, soi); err != nil || soi[0] != 0xFF || soi[1] != 0xD8 {
		return errors.New("JPEG invalide")
	}
	if _, err := w.Write(soi); err != nil {
		return err
	}
	// Keep a leading JFIF APP0 segment first, as JFIF requires.
	br := bufio.NewReader(f)
	if hdr, err := br.Peek(4); err == nil && hdr[0] == 0xFF && hdr[1] == 0xE0 {
		n := int(hdr[2])<<8 | int(hdr[3])
		if _, err := io.CopyN(w, br, int64(2+n)); err != nil {
			return err
		}
	}
	if _, err := w.Write(exif180); err != nil {
		return err
	}
	_, err = io.Copy(w, br)
	return err
}
