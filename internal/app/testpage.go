package app

import (
	"bytes"
	"fmt"
	"strings"
	"time"
)

// testPagePDF generates a minimal one-page A4 PDF.
func testPagePDF(lines []string) []byte {
	var content strings.Builder
	content.WriteString("BT /F1 22 Tf 60 760 Td (Page de test - APE Saint-Agathon) Tj ET\n")
	y := 720
	for _, l := range lines {
		fmt.Fprintf(&content, "BT /F1 12 Tf 60 %d Td (%s) Tj ET\n", y, pdfEscape(l))
		y -= 20
	}
	// colour bars to check ink
	bars := []string{"0 0 0", "0 1 1", "1 0 1", "1 1 0"}
	for i, rgb := range bars {
		// CMY approximated in RGB: cyan = 0 1 1, magenta = 1 0 1, yellow = 1 1 0
		fmt.Fprintf(&content, "%s rg %d 400 100 120 re f\n", rgb, 60+i*120)
	}
	stream := content.String()

	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

func pdfEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '(' || r == ')' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 32 || r > 126:
			b.WriteByte('?')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func testPageLines(model string) []string {
	return []string{
		"Imprimante : " + model,
		"Date : " + time.Now().Format("02/01/2006 15:04"),
		"Si vous lisez cette page, le service d'impression fonctionne.",
	}
}
