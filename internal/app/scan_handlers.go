package app

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eraby-fr/ape_printer/internal/escl"
	"github.com/eraby-fr/ape_printer/internal/ipp"
	"github.com/eraby-fr/ape_printer/internal/netguard"
	"github.com/eraby-fr/ape_printer/internal/pdfgen"
)

// purgeSpool removes leftovers of a previous run (uploads, scans) from the spool directory.
func purgeSpool(dir string, log *slog.Logger) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
				if strings.HasPrefix(e.Name(), "ape-") { // uploads, scans, raster and test-page leftovers
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				log.Warn("spool purge", "err", err)
			}
		}
	}
}

// scannerURL returns the effective eSCL URL for the settings.
func scannerURL(set Settings) string {
	if set.ScannerURL != "" {
		return set.ScannerURL
	}
	if set.PrinterURI != "" {
		return escl.FromPrinterURI(set.PrinterURI)
	}
	return ""
}

func (s *Server) configureScanner(set Settings) error {
	return s.scans.Configure(scannerURL(set), set.ScanEnabled)
}

// scanOn rejects the request when scanning is disabled.
func (s *Server) scanOn(h authedHandler) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, sess *Session, tok string) {
		if !s.settings.Get().ScanEnabled {
			jsonError(w, http.StatusForbidden, errScanDisabled.Error())
			return
		}
		h(w, r, sess, tok)
	}
}

func (s *Server) handleScanStatus(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	set := s.settings.Get()
	st := s.scans.Status(r.Context(), set.ScanMaxDPI, 4*time.Second)
	v := s.scans.View(sess.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"scanner":   st,
		"job":       v.Job,
		"busyOther": v.BusyOther,
		"pages":     v.Pages,
		"limits":    map[string]int{"maxPages": set.ScanMaxPages, "maxDpi": set.ScanMaxDPI},
	})
}

func (s *Server) handleScanStart(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	var req ScanRequest
	if !readJSON(w, r, &req) {
		return
	}
	job, err := s.scans.Start(sess.ID, req, s.settings.Get())
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errScanBusy) || errors.Is(err, errScanRunning) {
			code = http.StatusConflict
		}
		jsonError(w, code, err.Error())
		return
	}
	s.log.Info("scan start", "session", sess.ID, "role", sess.Role, "source", req.Source, "duplex", req.Duplex,
		"color", req.Color, "dpi", req.Resolution)
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleScanCancel(w http.ResponseWriter, _ *http.Request, sess *Session, _ string) {
	if err := s.scans.Cancel(sess.ID, sess.Role == RoleAdmin); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleScanPage(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	p := s.scans.Page(sess.ID, r.PathValue("id"))
	if p == nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Disposition", "inline")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (s *Server) handleScanDeletePage(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	if !s.scans.RemovePage(sess.ID, r.PathValue("id")) {
		jsonError(w, http.StatusNotFound, "page introuvable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleScanClear(w http.ResponseWriter, _ *http.Request, sess *Session, _ string) {
	s.scans.RemoveOwner(sess.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleScanDownload(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	pages := s.scans.pages(sess.ID)
	if len(pages) == 0 {
		jsonError(w, http.StatusNotFound, "aucune page numérisée")
		return
	}
	name := "scan-" + time.Now().Format("2006-01-02-1504")
	switch r.URL.Query().Get("format") {
	case "jpeg":
		if len(pages) == 1 {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.jpg"`)
			if err := pdfgen.CopyJPEG(w, pages[0].Page); err != nil {
				s.log.Error("scan jpeg", "err", err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.zip"`)
		if err := s.scans.WriteZIP(sess.ID, name, w); err != nil {
			s.log.Error("scan zip", "err", err)
		}
	default:
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.pdf"`)
		if err := s.scans.WritePDF(sess.ID, w); err != nil {
			s.log.Error("scan pdf", "err", err)
		}
	}
	s.log.Info("scan download", "session", sess.ID, "pages", len(pages))
}

// CopyRequest is the JSON body of POST /api/scan/copy (photocopy).
type CopyRequest struct {
	Copies int    `json:"copies"`
	Color  string `json:"color"`
	Sides  string `json:"sides"`
}

func (s *Server) handleScanCopy(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	var req CopyRequest
	if !readJSON(w, r, &req) {
		return
	}
	set := s.settings.Get()
	st := s.printer.Status(r.Context(), set.InkAlert, 4*time.Second)
	if st.Level == "unconfigured" || st.Level == "offline" || !st.Caps.PDF {
		jsonError(w, http.StatusServiceUnavailable, "Imprimante indisponible : photocopie impossible pour le moment.")
		return
	}
	pr := PrintRequest{Files: []string{"scan"}, Copies: req.Copies, Color: req.Color, Sides: req.Sides, Quality: 4, Orientation: "auto"}
	spec, err := pr.validate(set, st.Caps)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	n := len(s.scans.pages(sess.ID))
	if n == 0 {
		jsonError(w, http.StatusBadRequest, "Aucune page numérisée.")
		return
	}
	if total := n * req.Copies; total > set.MaxPages {
		jsonError(w, http.StatusBadRequest, "Trop de pages ("+itoa(total)+") : la limite est de "+itoa(set.MaxPages)+" pages par impression.")
		return
	}
	path, n, err := s.scans.TempPDF(sess.ID)
	if err != nil {
		s.log.Error("scan copy pdf", "err", err)
		jsonError(w, http.StatusInternalServerError, "Préparation de la copie impossible.")
		return
	}
	defer os.Remove(path)
	j, err := s.printer.PrintPDF(r.Context(), sess.ID, userName(sess), "Photocopie ("+itoa(n)+" p.)", path, spec, st.Caps, n*req.Copies)
	if err != nil {
		s.log.Error("scan copy print", "err", err)
		jsonError(w, http.StatusBadGateway, "L'imprimante a refusé la photocopie.")
		return
	}
	s.log.Info("photocopy", "session", sess.ID, "job", j.IPPID, "impressions", n*req.Copies)
	writeJSON(w, http.StatusOK, map[string]any{"job": j.ID, "pages": n * req.Copies})
}

func (s *Server) handleScanProbe(w http.ResponseWriter, r *http.Request, _ *Session, _ string) {
	var body struct {
		URL string `json:"url"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	u := strings.TrimSpace(body.URL)
	if u == "" {
		u = escl.FromPrinterURI(s.settings.Get().PrinterURI)
		if u == "" {
			if norm, err := ipp.NormalizeURI(s.settings.Get().PrinterURI); err == nil {
				u = escl.FromPrinterURI(norm)
			}
		}
	}
	info, err := s.scans.Probe(r.Context(), u, s.settings.Get().ScanMaxDPI)
	if err != nil {
		msg := "Scanner injoignable à cette adresse."
		if errors.Is(err, netguard.ErrForbidden) {
			msg = netguard.ErrForbidden.Error()
		} else if _, e2 := escl.NormalizeURL(u); e2 != nil {
			msg = e2.Error()
		}
		s.log.Warn("scan probe", "err", err)
		jsonError(w, http.StatusBadGateway, msg)
		return
	}
	writeJSON(w, http.StatusOK, info)
}
