package app

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/eraby-fr/ape_printer/internal/ipp"
)

// PrintRequest is the JSON body of POST /api/print.
type PrintRequest struct {
	Files       []string `json:"files"`
	Copies      int      `json:"copies"`
	Color       string   `json:"color"`       // color | monochrome
	Sides       string   `json:"sides"`       // one-sided | two-sided-long-edge | two-sided-short-edge
	Pages       string   `json:"pages"`       // "" = all, else "1-3,5"
	Quality     int      `json:"quality"`     // 3 | 4 | 5
	Orientation string   `json:"orientation"` // auto | portrait | landscape
}

// parsePageRanges parses "1-3, 5" into sorted, merged ranges.
func parsePageRanges(s string) ([]ipp.Range, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if len(s) > 100 {
		return nil, errors.New("plage de pages trop longue")
	}
	bad := errors.New("plage de pages invalide (ex. : 1-3,5)")
	var rs []ipp.Range
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			return nil, bad
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
				return nil, bad
			}
		}
		if a < 1 || b < a || b > 9999 {
			return nil, bad
		}
		rs = append(rs, ipp.Range{Lo: int32(a), Hi: int32(b)})
		if len(rs) > 20 {
			return nil, errors.New("trop de plages de pages")
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].Lo < rs[j].Lo })
	merged := []ipp.Range{rs[0]}
	for _, r := range rs[1:] {
		last := &merged[len(merged)-1]
		if r.Lo <= last.Hi+1 {
			last.Hi = max(last.Hi, r.Hi)
		} else {
			merged = append(merged, r)
		}
	}
	return merged, nil
}

// selectedPages counts the pages selected by ranges in a document of n pages (n>0).
func selectedPages(ranges []ipp.Range, n int) int {
	if len(ranges) == 0 {
		return n
	}
	c := 0
	for _, r := range ranges {
		hi := min(int(r.Hi), n)
		if hi >= int(r.Lo) {
			c += hi - int(r.Lo) + 1
		}
	}
	return c
}

// PrintSpec is a validated set of print options.
type PrintSpec struct {
	Copies      int
	Color       string // color | monochrome
	Sides       string
	Quality     int
	Orientation string // auto | portrait | landscape
	Ranges      []ipp.Range
	Eco         bool // ink saving done by the service (raster printers without draft)
}

// validate checks the request against settings and capabilities.
func (pr *PrintRequest) validate(set Settings, caps Caps) (PrintSpec, error) {
	var sp PrintSpec
	if len(pr.Files) == 0 {
		return sp, errors.New("aucun document sélectionné")
	}
	if len(pr.Files) > 10 {
		return sp, errors.New("10 documents maximum")
	}
	if pr.Copies < 1 || pr.Copies > set.MaxCopies {
		return sp, fmt.Errorf("nombre de copies : entre 1 et %d", set.MaxCopies)
	}
	if !oneOf(pr.Color, "color", "monochrome") {
		return sp, errors.New("mode couleur invalide")
	}
	if pr.Color == "color" && !caps.Color {
		return sp, errors.New("l'imprimante n'imprime pas en couleur")
	}
	if !oneOf(pr.Sides, "one-sided", "two-sided-long-edge", "two-sided-short-edge") {
		return sp, errors.New("option recto-verso invalide")
	}
	if pr.Sides != "one-sided" && !caps.Duplex {
		return sp, errors.New("l'imprimante ne gère pas le recto-verso")
	}
	if pr.Quality < 3 || pr.Quality > 5 {
		return sp, errors.New("qualité invalide")
	}
	if !oneOf(pr.Orientation, "auto", "portrait", "landscape") {
		return sp, errors.New("orientation invalide")
	}
	ranges, err := parsePageRanges(pr.Pages)
	if err != nil {
		return sp, err
	}
	if len(ranges) > 0 && !caps.PageRanges {
		return sp, errors.New("l'imprimante ne gère pas la sélection de pages")
	}
	q := pr.Quality
	eco := q == 3 && caps.EcoRaster
	if len(caps.Quality) > 0 && !has(intsToStrings(caps.Quality), strconv.Itoa(q)) {
		q = caps.Quality[0] // e.g. "Éco" on a printer without draft: lowest available
	}
	return PrintSpec{Copies: pr.Copies, Color: pr.Color, Sides: pr.Sides, Quality: q, Orientation: pr.Orientation, Ranges: ranges, Eco: eco}, nil
}

// nativeAttrs builds the IPP job attributes for a printer that accepts PDF.
func nativeAttrs(sp PrintSpec, caps Caps) []ipp.Attribute {
	attrs := []ipp.Attribute{
		{Name: "copies", Tag: ipp.TagInteger, Values: []any{int32(sp.Copies)}},
		{Name: "sides", Tag: ipp.TagKeyword, Values: []any{sp.Sides}},
		{Name: "print-color-mode", Tag: ipp.TagKeyword, Values: []any{sp.Color}},
	}
	if has(intsToStrings(caps.Quality), strconv.Itoa(sp.Quality)) {
		attrs = append(attrs, ipp.Attribute{Name: "print-quality", Tag: ipp.TagEnum, Values: []any{int32(sp.Quality)}})
	}
	if caps.Orientation {
		switch sp.Orientation {
		case "portrait":
			attrs = append(attrs, ipp.Attribute{Name: "orientation-requested", Tag: ipp.TagEnum, Values: []any{int32(3)}})
		case "landscape":
			attrs = append(attrs, ipp.Attribute{Name: "orientation-requested", Tag: ipp.TagEnum, Values: []any{int32(4)}})
		}
	}
	if len(sp.Ranges) > 0 {
		vals := make([]any, len(sp.Ranges))
		for i, r := range sp.Ranges {
			vals[i] = r
		}
		attrs = append(attrs, ipp.Attribute{Name: "page-ranges", Tag: ipp.TagRange, Values: vals})
	}
	return attrs
}

// rasterAttrs builds the IPP job attributes for a converted (PWG Raster) job:
// copies and page selection are already applied in the raster stream.
func rasterAttrs(sp PrintSpec, caps Caps) []ipp.Attribute {
	attrs := []ipp.Attribute{
		{Name: "sides", Tag: ipp.TagKeyword, Values: []any{sp.Sides}},
		{Name: "print-color-mode", Tag: ipp.TagKeyword, Values: []any{sp.Color}},
		{Name: "media", Tag: ipp.TagKeyword, Values: []any{"iso_a4_210x297mm"}},
	}
	if has(intsToStrings(caps.Quality), strconv.Itoa(sp.Quality)) {
		attrs = append(attrs, ipp.Attribute{Name: "print-quality", Tag: ipp.TagEnum, Values: []any{int32(sp.Quality)}})
	}
	return attrs
}

// pageList expands ranges over a document of n pages (all pages if no range).
func pageList(ranges []ipp.Range, n int) []int {
	var out []int
	if len(ranges) == 0 {
		for i := 1; i <= n; i++ {
			out = append(out, i)
		}
		return out
	}
	for _, r := range ranges {
		for i := int(r.Lo); i <= int(r.Hi) && i <= n; i++ {
			out = append(out, i)
		}
	}
	return out
}

func intsToStrings(in []int) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strconv.Itoa(v)
	}
	return out
}
