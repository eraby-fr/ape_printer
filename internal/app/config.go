package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Env is the process configuration, read once from the environment.
type Env struct {
	Listen         string
	UserPassword   string
	AdminPassword  string
	DataDir        string
	SpoolDir       string
	Mutool         string // path to MuPDF's mutool (PDF → PWG Raster), "" if absent
	SheetBack      string // override of pwg-raster-document-sheet-back
	ScanBackRotate int    // rotation applied to feeder back sides (APE_SCAN_BACK_ROTATE, default 180)
	TrustedProxies []netip.Prefix
	InsecureCookie bool // dev only: plain-HTTP cookie without __Host- prefix
	AllowLoopback  bool // dev only: printer on loopback
	InitialPrinter string
	MaxFileBytes   int64
	SessionTTL     time.Duration
	SessionIdle    time.Duration
}

func lookMutool() string {
	if p := os.Getenv("APE_MUTOOL"); p != "" {
		return p
	}
	if p, err := exec.LookPath("mutool"); err == nil {
		return p
	}
	return ""
}

func getenv(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

// LoadEnv reads and validates the environment.
func LoadEnv() (*Env, error) {
	e := &Env{
		Listen:         getenv("APE_LISTEN", ":8080"),
		UserPassword:   os.Getenv("APE_USER_PASSWORD"),
		AdminPassword:  os.Getenv("APE_ADMIN_PASSWORD"),
		DataDir:        getenv("APE_DATA_DIR", "/data"),
		SpoolDir:       getenv("APE_SPOOL_DIR", os.TempDir()),
		Mutool:         lookMutool(),
		SheetBack:      os.Getenv("APE_SHEET_BACK"),
		ScanBackRotate: 180,
		InsecureCookie: os.Getenv("APE_DEV_INSECURE_COOKIE") == "1",
		AllowLoopback:  os.Getenv("APE_DEV_ALLOW_LOOPBACK") == "1",
		InitialPrinter: os.Getenv("APE_PRINTER_URI"),
		SessionTTL:     12 * time.Hour,
		SessionIdle:    2 * time.Hour,
		MaxFileBytes:   20 << 20,
	}
	if len([]rune(e.UserPassword)) < 8 {
		return nil, errors.New("APE_USER_PASSWORD doit faire au moins 8 caractères")
	}
	if len([]rune(e.AdminPassword)) < 12 {
		return nil, errors.New("APE_ADMIN_PASSWORD doit faire au moins 12 caractères")
	}
	switch os.Getenv("APE_SCAN_BACK_ROTATE") {
	case "", "180":
	case "0":
		e.ScanBackRotate = 0
	default:
		return nil, errors.New("APE_SCAN_BACK_ROTATE : 0 ou 180")
	}
	if !oneOf(e.SheetBack, "", "normal", "flipped", "rotated", "manual-tumble") {
		return nil, errors.New("APE_SHEET_BACK : normal, flipped, rotated ou manual-tumble")
	}
	if e.UserPassword == e.AdminPassword {
		return nil, errors.New("APE_USER_PASSWORD et APE_ADMIN_PASSWORD doivent être différents")
	}
	for _, s := range strings.FieldsFunc(os.Getenv("APE_TRUSTED_PROXIES"), func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, err2 := netip.ParseAddr(s)
			if err2 != nil {
				return nil, fmt.Errorf("APE_TRUSTED_PROXIES: %q invalide", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		e.TrustedProxies = append(e.TrustedProxies, p.Masked())
	}
	if v := os.Getenv("APE_MAX_FILE_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			return nil, errors.New("APE_MAX_FILE_MB doit être entre 1 et 200")
		}
		e.MaxFileBytes = int64(n) << 20
	}
	return e, nil
}

// Settings are the admin-editable, persisted settings.
type Settings struct {
	PrinterURI     string `json:"printerUri"`
	DefaultColor   string `json:"defaultColor"`   // color | monochrome
	DefaultSides   string `json:"defaultSides"`   // one-sided | two-sided-long-edge | two-sided-short-edge
	DefaultQuality int    `json:"defaultQuality"` // 3 | 4 | 5
	MaxPages       int    `json:"maxPages"`       // per batch (impressions)
	MaxCopies      int    `json:"maxCopies"`
	InkAlert       int    `json:"inkAlert"` // percent
	ScanEnabled    bool   `json:"scanEnabled"`
	ScannerURL     string `json:"scannerUrl"` // "" = derived from the printer address
	ScanMaxPages   int    `json:"scanMaxPages"`
	ScanMaxDPI     int    `json:"scanMaxDpi"`
}

func defaultSettings() Settings {
	return Settings{
		DefaultColor:   "monochrome",
		DefaultSides:   "two-sided-long-edge",
		DefaultQuality: 4,
		MaxPages:       100,
		MaxCopies:      20,
		InkAlert:       20,
		ScanEnabled:    true,
		ScanMaxPages:   50,
		ScanMaxDPI:     600,
	}
}

// Validate checks bounds and enumerations.
func (s Settings) Validate() error {
	if !oneOf(s.DefaultColor, "color", "monochrome") {
		return errors.New("couleur par défaut invalide")
	}
	if !oneOf(s.DefaultSides, "one-sided", "two-sided-long-edge", "two-sided-short-edge") {
		return errors.New("recto-verso par défaut invalide")
	}
	if s.DefaultQuality < 3 || s.DefaultQuality > 5 {
		return errors.New("qualité par défaut invalide")
	}
	if s.MaxPages < 1 || s.MaxPages > 1000 {
		return errors.New("pages max : entre 1 et 1000")
	}
	if s.MaxCopies < 1 || s.MaxCopies > 99 {
		return errors.New("copies max : entre 1 et 99")
	}
	if s.InkAlert < 0 || s.InkAlert > 100 {
		return errors.New("seuil d'alerte encre : entre 0 et 100")
	}
	if s.ScanMaxPages < 1 || s.ScanMaxPages > 200 {
		return errors.New("pages max par numérisation : entre 1 et 200")
	}
	if s.ScanMaxDPI != 150 && s.ScanMaxDPI != 300 && s.ScanMaxDPI != 600 && s.ScanMaxDPI != 1200 {
		return errors.New("résolution max : 150, 300, 600 ou 1200")
	}
	return nil
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// SettingsStore persists settings as JSON with atomic writes.
type SettingsStore struct {
	mu   sync.RWMutex
	path string
	s    Settings
}

func NewSettingsStore(dir, initialPrinter string) (*SettingsStore, error) {
	st := &SettingsStore{path: filepath.Join(dir, "config.json"), s: defaultSettings()}
	b, err := os.ReadFile(st.path)
	switch {
	case err == nil:
		s := defaultSettings()
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, fmt.Errorf("config.json illisible: %w", err)
		}
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("config.json: %w", err)
		}
		st.s = s
	case errors.Is(err, os.ErrNotExist):
		st.s.PrinterURI = initialPrinter
	default:
		return nil, err
	}
	return st, nil
}

func (st *SettingsStore) Get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s
}

func (st *SettingsStore) Set(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	st.mu.Lock()
	defer st.mu.Unlock()
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, st.path); err != nil {
		return err
	}
	st.s = s
	return nil
}
