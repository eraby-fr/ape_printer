package app

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/eraby-fr/ape_printer/internal/ipp"
	"github.com/eraby-fr/ape_printer/internal/raster"
)

// errNotPrintable is returned when the printer accepts neither PDF nor PWG Raster.
var errNotPrintable = errors.New("l'imprimante n'accepte pas ce document")

// CountPages returns the exact page count of a PDF using MuPDF, or 0 if unavailable.
func (p *PrinterManager) CountPages(ctx context.Context, pdf string) (int, error) {
	if p.mutool == "" {
		return 0, nil
	}
	pages, err := raster.PageInfo(ctx, p.mutool, pdf)
	if err != nil {
		return 0, err
	}
	return len(pages), nil
}

// PrintPDF prints a PDF file: as-is when the printer accepts PDF, otherwise
// converted to PWG Raster (copies, page selection and back-side rotation
// applied by the service). total is the number of impressions for the history.
func (p *PrinterManager) PrintPDF(ctx context.Context, owner, user, name, pdf string, sp PrintSpec, caps Caps, total int) (*Job, error) {
	switch {
	case caps.Native:
		f, err := os.Open(pdf)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return p.Submit(ctx, owner, user, name, "application/pdf", "", total, nativeAttrs(sp, caps), f)
	case caps.Raster:
		start := time.Now()
		info, err := raster.PageInfo(ctx, p.mutool, pdf)
		if err != nil {
			return nil, err
		}
		pages := pageList(sp.Ranges, len(info))
		if len(pages) == 0 {
			return nil, errors.New("la sélection ne contient aucune page")
		}
		out := filepath.Join(p.spool, "ape-raster-"+randomToken()[:16]+".pwg")
		f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		defer os.Remove(out)
		defer f.Close()
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		n, err := raster.Convert(cctx, pdf, info, f, raster.Options{
			Mutool: p.mutool, DPI: 300, Color: sp.Color == "color",
			Duplex: sp.Sides != "one-sided", Tumble: sp.Sides == "two-sided-short-edge",
			SheetBack: caps.SheetBack, Copies: sp.Copies, Pages: pages, Quality: sp.Quality,
		})
		cancel()
		if err != nil {
			p.log.Error("raster conversion", "err", err)
			return nil, errors.New("conversion du document impossible")
		}
		if _, err := f.Seek(0, 0); err != nil {
			return nil, err
		}
		st, _ := f.Stat()
		attrs := rasterAttrs(sp, caps)
		if caps.Gzip {
			gz, size, err := p.gzipFile(f)
			if err == nil {
				defer os.Remove(gz.Name())
				defer gz.Close()
				p.log.Info("raster ready", "pages", n, "bytes", st.Size(), "gzip", size, "ms", time.Since(start).Milliseconds())
				j, err := p.Submit(ctx, owner, user, name, "image/pwg-raster", "gzip", total, attrs, gz)
				var se ipp.StatusError
				if !errors.As(err, &se) || se.Code < 0x0400 || se.Code > 0x04FF {
					return j, err
				}
				// Refused by the printer: never compress again, resend uncompressed.
				p.noGzip.Store(true)
				p.log.Warn("gzip refused by printer, falling back", "status", se.Code)
				if _, err := f.Seek(0, 0); err != nil {
					return nil, err
				}
			} else {
				p.log.Warn("gzip", "err", err)
			}
		} else {
			p.log.Info("raster ready", "pages", n, "bytes", st.Size(), "ms", time.Since(start).Milliseconds())
		}
		return p.Submit(ctx, owner, user, name, "image/pwg-raster", "", total, attrs, f)
	default:
		return nil, errNotPrintable
	}
}

// gzipFile compresses src (from its start) into a new spool file, positioned at 0.
func (p *PrinterManager) gzipFile(src *os.File) (*os.File, int64, error) {
	if _, err := src.Seek(0, 0); err != nil {
		return nil, 0, err
	}
	dst, err := os.CreateTemp(p.spool, "ape-raster-*.pwg.gz")
	if err != nil {
		return nil, 0, err
	}
	fail := func(err error) (*os.File, int64, error) {
		dst.Close()
		os.Remove(dst.Name())
		return nil, 0, err
	}
	zw, _ := gzip.NewWriterLevel(dst, gzip.BestSpeed) // CPU-light; raster RLE already removes most redundancy
	if _, err := io.Copy(zw, src); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	size, err := dst.Seek(0, io.SeekCurrent)
	if err != nil {
		return fail(err)
	}
	if _, err := dst.Seek(0, 0); err != nil {
		return fail(err)
	}
	return dst, size, nil
}
