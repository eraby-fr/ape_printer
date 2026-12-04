// Package pdfinfo provides minimal, defensive PDF inspection: signature check
// and page-count estimation, including pages hidden in compressed object streams.
package pdfinfo

import (
	"bytes"
	"compress/zlib"
	"io"
	"regexp"
)

const (
	maxInflatePerStream = 16 << 20
	maxInflateTotal     = 64 << 20
)

var (
	rePage   = regexp.MustCompile(`/Type\s*/Page(?:[^s]|$)`)
	reObjStm = regexp.MustCompile(`/Type\s*/ObjStm`)
	reStream = regexp.MustCompile(`stream\r?\n`)
)

// HasSignature reports whether b (the first bytes of a file) contains the PDF
// header "%PDF-" within the first 1024 bytes, as allowed by the spec.
func HasSignature(head []byte) bool {
	if len(head) > 1024 {
		head = head[:1024]
	}
	return bytes.Contains(head, []byte("%PDF-"))
}

// CountPages estimates the number of pages of a PDF. Returns 0 if unknown.
func CountPages(data []byte) int {
	n := len(rePage.FindAllIndex(data, -1))
	budget := maxInflateTotal
	for _, loc := range reObjStm.FindAllIndex(data, -1) {
		if budget <= 0 {
			break
		}
		rest := data[loc[1]:]
		// the dictionary ends before "stream"; it must be close by
		m := reStream.FindIndex(rest)
		if m == nil || m[0] > 2048 {
			continue
		}
		raw := rest[m[1]:]
		if end := bytes.Index(raw, []byte("endstream")); end >= 0 {
			raw = raw[:end]
		}
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		limit := min(maxInflatePerStream, budget)
		dec, _ := io.ReadAll(io.LimitReader(zr, int64(limit)))
		zr.Close()
		budget -= len(dec)
		n += len(rePage.FindAllIndex(dec, -1))
	}
	return n
}
