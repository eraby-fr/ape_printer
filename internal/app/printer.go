package app

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eraby-fr/ape_printer/internal/ipp"
)

// Ink is one ink tank for display.
type Ink struct {
	Name  string `json:"name"`
	Color string `json:"color"`
	Level int    `json:"level"` // 0-100, -1 unknown
	Low   bool   `json:"low"`
}

// Caps are the printer capabilities relevant to the UI.
type Caps struct {
	PDF         bool   `json:"pdf"`       // PDF printable (natively or converted)
	Native      bool   `json:"native"`    // printer accepts application/pdf
	Raster      bool   `json:"raster"`    // converted to image/pwg-raster by the service
	SheetBack   string `json:"sheetBack"` // pwg-raster-document-sheet-back
	Gzip        bool   `json:"gzip"`      // printer accepts gzip-compressed documents
	Duplex      bool   `json:"duplex"`
	Color       bool   `json:"color"`
	Quality     []int  `json:"quality"`   // print-quality values the printer accepts
	EcoRaster   bool   `json:"ecoRaster"` // "Éco" (3) emulated by lightening the raster
	Orientation bool   `json:"orientation"`
	PageRanges  bool   `json:"pageRanges"`
}

// PrinterInfo is the detailed description shown on the admin page.
type PrinterInfo struct {
	URI      string   `json:"uri"`
	Model    string   `json:"model"`
	Firmware string   `json:"firmware"`
	Formats  []string `json:"formats"`
	Sides    []string `json:"sides"`
	Colors   []string `json:"colors"`
	Media    []string `json:"media"`
	Caps     Caps     `json:"caps"`
}

// Status is the printer status for display.
type Status struct {
	Configured bool     `json:"configured"`
	Level      string   `json:"level"` // ok | busy | warn | error | offline | unconfigured
	Label      string   `json:"label"`
	Details    []string `json:"details"`
	Model      string   `json:"model"`
	Inks       []Ink    `json:"inks"`
	Caps       Caps     `json:"caps"`
	Queued     int      `json:"queued"`
	Updated    int64    `json:"updated"`
}

// Job is a print job submitted through this service.
type Job struct {
	ID        string
	IPPID     int32
	Name      string
	Owner     string // session ID
	Total     int    // expected impressions
	Completed int
	State     string // queued | sending | pending | processing | stopped | completed | canceled | aborted | unknown
	Sent      int    // percentage of the document sent to the printer
	Error     string // why the job was aborted by the service, if it was
	Created   time.Time

	cancel context.CancelFunc // stops the send while the job is queued or sending
}

func terminal(state string) bool {
	return state == "completed" || state == "canceled" || state == "aborted"
}

// PrinterManager owns the IPP client, a cached status, and the job history.
type PrinterManager struct {
	policy    ipp.AddressPolicy
	log       *slog.Logger
	mutool    string // "" = no PDF rendering available
	spool     string
	sheetBack string        // override of pwg-raster-document-sheet-back (APE_SHEET_BACK)
	noGzip    atomic.Bool   // set if the printer rejected a gzip-compressed job
	idle      time.Duration // send inactivity timeout (0 = sendIdleTimeout); tests only
	busyRetry time.Duration // delay between sends to a busy printer (0 = busyRetry); tests only

	senderOnce sync.Once
	sendQ      chan *sendTask

	mu       sync.Mutex
	client   *ipp.Client
	status   Status
	statusAt time.Time
	jobs     []*Job // most recent last, bounded
	refresh  sync.Mutex
}

func NewPrinterManager(policy ipp.AddressPolicy, log *slog.Logger, mutool, spool, sheetBack string) *PrinterManager {
	return &PrinterManager{policy: policy, log: log, mutool: mutool, spool: spool, sheetBack: sheetBack}
}

// SetURI (re)configures the printer. An empty URI unconfigures it.
func (p *PrinterManager) SetURI(uri string) error {
	var c *ipp.Client
	if uri != "" {
		var err error
		c, err = ipp.NewClient(uri, p.policy)
		if err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.client = c
	p.statusAt = time.Time{}
	p.mu.Unlock()
	return nil
}

func (p *PrinterManager) getClient() *ipp.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.client
}

var statusAttrs = []string{
	"printer-state", "printer-state-reasons", "printer-make-and-model", "printer-firmware-string-version",
	"marker-names", "marker-colors", "marker-levels", "marker-types", "marker-low-levels",
	"document-format-supported", "sides-supported", "print-color-mode-supported",
	"print-quality-supported", "orientation-requested-supported", "page-ranges-supported",
	"media-supported", "queued-job-count", "printer-is-accepting-jobs",
	"pwg-raster-document-sheet-back", "pwg-raster-document-resolution-supported", "compression-supported",
}

// Status returns the cached status, refreshing it when older than maxAge.
func (p *PrinterManager) Status(ctx context.Context, inkAlert int, maxAge time.Duration) Status {
	p.mu.Lock()
	fresh := time.Since(p.statusAt) < maxAge
	st := p.status
	p.mu.Unlock()
	if fresh {
		return st
	}
	if !p.refresh.TryLock() {
		return st // another request is refreshing
	}
	defer p.refresh.Unlock()
	st = p.fetchStatus(ctx, inkAlert)
	p.refreshJobs(ctx)
	p.mu.Lock()
	p.status, p.statusAt = st, time.Now()
	p.mu.Unlock()
	return st
}

func (p *PrinterManager) fetchStatus(ctx context.Context, inkAlert int) Status {
	c := p.getClient()
	if c == nil {
		return Status{Level: "unconfigured", Label: "Non configurée", Details: []string{"Un administrateur doit lier l'imprimante."}, Inks: []Ink{}, Updated: time.Now().Unix()}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	attrs, err := c.PrinterAttributes(ctx, statusAttrs...)
	if err != nil {
		p.log.Warn("printer status", "err", err)
		return Status{Configured: true, Level: "offline", Label: "Hors ligne", Details: []string{"L'imprimante ne répond pas. Est-elle allumée ?"}, Inks: []Ink{}, Updated: time.Now().Unix()}
	}
	st := Status{Configured: true, Model: attrs["printer-make-and-model"].String(), Updated: time.Now().Unix()}
	st.Caps = p.capsOf(attrs)
	st.Inks = inksOf(attrs, inkAlert)
	if q, ok := attrs["queued-job-count"].Int(); ok {
		st.Queued = int(q)
	}
	state, _ := attrs["printer-state"].Int()
	level := "ok"
	switch state {
	case 4:
		level, st.Label = "busy", "Impression en cours"
	case 5:
		level, st.Label = "error", "Arrêtée"
	default:
		st.Label = "Prête"
	}
	st.Details = []string{}
	for _, r := range attrs["printer-state-reasons"].Strings() {
		msg, sev := translateReason(r)
		if msg == "" {
			continue
		}
		st.Details = append(st.Details, msg)
		if sev == "error" {
			level = "error"
			if st.Label == "Prête" || st.Label == "Impression en cours" || st.Label == "Arrêtée" {
				st.Label = msg
			}
		} else if sev == "warning" && level == "ok" {
			level = "warn"
		}
	}
	for _, ink := range st.Inks {
		if ink.Low && level == "ok" {
			level = "warn"
		}
	}
	if !st.Caps.PDF {
		st.Details = append(st.Details, "L'imprimante n'accepte ni le PDF ni le PWG-raster.")
		if level == "ok" {
			level = "warn"
		}
	}
	st.Level = level
	return st
}

var reasonFR = map[string]string{
	"media-empty":                      "Plus de papier",
	"media-needed":                     "Ajoutez du papier",
	"media-jam":                        "Bourrage papier",
	"media-low":                        "Papier bientôt épuisé",
	"cover-open":                       "Capot ouvert",
	"door-open":                        "Trappe ouverte",
	"input-tray-missing":               "Bac papier absent",
	"output-tray-missing":              "Bac de sortie absent",
	"output-area-full":                 "Bac de sortie plein",
	"marker-supply-low":                "Niveau d'encre faible",
	"marker-supply-empty":              "Réservoir d'encre vide",
	"marker-waste-almost-full":         "Boîtier de maintenance presque plein",
	"marker-waste-full":                "Boîtier de maintenance plein",
	"toner-low":                        "Niveau d'encre faible",
	"toner-empty":                      "Réservoir d'encre vide",
	"offline":                          "Imprimante hors ligne",
	"paused":                           "Imprimante en pause",
	"shutdown":                         "Imprimante en cours d'arrêt",
	"connecting-to-device":             "Connexion en cours",
	"timed-out":                        "Délai dépassé",
	"stopping":                         "Arrêt en cours",
	"spool-area-full":                  "Mémoire de l'imprimante pleine",
	"interpreter-resource-unavailable": "Ressource indisponible",
	"other":                            "Erreur de l'imprimante",
}

// translateReason maps an IPP printer-state-reason to French + severity.
func translateReason(r string) (string, string) {
	if r == "none" || r == "" {
		return "", ""
	}
	sev := "report"
	base := r
	for _, s := range []string{"-error", "-warning", "-report"} {
		if strings.HasSuffix(r, s) {
			sev = s[1:]
			base = strings.TrimSuffix(r, s)
			break
		}
	}
	if sev == "report" && (base == "media-jam" || base == "media-empty" || base == "cover-open" || base == "door-open") {
		sev = "error"
	}
	msg, ok := reasonFR[base]
	if !ok {
		if sev == "report" {
			return "", ""
		}
		msg = "Problème signalé par l'imprimante (" + base + ")"
	}
	return msg, sev
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (p *PrinterManager) capsOf(a map[string]ipp.Attribute) Caps {
	formats := a["document-format-supported"].Strings()
	c := Caps{
		Native:      has(formats, "application/pdf"),
		Duplex:      has(a["sides-supported"].Strings(), "two-sided-long-edge"),
		Color:       has(a["print-color-mode-supported"].Strings(), "color"),
		Orientation: len(a["orientation-requested-supported"].Ints()) > 1,
		Quality:     []int{},
	}
	for _, v := range a["page-ranges-supported"].Values {
		if b, ok := v.(bool); ok {
			c.PageRanges = b
		}
	}
	for _, q := range a["print-quality-supported"].Ints() {
		if q >= 3 && q <= 5 {
			c.Quality = append(c.Quality, int(q))
		}
	}
	sort.Ints(c.Quality)
	if !c.Native && has(formats, "image/pwg-raster") && p.mutool != "" {
		// The service renders the PDF itself: page selection is ours, landscape
		// pages are rotated automatically.
		c.Raster, c.PageRanges, c.Orientation = true, true, false
		c.SheetBack = a["pwg-raster-document-sheet-back"].String()
		// No draft mode (the ET-3956 offers only 4 and 5): the service saves ink
		// itself by printing lighter.
		c.EcoRaster = !has(intsToStrings(c.Quality), "3")
		if p.sheetBack != "" {
			c.SheetBack = p.sheetBack
		}
	}
	c.PDF = c.Native || c.Raster
	c.Gzip = has(a["compression-supported"].Strings(), "gzip") && !p.noGzip.Load()
	return c
}

func inksOf(a map[string]ipp.Attribute, alert int) []Ink {
	names := a["marker-names"].Strings()
	colors := a["marker-colors"].Strings()
	levels := a["marker-levels"].Ints()
	types := a["marker-types"].Strings()
	order := map[string]int{"#000000": 0, "#00FFFF": 1, "#FF00FF": 2, "#FFFF00": 3}
	label := map[string]Ink{
		"#000000": {Name: "Noir", Color: "black"},
		"#00FFFF": {Name: "Cyan", Color: "cyan"},
		"#FF00FF": {Name: "Magenta", Color: "magenta"},
		"#FFFF00": {Name: "Jaune", Color: "yellow"},
	}
	out := []Ink{}
	for i, n := range names {
		if i < len(types) && strings.Contains(types[i], "waste") {
			continue
		}
		col := ""
		if i < len(colors) {
			col = strings.ToUpper(colors[i])
		}
		ink, ok := label[col]
		if !ok {
			// Epson reports brand colours (#00AEEF, #ED008C, #FFF200): use the name.
			ink, ok = label[colorByName(n)]
		}
		if !ok {
			ink = Ink{Name: n, Color: "other"}
		}
		ink.Level = -1
		if i < len(levels) && levels[i] >= 0 && levels[i] <= 100 {
			ink.Level = int(levels[i])
			ink.Low = ink.Level < alert
		}
		out = append(out, ink)
	}
	sort.SliceStable(out, func(i, j int) bool {
		oi, ok1 := order[colorKey(out[i].Color)]
		oj, ok2 := order[colorKey(out[j].Color)]
		if !ok1 {
			oi = 9
		}
		if !ok2 {
			oj = 9
		}
		return oi < oj
	})
	return out
}

// colorByName maps an ink name ("Black", "Cyan ink", "Jaune"...) to its pure colour key.
func colorByName(n string) string {
	n = strings.ToLower(n)
	switch {
	case strings.Contains(n, "black"), strings.Contains(n, "noir"):
		return "#000000"
	case strings.Contains(n, "cyan"):
		return "#00FFFF"
	case strings.Contains(n, "magenta"):
		return "#FF00FF"
	case strings.Contains(n, "yellow"), strings.Contains(n, "jaune"):
		return "#FFFF00"
	}
	return ""
}

func colorKey(c string) string {
	switch c {
	case "black":
		return "#000000"
	case "cyan":
		return "#00FFFF"
	case "magenta":
		return "#FF00FF"
	case "yellow":
		return "#FFFF00"
	}
	return ""
}

// Probe queries a printer (not necessarily the configured one) for the admin page.
func (p *PrinterManager) Probe(ctx context.Context, uri string) (*PrinterInfo, error) {
	c, err := ipp.NewClient(uri, p.policy)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	a, err := c.PrinterAttributes(ctx, statusAttrs...)
	if err != nil {
		return nil, err
	}
	return &PrinterInfo{
		URI:      c.URI(),
		Model:    a["printer-make-and-model"].String(),
		Firmware: a["printer-firmware-string-version"].String(),
		Formats:  a["document-format-supported"].Strings(),
		Sides:    a["sides-supported"].Strings(),
		Colors:   a["print-color-mode-supported"].Strings(),
		Media:    a["media-supported"].Strings(),
		Caps:     p.capsOf(a),
	}, nil
}

// errNotConfigured is returned when printing without a configured printer.
var errNotConfigured = errors.New("aucune imprimante configurée")

// Jobs returns a copy of the most recent jobs, newest first.
func (p *PrinterManager) Jobs(n int) []Job {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []Job{}
	for i := len(p.jobs) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, *p.jobs[i])
	}
	return out
}

func (p *PrinterManager) refreshJobs(ctx context.Context) {
	c := p.getClient()
	if c == nil {
		return
	}
	p.mu.Lock()
	var pending []*Job
	for _, j := range p.jobs {
		if !terminal(j.State) && !inFlight(j.State) {
			pending = append(pending, j)
		}
	}
	p.mu.Unlock()
	for _, j := range pending {
		ctx2, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, err := c.JobAttributes(ctx2, j.IPPID)
		cancel()
		var se ipp.StatusError
		if errors.As(err, &se) && se.Code == ipp.StatusClientNotFound {
			p.mu.Lock()
			if j.State == "processing" {
				j.State = "completed"
			} else {
				j.State = "unknown"
			}
			p.mu.Unlock()
			continue
		}
		if err != nil {
			continue
		}
		st, _ := a["job-state"].Int()
		done, _ := a["job-impressions-completed"].Int()
		p.mu.Lock()
		j.State = map[int32]string{3: "pending", 4: "pending", 5: "processing", 6: "stopped", 7: "canceled", 8: "aborted", 9: "completed"}[st]
		if j.State == "" {
			j.State = "unknown"
		}
		j.Completed = int(done)
		p.mu.Unlock()
	}
}

// inFlight reports whether a job is still in the service: waiting for the
// printer or being sent to it.
func inFlight(state string) bool { return state == "queued" || state == "sending" }

// finished reports whether a job is over and may be removed from the history.
func finished(state string) bool { return terminal(state) || state == "unknown" }

// RemoveJobs drops finished jobs from the history: the job id, or all of them
// when id is "". It returns how many were removed.
func (p *PrinterManager) RemoveJobs(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.jobs[:0]
	n := 0
	for _, j := range p.jobs {
		if finished(j.State) && (id == "" || j.ID == id) {
			n++
			continue
		}
		kept = append(kept, j)
	}
	clear(p.jobs[len(kept):])
	p.jobs = kept
	return n
}

// Cancel cancels a job. Non-admins may only cancel their own jobs.
func (p *PrinterManager) Cancel(ctx context.Context, jobID, owner string, admin bool, user string) error {
	c := p.getClient()
	if c == nil {
		return errNotConfigured
	}
	p.mu.Lock()
	var j *Job
	for _, x := range p.jobs {
		if x.ID == jobID {
			j = x
		}
	}
	if j == nil || (!admin && j.Owner != owner) {
		p.mu.Unlock()
		return errors.New("travail introuvable")
	}
	if terminal(j.State) {
		p.mu.Unlock()
		return errors.New("travail déjà terminé")
	}
	if inFlight(j.State) {
		// Closing the connection makes the printer drop what it received.
		j.State = "canceled"
		p.mu.Unlock()
		j.cancel()
		return nil
	}
	ippID := j.IPPID
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.CancelJob(ctx, user, ippID); err != nil {
		return err
	}
	p.mu.Lock()
	j.State = "canceled"
	p.statusAt = time.Time{}
	p.mu.Unlock()
	return nil
}
