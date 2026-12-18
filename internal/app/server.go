package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eraby-fr/ape_printer/internal/escl"
	"github.com/eraby-fr/ape_printer/internal/ipp"
	"github.com/eraby-fr/ape_printer/internal/netguard"
	"github.com/eraby-fr/ape_printer/internal/pdfinfo"
)

// Server wires everything together.
type Server struct {
	env      *Env
	log      *slog.Logger
	auth     *Authenticator
	sessions *Sessions
	limiter  *LoginLimiter
	uploads  *Uploads
	printer  *PrinterManager
	scans    *ScanManager
	settings *SettingsStore
	static   fs.FS
}

// New builds the server.
func New(env *Env, log *slog.Logger, static fs.FS) (*Server, error) {
	settings, err := NewSettingsStore(env.DataDir, env.InitialPrinter)
	if err != nil {
		return nil, err
	}
	purgeSpool(env.SpoolDir, log)
	uploads, err := NewUploads(env.SpoolDir)
	if err != nil {
		return nil, err
	}
	policy := netguard.Policy{AllowLoopback: env.AllowLoopback}
	scans, err := NewScanManager(env.SpoolDir, policy, log, env.ScanBackRotate)
	if err != nil {
		return nil, err
	}
	s := &Server{
		env:      env,
		log:      log,
		auth:     NewAuthenticator(env.UserPassword, env.AdminPassword),
		limiter:  NewLoginLimiter(),
		uploads:  uploads,
		printer:  NewPrinterManager(policy, log, env.Mutool, env.SpoolDir, env.SheetBack),
		scans:    scans,
		settings: settings,
		static:   static,
	}
	s.sessions = NewSessions(env.SessionTTL, env.SessionIdle, func(id string) {
		uploads.RemoveOwner(id)
		scans.RemoveOwner(id)
	})
	if uri := settings.Get().PrinterURI; uri != "" {
		if err := s.printer.SetURI(uri); err != nil {
			log.Warn("printer uri from config rejected", "err", err)
		}
	}
	if err := s.configureScanner(settings.Get()); err != nil {
		log.Warn("scanner url from config rejected", "err", err)
	}
	return s, nil
}

// Janitor periodically drops expired sessions, uploads and limiter entries.
func (s *Server) Janitor(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.uploads.Close()
			s.scans.Close()
			return
		case <-t.C:
			s.sessions.Sweep()
			s.uploads.Sweep()
			s.scans.Sweep()
			s.limiter.Sweep()
		}
	}
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })

	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.authed(RoleUser, s.handleLogout))
	mux.HandleFunc("GET /api/me", s.authed(RoleUser, s.handleMe))
	mux.HandleFunc("GET /api/status", s.authed(RoleUser, s.handleStatus))
	mux.HandleFunc("GET /api/files", s.authed(RoleUser, s.handleListFiles))
	mux.HandleFunc("POST /api/files", s.authed(RoleUser, s.handleUpload))
	mux.HandleFunc("DELETE /api/files/{id}", s.authed(RoleUser, s.handleDeleteFile))
	mux.HandleFunc("POST /api/print", s.authed(RoleUser, s.handlePrint))
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.authed(RoleUser, s.handleCancel))
	mux.HandleFunc("DELETE /api/jobs/{id}", s.authed(RoleUser, s.handleRemoveJobs))
	mux.HandleFunc("DELETE /api/jobs", s.authed(RoleUser, s.handleRemoveJobs))
	mux.HandleFunc("GET /api/admin/config", s.authed(RoleAdmin, s.handleGetConfig))
	mux.HandleFunc("PUT /api/admin/config", s.authed(RoleAdmin, s.handlePutConfig))
	mux.HandleFunc("POST /api/admin/probe", s.authed(RoleAdmin, s.handleProbe))
	mux.HandleFunc("POST /api/admin/testpage", s.authed(RoleAdmin, s.handleTestPage))
	mux.HandleFunc("POST /api/admin/scanprobe", s.authed(RoleAdmin, s.handleScanProbe))
	mux.HandleFunc("GET /api/scan", s.authed(RoleUser, s.handleScanStatus))
	mux.HandleFunc("POST /api/scan/start", s.authed(RoleUser, s.scanOn(s.handleScanStart)))
	mux.HandleFunc("POST /api/scan/cancel", s.authed(RoleUser, s.handleScanCancel))
	mux.HandleFunc("GET /api/scan/pages/{id}", s.authed(RoleUser, s.handleScanPage))
	mux.HandleFunc("DELETE /api/scan/pages/{id}", s.authed(RoleUser, s.handleScanDeletePage))
	mux.HandleFunc("DELETE /api/scan", s.authed(RoleUser, s.handleScanClear))
	mux.HandleFunc("GET /api/scan/download", s.authed(RoleUser, s.handleScanDownload))
	mux.HandleFunc("POST /api/scan/copy", s.authed(RoleUser, s.scanOn(s.handleScanCopy)))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) { jsonError(w, http.StatusNotFound, "introuvable") })

	files := http.FileServerFS(s.static)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" {
			if _, err := fs.Stat(s.static, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		files.ServeHTTP(w, r)
	})
	return securityHeaders(mux)
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		jsonError(w, http.StatusUnsupportedMediaType, "JSON attendu")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		jsonError(w, http.StatusBadRequest, "requête invalide")
		return false
	}
	return true
}

func (s *Server) cookieName() string {
	if s.env.InsecureCookie {
		return "ape_session"
	}
	return "__Host-ape_session"
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !s.env.InsecureCookie,
		SameSite: http.SameSiteStrictMode,
	})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, sess *Session, tok string)

// authed enforces a valid session with at least the given role, plus CSRF on mutations.
func (s *Server) authed(min Role, h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(s.cookieName())
		if err != nil {
			jsonError(w, http.StatusUnauthorized, "connexion requise")
			return
		}
		sess := s.sessions.Get(c.Value)
		if sess == nil {
			s.setCookie(w, "", -1)
			jsonError(w, http.StatusUnauthorized, "session expirée")
			return
		}
		if min == RoleAdmin && sess.Role != RoleAdmin {
			jsonError(w, http.StatusForbidden, "accès réservé à l'administrateur")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !sameOrigin(r) {
				jsonError(w, http.StatusForbidden, "requête refusée")
				return
			}
			tok := r.Header.Get("X-CSRF-Token")
			if tok == "" || !constantEq(tok, sess.CSRF) {
				jsonError(w, http.StatusForbidden, "jeton de sécurité invalide, rechargez la page")
				return
			}
		}
		h(w, r, sess, c.Value)
	}
}

func constantEq(a, b string) bool {
	return len(a) == len(b) && subtleEq([]byte(a), []byte(b))
}

func userName(sess *Session) string {
	if sess.Role == RoleAdmin {
		return "ape-admin"
	}
	return "ape-membre"
}

// ---------- auth ----------

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r, s.env.TrustedProxies)
	if !sameOrigin(r) {
		jsonError(w, http.StatusForbidden, "requête refusée")
		return
	}
	if ok, wait := s.limiter.Allowed(ip); !ok {
		s.log.Warn("login throttled", "ip", ip)
		w.Header().Set("Retry-After", itoa(int(wait.Seconds())+1))
		jsonError(w, http.StatusTooManyRequests, "Trop de tentatives. Réessayez dans "+humanDuration(wait)+".")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	role := Role("")
	if len(body.Password) <= 256 {
		role = s.auth.Check(body.Password)
	}
	if role == "" {
		s.limiter.Fail(ip)
		s.log.Warn("login failed", "ip", ip)
		time.Sleep(400 * time.Millisecond)
		jsonError(w, http.StatusUnauthorized, "Mot de passe incorrect.")
		return
	}
	s.limiter.Success(ip)
	tok, sess := s.sessions.Create(role)
	s.setCookie(w, tok, int(s.env.SessionTTL.Seconds()))
	s.log.Info("login", "ip", ip, "role", role, "session", sess.ID)
	writeJSON(w, http.StatusOK, map[string]any{"role": sess.Role, "csrf": sess.CSRF})
}

func (s *Server) handleLogout(w http.ResponseWriter, _ *http.Request, sess *Session, tok string) {
	s.sessions.Delete(tok)
	s.setCookie(w, "", -1)
	s.log.Info("logout", "session", sess.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, _ *http.Request, sess *Session, _ string) {
	writeJSON(w, http.StatusOK, map[string]any{"role": sess.Role, "csrf": sess.CSRF, "maxFileMB": s.env.MaxFileBytes >> 20})
}

// ---------- status ----------

type jobView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Completed  int    `json:"completed"`
	Sent       int    `json:"sent"`
	Error      string `json:"error,omitempty"`
	Total      int    `json:"total"`
	Time       int64  `json:"time"`
	Mine       bool   `json:"mine"`
	Cancelable bool   `json:"cancelable"`
	Removable  bool   `json:"removable"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	set := s.settings.Get()
	st := s.printer.Status(r.Context(), set.InkAlert, 4*time.Second)
	jobs := []jobView{}
	for _, j := range s.printer.Jobs(10) {
		mine := j.Owner == sess.ID
		jobs = append(jobs, jobView{
			ID: j.ID, Name: j.Name, State: j.State, Completed: j.Completed, Total: j.Total,
			Sent: j.Sent, Error: j.Error,
			Time: j.Created.Unix(), Mine: mine,
			Cancelable: !finished(j.State) && (mine || sess.Role == RoleAdmin),
			Removable:  finished(j.State),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"printer": st,
		"jobs":    jobs,
		"defaults": map[string]any{
			"color": set.DefaultColor, "sides": set.DefaultSides, "quality": set.DefaultQuality,
			"maxPages": set.MaxPages, "maxCopies": set.MaxCopies,
		},
	})
}

// ---------- files ----------

func (s *Server) handleListFiles(w http.ResponseWriter, _ *http.Request, sess *Session, _ string) {
	writeJSON(w, http.StatusOK, s.uploads.List(sess.ID))
}

type uploadResult struct {
	Name  string  `json:"name"`
	File  *Upload `json:"file,omitempty"`
	Error string  `json:"error,omitempty"`
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	maxFile := s.env.MaxFileBytes
	r.Body = http.MaxBytesReader(w, r.Body, 10*maxFile+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		jsonError(w, http.StatusBadRequest, "envoi invalide")
		return
	}
	results := []uploadResult{}
	for len(results) < 10 {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			jsonError(w, http.StatusBadRequest, "envoi interrompu ou trop volumineux")
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			part.Close()
			continue
		}
		name := sanitizeName(part.FileName())
		res := uploadResult{Name: name}
		up, err := s.saveUpload(sess.ID, name, part, maxFile)
		part.Close()
		if err != nil {
			res.Error = err.Error()
		} else {
			res.File = up
			s.log.Info("upload", "session", sess.ID, "size", up.Size, "pages", up.Pages)
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, results)
}

var errNotPDF = errors.New("ce fichier n'est pas un PDF")

func (s *Server) saveUpload(owner, name string, src io.Reader, maxFile int64) (*Upload, error) {
	path, err := s.uploads.Reserve(owner, maxFile)
	if err != nil {
		io.Copy(io.Discard, src)
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		s.log.Error("upload create", "err", err)
		return nil, errors.New("erreur d'enregistrement")
	}
	n, err := io.Copy(f, io.LimitReader(src, maxFile+1))
	f.Close()
	fail := func(e error) (*Upload, error) { os.Remove(path); return nil, e }
	if err != nil {
		return fail(errors.New("envoi interrompu"))
	}
	if n > maxFile {
		io.Copy(io.Discard, src)
		return fail(errors.New("fichier trop volumineux (" + itoa(int(maxFile>>20)) + " Mo max)"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(errors.New("erreur d'enregistrement"))
	}
	if !pdfinfo.HasSignature(data) {
		return fail(errNotPDF)
	}
	pages := pdfinfo.CountPages(data)
	if exact, err := s.printer.CountPages(context.Background(), path); err != nil {
		return fail(errors.New("PDF illisible ou endommagé"))
	} else if exact > 0 {
		pages = exact
	}
	return s.uploads.Add(owner, path, name, n, pages)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	if !s.uploads.Remove(sess.ID, r.PathValue("id")) {
		jsonError(w, http.StatusNotFound, "fichier introuvable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- print ----------

func (s *Server) handlePrint(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	var req PrintRequest
	if !readJSON(w, r, &req) {
		return
	}
	set := s.settings.Get()
	st := s.printer.Status(r.Context(), set.InkAlert, 4*time.Second)
	if st.Level == "unconfigured" || st.Level == "offline" {
		jsonError(w, http.StatusServiceUnavailable, st.Label+" : impossible d'imprimer pour le moment.")
		return
	}
	if !st.Caps.PDF {
		jsonError(w, http.StatusServiceUnavailable, "L'imprimante n'accepte pas les PDF.")
		return
	}
	spec, err := req.validate(set, st.Caps)
	ranges := spec.Ranges
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Resolve files and enforce the page budget before sending anything.
	type item struct {
		up    *Upload
		total int
	}
	var items []item
	seen := map[string]bool{}
	budget := 0
	for _, id := range req.Files {
		if seen[id] {
			continue
		}
		seen[id] = true
		up := s.uploads.Get(sess.ID, id)
		if up == nil {
			jsonError(w, http.StatusBadRequest, "document introuvable, déposez-le à nouveau")
			return
		}
		if up.Pages == 0 && len(ranges) == 0 {
			jsonError(w, http.StatusBadRequest, "Nombre de pages de « "+up.Name+" » indéterminé : indiquez une plage de pages.")
			return
		}
		pages := up.Pages
		if pages == 0 {
			pages = 9999
		}
		total := selectedPages(ranges, pages) * req.Copies
		if total == 0 {
			jsonError(w, http.StatusBadRequest, "La plage de pages ne correspond à aucune page de « "+up.Name+" ».")
			return
		}
		budget += total
		items = append(items, item{up, total})
	}
	if budget > set.MaxPages {
		jsonError(w, http.StatusBadRequest, "Trop de pages ("+itoa(budget)+") : la limite est de "+itoa(set.MaxPages)+" pages par impression.")
		return
	}
	var jobs []string
	for _, it := range items {
		j, err := s.printer.PrintPDF(r.Context(), sess.ID, userName(sess), it.up.Name, it.up.path, spec, st.Caps, it.total)
		if err != nil {
			s.log.Error("print", "session", sess.ID, "err", err)
			jsonError(w, printErrStatus(err), printErrMsg(err, "Impression de « "+it.up.Name+" » impossible."))
			return
		}
		s.uploads.Remove(sess.ID, it.up.ID)
		s.log.Info("print", "session", sess.ID, "role", sess.Role, "job", j.ID, "impressions", it.total,
			"color", req.Color, "sides", req.Sides)
		jobs = append(jobs, j.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "pages": budget})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	if err := s.printer.Cancel(r.Context(), r.PathValue("id"), sess.ID, sess.Role == RoleAdmin, userName(sess)); err != nil {
		s.log.Warn("cancel", "session", sess.ID, "err", err)
		jsonError(w, http.StatusBadRequest, "Annulation impossible.")
		return
	}
	s.log.Info("cancel", "session", sess.ID, "job", r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRemoveJobs removes finished jobs from the shared history: one job
// (DELETE /api/jobs/{id}) or all of them (DELETE /api/jobs). Jobs still being
// sent or printed are kept.
func (s *Server) handleRemoveJobs(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	id := r.PathValue("id")
	n := s.printer.RemoveJobs(id)
	if id != "" && n == 0 {
		jsonError(w, http.StatusBadRequest, "Ce travail n'est pas terminé.")
		return
	}
	s.log.Info("jobs removed", "session", sess.ID, "job", id, "count", n)
	writeJSON(w, http.StatusOK, map[string]int{"removed": n})
}

// ---------- admin ----------

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request, _ *Session, _ string) {
	writeJSON(w, http.StatusOK, s.settings.Get())
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	var set Settings
	if !readJSON(w, r, &set) {
		return
	}
	if set.PrinterURI != "" {
		norm, err := ipp.NormalizeURI(set.PrinterURI)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		set.PrinterURI = norm
	}
	if set.ScannerURL != "" {
		norm, err := escl.NormalizeURL(set.ScannerURL)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		set.ScannerURL = norm
	}
	if err := set.Validate(); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.printer.SetURI(set.PrinterURI); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.configureScanner(set); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.settings.Set(set); err != nil {
		s.log.Error("save config", "err", err)
		jsonError(w, http.StatusInternalServerError, "Enregistrement impossible.")
		return
	}
	s.log.Info("config saved", "session", sess.ID, "printer", set.PrinterURI)
	writeJSON(w, http.StatusOK, set)
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request, _ *Session, _ string) {
	var body struct {
		URI string `json:"uri"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	info, err := s.printer.Probe(r.Context(), body.URI)
	if err != nil {
		msg := "Imprimante injoignable à cette adresse."
		if errors.Is(err, ipp.ErrForbiddenAddress) {
			msg = ipp.ErrForbiddenAddress.Error()
		} else if _, e2 := ipp.NormalizeURI(body.URI); e2 != nil {
			msg = e2.Error()
		}
		s.log.Warn("probe", "err", err)
		jsonError(w, http.StatusBadGateway, msg)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleTestPage(w http.ResponseWriter, r *http.Request, sess *Session, _ string) {
	st := s.printer.Status(r.Context(), s.settings.Get().InkAlert, 0)
	if !st.Caps.PDF {
		jsonError(w, http.StatusServiceUnavailable, "Imprimante indisponible ou PDF non supporté.")
		return
	}
	path := filepath.Join(s.env.SpoolDir, "ape-testpage-"+randomToken()[:12]+".pdf")
	if err := os.WriteFile(path, testPagePDF(testPageLines(st.Model)), 0o600); err != nil {
		jsonError(w, http.StatusInternalServerError, "Préparation de la page de test impossible.")
		return
	}
	defer os.Remove(path)
	color := "color"
	if !st.Caps.Color {
		color = "monochrome"
	}
	q := 4
	if len(st.Caps.Quality) > 0 && !has(intsToStrings(st.Caps.Quality), "4") {
		q = st.Caps.Quality[0]
	}
	sp := PrintSpec{Copies: 1, Color: color, Sides: "one-sided", Quality: q, Orientation: "auto"}
	j, err := s.printer.PrintPDF(r.Context(), sess.ID, userName(sess), "Page de test APE", path, sp, st.Caps, 1)
	if err != nil {
		s.log.Error("test page", "err", err)
		jsonError(w, printErrStatus(err), printErrMsg(err, "Impression de la page de test impossible."))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"job": j.ID})
}
