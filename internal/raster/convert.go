package raster

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

// Page is the geometry of one PDF page, in points.
type Page struct {
	Number int
	Width  float64
	Height float64
	Rotate int
}

// Options control the conversion.
type Options struct {
	Mutool    string // path to mutool
	DPI       int    // 300
	Color     bool
	Duplex    bool
	Tumble    bool   // two-sided-short-edge
	SheetBack string // normal | flipped | rotated | manual-tumble (pwg-raster-document-sheet-back)
	Copies    int
	Pages     []int // 1-based pages to print, in order
	Quality   int   // 3 | 4 | 5
	Eco       bool  // lighten every page to save ink
}

// ecoDensity is the share of ink kept in Éco: every shade is lightened
// towards white (black prints as a dark grey, text stays readable).
const ecoDensity = 0.6

// ecoLUT maps a pixel value (0 = full ink, 255 = white) to its lighter shade.
var ecoLUT = func() (t [256]byte) {
	for v := range t {
		t[v] = byte(255 - math.Round(float64(255-v)*ecoDensity))
	}
	return t
}()

var (
	rePage = regexp.MustCompile(`<page pagenum="(\d+)">([\s\S]*?)</page>`)
	reBox  = regexp.MustCompile(`<(MediaBox|CropBox) l="([-\d.]+)" b="([-\d.]+)" r="([-\d.]+)" t="([-\d.]+)"`)
	reRot  = regexp.MustCompile(`<Rotate v="(-?\d+)"`)
)

// PageInfo lists the pages of a PDF (also validates that MuPDF can open it).
func PageInfo(ctx context.Context, mutool, pdf string) ([]Page, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, mutool, "pages", pdf)
	var out bytes.Buffer
	cmd.Stdout = &limitedBuffer{b: &out, max: 16 << 20}
	if err := cmd.Run(); err != nil {
		return nil, errors.New("PDF illisible")
	}
	var pages []Page
	for _, m := range rePage.FindAllSubmatch(out.Bytes(), -1) {
		n, _ := strconv.Atoi(string(m[1]))
		p := Page{Number: n}
		var media, crop []float64
		for _, b := range reBox.FindAllSubmatch(m[2], -1) {
			v := make([]float64, 4)
			for i := range v {
				v[i], _ = strconv.ParseFloat(string(b[i+2]), 64)
			}
			if string(b[1]) == "CropBox" {
				crop = v
			} else {
				media = v
			}
		}
		box := media
		if crop != nil {
			box = crop
		}
		if box == nil {
			continue
		}
		p.Width, p.Height = math.Abs(box[2]-box[0]), math.Abs(box[3]-box[1])
		if r := reRot.FindSubmatch(m[2]); r != nil {
			p.Rotate, _ = strconv.Atoi(string(r[1]))
		}
		pages = append(pages, p)
	}
	if len(pages) == 0 {
		return nil, errors.New("PDF sans page")
	}
	return pages, nil
}

type limitedBuffer struct {
	b   *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.b.Len()+len(p) > l.max {
		return 0, errors.New("output too large")
	}
	return l.b.Write(p)
}

// a4 returns the A4 canvas size in pixels.
func a4(dpi int) (int, int) {
	return int(210/25.4*float64(dpi) + 0.5), int(297/25.4*float64(dpi) + 0.5)
}

// backRotation returns the extra rotation of a back side for the printer's sheet-back mode.
func backRotation(sheetBack string, tumble bool) int {
	switch sheetBack {
	case "rotated":
		if !tumble {
			return 180
		}
	case "manual-tumble":
		if tumble {
			return 180
		}
	case "flipped":
		// would need a mirror, which mutool cannot do; approximated by none
	}
	return 0
}

// Convert renders the selected pages of pdf as PWG Raster into w.
// It returns the number of raster pages written (including blank separator pages).
func Convert(ctx context.Context, pdf string, info []Page, w io.Writer, o Options) (int, error) {
	if o.DPI <= 0 {
		o.DPI = 300
	}
	if o.Copies < 1 {
		o.Copies = 1
	}
	if len(o.Pages) == 0 {
		return 0, errors.New("aucune page à imprimer")
	}
	byNum := map[int]Page{}
	for _, p := range info {
		byNum[p.Number] = p
	}
	W, H := a4(o.DPI)
	// Sequence of pages (0 = blank): each copy starts on a new sheet in duplex.
	var seq []int
	for c := 0; c < o.Copies; c++ {
		seq = append(seq, o.Pages...)
		if o.Duplex && len(o.Pages)%2 == 1 && c < o.Copies-1 {
			seq = append(seq, 0)
		}
	}
	bw := bufio.NewWriterSize(w, 256<<10)
	if _, err := bw.WriteString("RaS2"); err != nil {
		return 0, err
	}
	hdr := pageHeader{duplex: o.Duplex, tumble: o.Tumble, dpi: o.DPI, width: W, height: H, color: o.Color,
		quality: o.Quality, totalPages: len(seq), pageSizeName: "iso_a4_210x297mm", mediaType: "stationery"}
	for i, num := range seq {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if num == 0 {
			if err := writeBlankPage(bw, hdr); err != nil {
				return 0, err
			}
			continue
		}
		p, ok := byNum[num]
		if !ok {
			return 0, fmt.Errorf("page %d absente", num)
		}
		rot := 0
		eff := p
		if (p.Rotate/90)%2 != 0 {
			eff.Width, eff.Height = p.Height, p.Width
		}
		if eff.Width > eff.Height*1.02 { // landscape page on portrait paper
			rot = 90 // clockwise = reverse-landscape, the ET-3956's preference
			eff.Width, eff.Height = eff.Height, eff.Width
		}
		if o.Duplex && i%2 == 1 {
			rot = (rot + backRotation(o.SheetBack, o.Tumble)) % 360
		}
		// A4 pages are rendered full size; other sizes are fitted in the printable area.
		bwPx, bhPx := W, H
		if math.Abs(eff.Width-595.3) > 12 || math.Abs(eff.Height-841.9) > 17 {
			margin := int(3.0 / 25.4 * float64(o.DPI))
			bwPx, bhPx = W-2*margin, H-2*margin
		}
		if err := renderPage(ctx, bw, pdf, num, rot, bwPx, bhPx, hdr, o); err != nil {
			return 0, err
		}
	}
	return len(seq), bw.Flush()
}

// renderPage runs mutool for one page and writes it centred on the canvas.
func renderPage(ctx context.Context, w *bufio.Writer, pdf string, num, rot, boxW, boxH int, hdr pageHeader, o Options) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	format := "pgm"
	bpp := 1
	if o.Color {
		format, bpp = "ppm", 3
	}
	cmd := exec.CommandContext(ctx, o.Mutool, "draw", "-q", "-r", strconv.Itoa(o.DPI),
		"-w", strconv.Itoa(boxW), "-h", strconv.Itoa(boxH), "-R", strconv.Itoa(rot),
		"-F", format, "-o", "-", pdf, strconv.Itoa(num))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("mutool: %w", err)
	}
	werr := writePNMPage(w, bufio.NewReaderSize(stdout, 256<<10), hdr, bpp, o.Eco)
	io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil && werr == nil {
		werr = fmt.Errorf("rendu de la page %d impossible", num)
	}
	return werr
}

// writePNMPage reads a binary PGM/PPM image and writes it centred on the canvas.
func writePNMPage(w *bufio.Writer, r *bufio.Reader, hdr pageHeader, bpp int, eco bool) error {
	iw, ih, err := readPNMHeader(r, bpp)
	if err != nil {
		return err
	}
	if _, err := w.Write(hdr.bytes()); err != nil {
		return err
	}
	W, H := hdr.width, hdr.height
	offX, offY := (W-iw)/2, (H-ih)/2
	line := make([]byte, W*bpp)
	src := make([]byte, iw*bpp)
	pw := newPageWriter(w, W, bpp)
	white := func() {
		for i := range line {
			line[i] = 0xFF
		}
	}
	for y := 0; y < H; y++ {
		sy := y - offY
		white()
		if sy >= 0 && sy < ih {
			if _, err := io.ReadFull(r, src); err != nil {
				return errors.New("rendu incomplet")
			}
			if eco {
				for i, v := range src {
					src[i] = ecoLUT[v]
				}
			}
			// copy src into line at offX, cropping if wider than the canvas
			sx0, dx0 := 0, offX
			if dx0 < 0 {
				sx0, dx0 = -dx0, 0
			}
			n := min(iw-sx0, W-dx0)
			if n > 0 {
				copy(line[dx0*bpp:(dx0+n)*bpp], src[sx0*bpp:(sx0+n)*bpp])
			}
		}
		if err := pw.line(line); err != nil {
			return err
		}
	}
	return pw.flush()
}

func readPNMHeader(r *bufio.Reader, bpp int) (int, int, error) {
	tok := func() (string, error) {
		var b []byte
		for {
			c, err := r.ReadByte()
			if err != nil {
				return "", err
			}
			if c == '#' {
				r.ReadString('\n')
				continue
			}
			if c == ' ' || c == '\n' || c == '\r' || c == '\t' {
				if len(b) > 0 {
					return string(b), nil
				}
				continue
			}
			b = append(b, c)
			if len(b) > 16 {
				return "", errors.New("PNM invalide")
			}
		}
	}
	magic, err := tok()
	if err != nil {
		return 0, 0, errors.New("rendu vide")
	}
	if (bpp == 1 && magic != "P5") || (bpp == 3 && magic != "P6") {
		return 0, 0, errors.New("PNM inattendu: " + magic)
	}
	ws, _ := tok()
	hs, _ := tok()
	ms, err := tok()
	iw, e1 := strconv.Atoi(ws)
	ih, e2 := strconv.Atoi(hs)
	if err != nil || e1 != nil || e2 != nil || ms != "255" || iw <= 0 || ih <= 0 || iw > 20000 || ih > 20000 {
		return 0, 0, errors.New("PNM invalide")
	}
	return iw, ih, nil
}
