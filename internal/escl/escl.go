// Package escl implements a minimal eSCL ("AirScan") client: capabilities,
// status, scan jobs and page retrieval.
package escl

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/eraby-fr/ape_printer/internal/netguard"
)

// ErrNoMorePages is returned by NextDocument when the job has no more pages.
var ErrNoMorePages = errors.New("escl: no more pages")

// ErrBusy is returned by NextDocument when the scanner is not ready yet (HTTP 503).
var ErrBusy = errors.New("escl: busy")

// NormalizeURL turns "192.168.1.42" or "https://host/eSCL" into a canonical base URL
// without trailing slash.
func NormalizeURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("adresse vide")
	}
	if len(s) > 255 {
		return "", errors.New("adresse trop longue")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s // eSCL is usually served over TLS (Epson: HTTPS only)
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("adresse du scanner invalide")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("schéma non autorisé (http, https)")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/eSCL"
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// FromPrinterURI derives the default eSCL URL from an IPP printer URI.
func FromPrinterURI(printer string) string {
	u, err := url.Parse(printer)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return "https://" + hostOnly(u.Hostname()) + "/eSCL"
}

func hostOnly(h string) string {
	if strings.Contains(h, ":") { // IPv6
		return "[" + h + "]"
	}
	return h
}

// Client talks eSCL to one scanner.
type Client struct {
	base string
	hc   *http.Client
}

// NewClient builds a client for base (normalized with NormalizeURL).
func NewClient(base string, p netguard.Policy) (*Client, error) {
	norm, err := NormalizeURL(base)
	if err != nil {
		return nil, err
	}
	// NextDocument may only answer once the page is physically scanned.
	return &Client{base: norm, hc: netguard.NewClient(p, 3*time.Minute)}, nil
}

// Base returns the normalized base URL.
func (c *Client) Base() string { return c.base }

const maxXML = 1 << 20

func (c *Client) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if errors.Is(err, netguard.ErrForbidden) {
			return netguard.ErrForbidden
		}
		return fmt.Errorf("scanner injoignable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("scanner: HTTP %d", resp.StatusCode)
	}
	return xml.NewDecoder(io.LimitReader(resp.Body, maxXML)).Decode(v)
}

// ---------- capabilities ----------

type resolution struct {
	X int `xml:"XResolution"`
	Y int `xml:"YResolution"`
}

// InputCaps describes one input source (platen, ADF simplex, ADF duplex).
type InputCaps struct {
	MaxWidth    int          `xml:"MaxWidth"`
	MaxHeight   int          `xml:"MaxHeight"`
	ColorModes  []string     `xml:"SettingProfiles>SettingProfile>ColorModes>ColorMode"`
	Formats     []string     `xml:"SettingProfiles>SettingProfile>DocumentFormats>DocumentFormat"`
	FormatsExt  []string     `xml:"SettingProfiles>SettingProfile>DocumentFormats>DocumentFormatExt"`
	Resolutions []resolution `xml:"SettingProfiles>SettingProfile>SupportedResolutions>DiscreteResolutions>DiscreteResolution"`
}

// Capabilities is the parsed ScannerCapabilities document.
type Capabilities struct {
	MakeAndModel   string     `xml:"MakeAndModel"`
	Version        string     `xml:"Version"`
	Platen         *InputCaps `xml:"Platen>PlatenInputCaps"`
	AdfSimplex     *InputCaps `xml:"Adf>AdfSimplexInputCaps"`
	AdfDuplex      *InputCaps `xml:"Adf>AdfDuplexInputCaps"`
	FeederCapacity int        `xml:"Adf>FeederCapacity"`
	AdfOptions     []string   `xml:"Adf>AdfOptions>AdfOption"`
}

// Capabilities fetches ScannerCapabilities.
func (c *Client) Capabilities(ctx context.Context) (*Capabilities, error) {
	var caps Capabilities
	if err := c.get(ctx, "/ScannerCapabilities", &caps); err != nil {
		return nil, err
	}
	return &caps, nil
}

// Resolutions returns the distinct square resolutions of an input.
func (ic *InputCaps) ResolutionList() []int {
	if ic == nil {
		return nil
	}
	seen := map[int]bool{}
	var out []int
	for _, r := range ic.Resolutions {
		if r.X == r.Y && r.X > 0 && !seen[r.X] {
			seen[r.X] = true
			out = append(out, r.X)
		}
	}
	return out
}

// SupportsJPEG reports whether the input can produce JPEG.
func (ic *InputCaps) SupportsJPEG() bool {
	if ic == nil {
		return false
	}
	for _, f := range append(append([]string{}, ic.Formats...), ic.FormatsExt...) {
		if f == "image/jpeg" {
			return true
		}
	}
	return false
}

// ---------- status ----------

// Status is the parsed ScannerStatus document.
type Status struct {
	State    string `xml:"State"`    // Idle | Processing | Testing | Stopped | Down
	AdfState string `xml:"AdfState"` // ScannerAdfLoaded | ScannerAdfEmpty | ScannerAdfJam | ...
}

// Status fetches ScannerStatus.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var st Status
	if err := c.get(ctx, "/ScannerStatus", &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// ---------- jobs ----------

// Settings are the parameters of a scan job.
type Settings struct {
	Source     string // Platen | Feeder
	Duplex     bool
	ColorMode  string // RGB24 | Grayscale8
	Resolution int
	Width      int // in 1/300 inch
	Height     int // in 1/300 inch
}

// A4 dimensions in 1/300 inch.
const (
	A4Width  = 2480
	A4Height = 3508
)

func (s Settings) xml() []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScanSettings xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03" xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm">
  <pwg:Version>2.0</pwg:Version>
  <pwg:ScanRegions><pwg:ScanRegion>
    <pwg:ContentRegionUnits>escl:ThreeHundredthsOfInches</pwg:ContentRegionUnits>
    <pwg:XOffset>0</pwg:XOffset><pwg:YOffset>0</pwg:YOffset>
    <pwg:Width>` + strconv.Itoa(s.Width) + `</pwg:Width><pwg:Height>` + strconv.Itoa(s.Height) + `</pwg:Height>
  </pwg:ScanRegion></pwg:ScanRegions>
  <pwg:InputSource>` + s.Source + `</pwg:InputSource>
`)
	if s.Source == "Feeder" {
		b.WriteString("  <scan:Duplex>" + strconv.FormatBool(s.Duplex) + "</scan:Duplex>\n")
	}
	b.WriteString(`  <scan:ColorMode>` + s.ColorMode + `</scan:ColorMode>
  <scan:XResolution>` + strconv.Itoa(s.Resolution) + `</scan:XResolution>
  <scan:YResolution>` + strconv.Itoa(s.Resolution) + `</scan:YResolution>
  <pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat>
  <scan:DocumentFormatExt>image/jpeg</scan:DocumentFormatExt>
</scan:ScanSettings>
`)
	return b.Bytes()
}

// CreateJob starts a scan job and returns its absolute job URL.
func (c *Client) CreateJob(ctx context.Context, s Settings) (string, error) {
	if s.Source != "Platen" && s.Source != "Feeder" {
		return "", errors.New("source invalide")
	}
	if s.ColorMode != "RGB24" && s.ColorMode != "Grayscale8" {
		return "", errors.New("mode couleur invalide")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/ScanJobs", bytes.NewReader(s.xml()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("scanner injoignable: %w", err)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxXML))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
	case http.StatusServiceUnavailable, http.StatusConflict:
		return "", ErrBusy
	default:
		return "", fmt.Errorf("scanner: création du travail refusée (HTTP %d)", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("scanner: pas d'adresse de travail")
	}
	return c.resolveJob(loc)
}

// resolveJob keeps only the path of the Location header and always targets the
// configured scanner origin: a scanner cannot redirect us to another host.
func (c *Client) resolveJob(loc string) (string, error) {
	base, _ := url.Parse(c.base)
	u, err := base.Parse(loc)
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return "", errors.New("scanner: adresse de travail invalide")
	}
	out := url.URL{Scheme: base.Scheme, Host: base.Host, Path: strings.TrimRight(u.Path, "/")}
	return out.String(), nil
}

// NextDocument streams the next page of a job into w, up to max bytes.
// Returns the content type and number of bytes written.
func (c *Client) NextDocument(ctx context.Context, job string, w io.Writer, max int64) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, job+"/NextDocument", nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("scanner injoignable: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return "", 0, ErrNoMorePages
	case http.StatusServiceUnavailable:
		return "", 0, ErrBusy
	default:
		return "", 0, fmt.Errorf("scanner: HTTP %d", resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, max+1))
	if err != nil {
		return "", n, fmt.Errorf("scanner: transfert interrompu: %w", err)
	}
	if n > max {
		return "", n, errors.New("page numérisée trop volumineuse")
	}
	return resp.Header.Get("Content-Type"), n, nil
}

// CancelJob deletes a job (best effort).
func (c *Client) CancelJob(ctx context.Context, job string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, job, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
