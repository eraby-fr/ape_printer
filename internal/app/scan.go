package app

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eraby-fr/ape_printer/internal/escl"
	"github.com/eraby-fr/ape_printer/internal/netguard"
	"github.com/eraby-fr/ape_printer/internal/pdfgen"
)

// ScanCaps are the scanner capabilities relevant to the UI.
type ScanCaps struct {
	Platen         bool  `json:"platen"`
	Adf            bool  `json:"adf"`
	AdfDuplex      bool  `json:"adfDuplex"`
	Color          bool  `json:"color"`
	Gray           bool  `json:"gray"`
	Resolutions    []int `json:"resolutions"`
	FeederCapacity int   `json:"feederCapacity"`
}

// ScanStatus is the scanner status for display.
type ScanStatus struct {
	Enabled    bool     `json:"enabled"`
	Configured bool     `json:"configured"`
	Level      string   `json:"level"` // ok | busy | warn | error | offline | unconfigured | disabled
	Label      string   `json:"label"`
	Details    []string `json:"details"`
	AdfLoaded  bool     `json:"adfLoaded"`
	Model      string   `json:"model"`
	Caps       ScanCaps `json:"caps"`
}

// ScanRequest is the JSON body of POST /api/scan/start.
type ScanRequest struct {
	Source     string `json:"source"` // adf | platen
	Duplex     bool   `json:"duplex"`
	Color      string `json:"color"` // color | gray
	Resolution int    `json:"resolution"`
}

type scanPage struct {
	pdfgen.Page
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

type scanDoc struct {
	pages   []scanPage
	bytes   int64
	updated time.Time
}

// ScanJob is a running or finished scan job.
type ScanJob struct {
	ID      string `json:"id"`
	State   string `json:"state"` // scanning | done | canceled | error
	Pages   int    `json:"pages"`
	Error   string `json:"error,omitempty"`
	Source  string `json:"source"`
	owner   string
	cancel  context.CancelFunc
	started time.Time
}

// ScanManager owns the eSCL client, a cached status, the global scan lock and
// the per-session scanned documents.
type ScanManager struct {
	policy     netguard.Policy
	log        *slog.Logger
	dir        string
	backRotate int // rotation of feeder back sides (Epson ET-3956: 180)

	mu       sync.Mutex
	client   *escl.Client
	enabled  bool
	caps     *escl.Capabilities
	capsAt   time.Time
	status   ScanStatus
	statusAt time.Time
	refresh  sync.Mutex
	active   *ScanJob
	last     map[string]*ScanJob
	docs     map[string]*scanDoc
}

const (
	maxScanPageBytes = 60 << 20
	maxScanDocBytes  = 400 << 20
	maxScanTotal     = 800 << 20
	scanDocTTL       = 30 * time.Minute
)

func NewScanManager(spool string, p netguard.Policy, log *slog.Logger, backRotate int) (*ScanManager, error) {
	dir, err := os.MkdirTemp(spool, "ape-scans-")
	if err != nil {
		return nil, err
	}
	return &ScanManager{policy: p, log: log, dir: dir, backRotate: backRotate, last: map[string]*ScanJob{}, docs: map[string]*scanDoc{}}, nil
}

// Configure sets the scanner URL ("" = unconfigured) and whether scanning is enabled.
func (m *ScanManager) Configure(url string, enabled bool) error {
	var c *escl.Client
	if url != "" {
		var err error
		if c, err = escl.NewClient(url, m.policy); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.client, m.enabled = c, enabled
	m.caps, m.capsAt, m.statusAt = nil, time.Time{}, time.Time{}
	m.mu.Unlock()
	return nil
}

func capsOfScanner(c *escl.Capabilities, maxDPI int) ScanCaps {
	sc := ScanCaps{Resolutions: []int{}, FeederCapacity: c.FeederCapacity}
	res := map[int]bool{}
	inputs := []*escl.InputCaps{}
	if c.Platen.SupportsJPEG() {
		sc.Platen = true
		inputs = append(inputs, c.Platen)
	}
	if c.AdfSimplex.SupportsJPEG() {
		sc.Adf = true
		inputs = append(inputs, c.AdfSimplex)
	}
	if sc.Adf && (c.AdfDuplex.SupportsJPEG() || (c.AdfDuplex != nil && has(c.AdfOptions, "Duplex"))) {
		sc.AdfDuplex = true
	}
	for _, in := range inputs {
		for _, cm := range in.ColorModes {
			switch cm {
			case "RGB24":
				sc.Color = true
			case "Grayscale8":
				sc.Gray = true
			}
		}
		for _, r := range in.ResolutionList() {
			if r >= 75 && r <= maxDPI {
				res[r] = true
			}
		}
	}
	for r := range res {
		sc.Resolutions = append(sc.Resolutions, r)
	}
	sort.Ints(sc.Resolutions)
	return sc
}

var adfStateFR = map[string][2]string{ // message, severity
	"ScannerAdfEmpty":               {"Chargeur vide", "info"},
	"ScannerAdfJam":                 {"Bourrage dans le chargeur", "error"},
	"ScannerAdfDoorOpen":            {"Capot du chargeur ouvert", "error"},
	"ScannerAdfHatchOpen":           {"Capot du chargeur ouvert", "error"},
	"ScannerAdfMispick":             {"Erreur d'entraînement du papier", "error"},
	"ScannerAdfMultipickDetected":   {"Plusieurs feuilles entraînées ensemble", "error"},
	"ScannerAdfDuplexPageTooShort":  {"Page trop courte pour le recto-verso", "error"},
	"ScannerAdfDuplexPageTooLong":   {"Page trop longue pour le recto-verso", "error"},
	"ScannerAdfInputTrayFailed":     {"Erreur du chargeur", "error"},
	"ScannerAdfInputTrayOverloaded": {"Trop de feuilles dans le chargeur", "error"},
}

// Status returns the cached scanner status, refreshed when older than maxAge.
func (m *ScanManager) Status(ctx context.Context, maxDPI int, maxAge time.Duration) ScanStatus {
	m.mu.Lock()
	fresh := time.Since(m.statusAt) < maxAge
	st := m.status
	m.mu.Unlock()
	if fresh {
		return st
	}
	if !m.refresh.TryLock() {
		return st
	}
	defer m.refresh.Unlock()
	st = m.fetchStatus(ctx, maxDPI)
	m.mu.Lock()
	m.status, m.statusAt = st, time.Now()
	m.mu.Unlock()
	return st
}

func (m *ScanManager) fetchStatus(ctx context.Context, maxDPI int) ScanStatus {
	m.mu.Lock()
	c, enabled, caps, capsAt := m.client, m.enabled, m.caps, m.capsAt
	scanning := m.active != nil
	m.mu.Unlock()
	st := ScanStatus{Enabled: enabled, Details: []string{}, Caps: ScanCaps{Resolutions: []int{}}}
	if !enabled {
		st.Level, st.Label = "disabled", "Numérisation désactivée"
		return st
	}
	if c == nil {
		st.Level, st.Label = "unconfigured", "Scanner non configuré"
		return st
	}
	st.Configured = true
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if caps == nil || time.Since(capsAt) > 10*time.Minute {
		var err error
		caps, err = c.Capabilities(ctx)
		if err != nil {
			m.log.Warn("scanner capabilities", "err", err)
			st.Level, st.Label = "offline", "Scanner hors ligne"
			st.Details = append(st.Details, "Le scanner ne répond pas.")
			return st
		}
		m.mu.Lock()
		m.caps, m.capsAt = caps, time.Now()
		m.mu.Unlock()
	}
	st.Model = caps.MakeAndModel
	st.Caps = capsOfScanner(caps, maxDPI)
	ss, err := c.Status(ctx)
	if err != nil {
		m.log.Warn("scanner status", "err", err)
		st.Level, st.Label = "offline", "Scanner hors ligne"
		st.Details = append(st.Details, "Le scanner ne répond pas.")
		return st
	}
	switch ss.State {
	case "Processing", "Testing":
		st.Level, st.Label = "busy", "Numérisation en cours"
	case "Stopped":
		st.Level, st.Label = "error", "Scanner arrêté"
	case "Down":
		st.Level, st.Label = "error", "Scanner hors service"
	default:
		st.Level, st.Label = "ok", "Prêt"
	}
	if scanning {
		st.Level, st.Label = "busy", "Numérisation en cours"
	}
	switch ss.AdfState {
	case "ScannerAdfLoaded":
		st.AdfLoaded = true
	case "", "ScannerAdfProcessing":
	default:
		if t, ok := adfStateFR[ss.AdfState]; ok && t[1] == "error" { // "empty" is shown by the UI itself
			st.Details = append(st.Details, t[0])
			if st.Level != "busy" {
				st.Level, st.Label = "error", t[0]
			}
		}
	}
	if !st.Caps.Platen && !st.Caps.Adf {
		st.Level, st.Label = "error", "Scanner incompatible"
		st.Details = append(st.Details, "Le scanner ne produit pas d'images JPEG.")
	}
	return st
}

// Probe queries a scanner (not necessarily the configured one) for the admin page.
func (m *ScanManager) Probe(ctx context.Context, url string, maxDPI int) (map[string]any, error) {
	c, err := escl.NewClient(url, m.policy)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	caps, err := c.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"url": c.Base(), "model": caps.MakeAndModel, "version": caps.Version, "caps": capsOfScanner(caps, 1200)}, nil
}

var (
	errScanBusy     = errors.New("Le scanner est déjà utilisé par un autre membre. Réessayez dans un instant.")
	errScanRunning  = errors.New("Une numérisation est déjà en cours.")
	errScanDisabled = errors.New("La numérisation est désactivée.")
	errScanDocFull  = errors.New("Le document numérisé a atteint sa taille maximale : téléchargez-le ou effacez-le.")
)

// Start validates the request and starts a background scan job.
func (m *ScanManager) Start(owner string, req ScanRequest, set Settings) (*ScanJob, error) {
	st := m.Status(context.Background(), set.ScanMaxDPI, 3*time.Second)
	if !st.Enabled {
		return nil, errScanDisabled
	}
	if st.Level == "offline" || st.Level == "unconfigured" {
		return nil, errors.New(st.Label + " : numérisation impossible pour le moment.")
	}
	es := escl.Settings{Resolution: req.Resolution, Width: escl.A4Width, Height: escl.A4Height}
	switch req.Source {
	case "adf":
		if !st.Caps.Adf {
			return nil, errors.New("ce scanner n'a pas de chargeur compatible")
		}
		es.Source = "Feeder"
		if req.Duplex {
			if !st.Caps.AdfDuplex {
				return nil, errors.New("le chargeur ne gère pas le recto-verso")
			}
			es.Duplex = true
		}
	case "platen":
		if req.Duplex {
			return nil, errors.New("le recto-verso n'est possible qu'avec le chargeur")
		}
		if !st.Caps.Platen {
			return nil, errors.New("ce scanner n'a pas de vitre compatible")
		}
		es.Source = "Platen"
	default:
		return nil, errors.New("source invalide")
	}
	switch req.Color {
	case "color":
		if !st.Caps.Color {
			return nil, errors.New("le scanner ne numérise pas en couleur")
		}
		es.ColorMode = "RGB24"
	case "gray":
		if !st.Caps.Gray {
			return nil, errors.New("le scanner ne numérise pas en niveaux de gris")
		}
		es.ColorMode = "Grayscale8"
	default:
		return nil, errors.New("mode couleur invalide")
	}
	if !has(intsToStrings(st.Caps.Resolutions), itoa(req.Resolution)) {
		return nil, errors.New("résolution non disponible")
	}
	if caps := m.currentCaps(); caps != nil {
		in := caps.Platen
		if es.Source == "Feeder" {
			in = caps.AdfSimplex
		}
		if in != nil && in.MaxWidth > 0 {
			es.Width = min(es.Width, in.MaxWidth)
		}
		if in != nil && in.MaxHeight > 0 {
			es.Height = min(es.Height, in.MaxHeight)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled || m.client == nil {
		return nil, errScanDisabled
	}
	if m.active != nil {
		if m.active.owner == owner {
			return nil, errScanRunning
		}
		return nil, errScanBusy
	}
	doc := m.docs[owner]
	if doc != nil && (len(doc.pages) >= set.ScanMaxPages || doc.bytes >= maxScanDocBytes) {
		return nil, errScanDocFull
	}
	if m.totalBytesLocked() >= maxScanTotal {
		return nil, errStorageFull
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	job := &ScanJob{ID: randomToken()[:16], State: "scanning", Source: req.Source, owner: owner, cancel: cancel, started: time.Now()}
	m.active = job
	m.statusAt = time.Time{}
	go m.run(ctx, m.client, job, es, set.ScanMaxPages)
	return job.view(), nil
}

func (m *ScanManager) currentCaps() *escl.Capabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.caps
}

func (m *ScanManager) totalBytesLocked() int64 {
	var t int64
	for _, d := range m.docs {
		t += d.bytes
	}
	return t
}

func (j *ScanJob) view() *ScanJob {
	cp := *j
	cp.cancel = nil
	return &cp
}

func (m *ScanManager) run(ctx context.Context, c *escl.Client, job *ScanJob, es escl.Settings, maxPages int) {
	defer job.cancel()
	finish := func(state, msg string) {
		m.mu.Lock()
		job.State, job.Error = state, msg
		m.active = nil
		m.last[job.owner] = job
		m.statusAt = time.Time{}
		m.mu.Unlock()
		m.log.Info("scan finished", "session", job.owner, "state", state, "pages", job.Pages, "source", es.Source, "dpi", es.Resolution)
	}

	var jobURL string
	var err error
	for try := 0; try < 5; try++ {
		jobURL, err = c.CreateJob(ctx, es)
		if !errors.Is(err, escl.ErrBusy) {
			break
		}
		if !sleepCtx(ctx, time.Second) {
			break
		}
	}
	if err != nil {
		m.log.Warn("scan create", "err", err)
		finish("error", m.explainFailure(es.Source, 0, err))
		return
	}

	busy := 0
loop:
	for {
		if ctx.Err() != nil {
			break
		}
		m.mu.Lock()
		doc := m.docs[job.owner]
		full := doc != nil && (len(doc.pages) >= maxPages || doc.bytes >= maxScanDocBytes)
		m.mu.Unlock()
		if full {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c.CancelJob(cctx, jobURL)
			cancel()
			finish("done", "Limite de "+itoa(maxPages)+" pages atteinte : la numérisation a été arrêtée.")
			return
		}
		path := filepath.Join(m.dir, randomToken()+".jpg")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			finish("error", "Erreur d'enregistrement.")
			return
		}
		ct, n, err := c.NextDocument(ctx, jobURL, f, maxScanPageBytes)
		f.Close()
		if err != nil {
			os.Remove(path)
		}
		switch {
		case errors.Is(err, escl.ErrNoMorePages):
			if es.Source == "Feeder" {
				if msg := m.adfError(job.Pages); msg != "" {
					finish("error", msg)
					return
				}
			}
			if job.Pages == 0 {
				finish("error", m.explainFailure(es.Source, 0, err))
			} else {
				finish("done", "")
			}
			return
		case errors.Is(err, escl.ErrBusy):
			busy++
			if busy > 120 {
				finish("error", "Le scanner ne répond plus.")
				return
			}
			if !sleepCtx(ctx, time.Second) {
				break loop
			}
			continue
		case err != nil:
			if ctx.Err() != nil {
				break loop
			}
			m.log.Warn("scan page", "err", err)
			finish("error", m.explainFailure(es.Source, job.Pages, err))
			return
		}
		if ctx.Err() != nil {
			break
		}
		busy = 0
		if ct != "" && !strings.HasPrefix(ct, "image/jpeg") {
			os.Remove(path)
			finish("error", "Le scanner a renvoyé un format inattendu.")
			return
		}
		pg, err := pdfgen.Inspect(path, es.Resolution)
		if err != nil {
			os.Remove(path)
			finish("error", "Image reçue du scanner invalide.")
			return
		}
		if es.Source == "Platen" && job.Pages >= 1 {
			os.Remove(path) // the glass yields a single page: ignore anything else
			continue
		}
		m.mu.Lock()
		d := m.docs[job.owner]
		if d == nil {
			d = &scanDoc{}
			m.docs[job.owner] = d
		}
		if es.Source == "Feeder" && es.Duplex && job.Pages%2 == 1 {
			pg.Rotate = m.backRotate // back side of the sheet
		}
		d.pages = append(d.pages, scanPage{Page: pg, ID: randomToken()[:12], Size: n})
		d.bytes += n
		d.updated = time.Now()
		job.Pages++
		m.mu.Unlock()
		// Keep asking until the scanner answers 404: that is what closes the job,
		// for the glass too.
	}
	// canceled or timed out
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c.CancelJob(cctx, jobURL)
	cancel()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		finish("error", "La numérisation a pris trop de temps.")
	} else {
		finish("canceled", "")
	}
}

// adfError returns a message when the feeder reports an error (jam…) at the end of a job.
func (m *ScanManager) adfError(pages int) string {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ss, err := c.Status(ctx)
	if err != nil {
		return ""
	}
	if t, ok := adfStateFR[ss.AdfState]; ok && t[1] == "error" {
		return t[0] + " après " + itoa(pages) + " page(s). Les pages déjà numérisées sont conservées : corrigez puis relancez pour la suite."
	}
	return ""
}

// explainFailure turns a failure into a French message using the scanner status.
func (m *ScanManager) explainFailure(source string, pages int, err error) string {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		ss, e2 := c.Status(ctx)
		cancel()
		if e2 == nil {
			if t, ok := adfStateFR[ss.AdfState]; ok && source == "Feeder" {
				if ss.AdfState == "ScannerAdfEmpty" && pages == 0 {
					return "Le chargeur ne détecte pas de feuille : posez-les face vers le haut, haut de page en premier, poussez-les jusqu’au déclic, puis relancez."
				}
				if t[1] == "error" {
					return t[0] + " après " + itoa(pages) + " page(s). Corrigez puis relancez."
				}
			}
		}
	}
	if errors.Is(err, escl.ErrBusy) {
		return "Le scanner est occupé. Réessayez dans un instant."
	}
	if source == "Feeder" && pages == 0 {
		return "Aucune page numérisée : le chargeur est-il chargé ?"
	}
	return "La numérisation a échoué."
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Cancel stops the active job if it belongs to owner (or admin).
func (m *ScanManager) Cancel(owner string, admin bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || (!admin && m.active.owner != owner) {
		return errors.New("aucune numérisation à annuler")
	}
	m.active.cancel()
	return nil
}

// ScanView is the per-session scan state.
type ScanView struct {
	Job       *ScanJob   `json:"job"`
	BusyOther bool       `json:"busyOther"`
	Pages     []scanPage `json:"pages"`
}

func (m *ScanManager) View(owner string) ScanView {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := ScanView{Pages: []scanPage{}}
	if m.active != nil {
		if m.active.owner == owner {
			v.Job = m.active.view()
		} else {
			v.BusyOther = true
		}
	}
	if v.Job == nil {
		if j := m.last[owner]; j != nil {
			v.Job = j.view()
		}
	}
	if d := m.docs[owner]; d != nil {
		v.Pages = append(v.Pages, d.pages...)
	}
	return v
}

// pages returns a snapshot of owner's pages.
func (m *ScanManager) pages(owner string) []scanPage {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.docs[owner]; d != nil {
		return append([]scanPage(nil), d.pages...)
	}
	return nil
}

// Page returns one page of owner's document.
func (m *ScanManager) Page(owner, id string) *scanPage {
	for _, p := range m.pages(owner) {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

// RemovePage deletes one page.
func (m *ScanManager) RemovePage(owner, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.docs[owner]
	if d == nil {
		return false
	}
	for i, p := range d.pages {
		if p.ID == id {
			if m.active != nil && m.active.owner == owner {
				return false // keep it simple: no edits while scanning
			}
			os.Remove(p.Path)
			d.bytes -= p.Size
			d.pages = append(d.pages[:i], d.pages[i+1:]...)
			return true
		}
	}
	return false
}

// Clear deletes owner's document (and stops its scan).
func (m *ScanManager) RemoveOwner(owner string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil && m.active.owner == owner {
		m.active.cancel()
	}
	m.removeDocLocked(owner)
	delete(m.last, owner)
}

func (m *ScanManager) removeDocLocked(owner string) {
	if d := m.docs[owner]; d != nil {
		for _, p := range d.pages {
			os.Remove(p.Path)
		}
		delete(m.docs, owner)
	}
}

// Sweep removes expired documents.
func (m *ScanManager) Sweep() {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for owner, d := range m.docs {
		if now.Sub(d.updated) > scanDocTTL && (m.active == nil || m.active.owner != owner) {
			m.removeDocLocked(owner)
		}
	}
	for owner, j := range m.last {
		if now.Sub(j.started) > scanDocTTL {
			delete(m.last, owner)
		}
	}
}

// WritePDF writes owner's document as a PDF.
func (m *ScanManager) WritePDF(owner string, w io.Writer) error {
	ps := m.pages(owner)
	pages := make([]pdfgen.Page, len(ps))
	for i, p := range ps {
		pages[i] = p.Page
	}
	return pdfgen.Write(w, pages)
}

// WriteZIP writes owner's pages as JPEG files in a ZIP (stored, not recompressed).
func (m *ScanManager) WriteZIP(owner, prefix string, w io.Writer) error {
	ps := m.pages(owner)
	if len(ps) == 0 {
		return errors.New("aucune page")
	}
	zw := zip.NewWriter(w)
	for i, p := range ps {
		hw, err := zw.CreateHeader(&zip.FileHeader{Name: prefix + "-p" + pad3(i+1) + ".jpg", Method: zip.Store, Modified: time.Now()})
		if err != nil {
			return err
		}
		if err := pdfgen.CopyJPEG(hw, p.Page); err != nil {
			return err
		}
	}
	return zw.Close()
}

func pad3(i int) string {
	s := itoa(i)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}

// TempPDF writes owner's document into a temporary file (for photocopy).
func (m *ScanManager) TempPDF(owner string) (string, int, error) {
	ps := m.pages(owner)
	if len(ps) == 0 {
		return "", 0, errors.New("aucune page numérisée")
	}
	path := filepath.Join(m.dir, randomToken()+".pdf")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	err = m.WritePDF(owner, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", 0, err
	}
	return path, len(ps), nil
}

// Close removes the spool directory.
func (m *ScanManager) Close() { os.RemoveAll(m.dir) }
