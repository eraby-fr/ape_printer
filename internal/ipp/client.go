package ipp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/eraby-fr/ape_printer/internal/netguard"
)

// ErrForbiddenAddress is returned when the printer address resolves to an
// address that is not allowed (public internet, loopback…): SSRF protection.
var ErrForbiddenAddress = netguard.ErrForbidden

// AddressPolicy decides which IP addresses the client may connect to.
type AddressPolicy = netguard.Policy

// NormalizeURI turns "192.168.1.42", "printer.lan:631" or "ipp://host/ipp/print"
// into a canonical ipp(s):// URI.
func NormalizeURI(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("adresse vide")
	}
	if len(s) > 255 {
		return "", errors.New("adresse trop longue")
	}
	if !strings.Contains(s, "://") {
		s = "ipp://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("adresse invalide")
	}
	switch u.Scheme {
	case "ipp", "ipps", "http", "https":
	default:
		return "", errors.New("schéma non autorisé (ipp, ipps, http, https)")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return "", errors.New("adresse invalide")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/ipp/print"
	}
	if u.Port() == "" && (u.Scheme == "ipp" || u.Scheme == "ipps") {
		u.Host = net.JoinHostPort(u.Hostname(), "631")
	}
	return u.String(), nil
}

// Client talks IPP to a single printer.
type Client struct {
	uri     string                 // ipp://...
	httpURL atomic.Pointer[string] // http://... (switched to https:// on HTTP 426)
	hc      *http.Client           // short requests
	hcDoc   *http.Client           // document uploads: the reply may come long after the last byte
	reqID   atomic.Uint32
}

// NewClient builds a client for the given (normalized) URI.
func NewClient(uri string, policy AddressPolicy) (*Client, error) {
	norm, err := NormalizeURI(uri)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(norm)
	hu := *u
	switch u.Scheme {
	case "ipp":
		hu.Scheme = "http"
	case "ipps":
		hu.Scheme = "https"
	}
	c := &Client{uri: norm, hc: netguard.NewClient(policy, 60*time.Second), hcDoc: netguard.NewClient(policy, 10*time.Minute)}
	s := hu.String()
	c.httpURL.Store(&s)
	return c, nil
}

// URI returns the normalized printer URI.
func (c *Client) URI() string { return c.uri }

const maxResponse = 1 << 20

// Do sends a request (optionally followed by document data) and decodes the response.
// Printers that require TLS (Epson EcoTank) answer plain-HTTP requests with
// "426 Upgrade Required": the client then switches to HTTPS for good and retries
// (only requests without document data can be replayed).
func (c *Client) Do(ctx context.Context, req *Message, data io.Reader) (*Message, error) {
	m, err := c.do(ctx, req, data)
	if errors.Is(err, errUpgradeRequired) {
		u, _ := url.Parse(*c.httpURL.Load())
		u.Scheme = "https"
		s := u.String()
		c.httpURL.Store(&s)
		if data != nil {
			return nil, errors.New("imprimante : chiffrement TLS requis, réessayez")
		}
		return c.do(ctx, req, nil)
	}
	return m, err
}

var errUpgradeRequired = errors.New("ipp: TLS upgrade required")

// Sized is document data whose remaining length is known (sent with a
// Content-Length rather than chunked, which some printers handle poorly).
type Sized interface {
	io.Reader
	Size() int64
}

func (c *Client) do(ctx context.Context, req *Message, data io.Reader) (*Message, error) {
	var hdr bytes.Buffer
	if err := req.Encode(&hdr); err != nil {
		return nil, err
	}
	body := io.Reader(&hdr)
	if data != nil {
		body = io.MultiReader(&hdr, data)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, *c.httpURL.Load(), body)
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/ipp")
	// A known length avoids chunked uploads, which some printers handle poorly.
	switch d := data.(type) {
	case nil:
		hreq.ContentLength = int64(hdr.Len())
	case *os.File:
		if st, err := d.Stat(); err == nil {
			hreq.ContentLength = int64(hdr.Len()) + st.Size()
		}
	case *bytes.Reader:
		hreq.ContentLength = int64(hdr.Len()) + int64(d.Len())
	case Sized:
		hreq.ContentLength = int64(hdr.Len()) + d.Size()
	}
	hc := c.hc
	if data != nil {
		hc = c.hcDoc
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		if errors.Is(err, ErrForbiddenAddress) {
			return nil, ErrForbiddenAddress
		}
		return nil, fmt.Errorf("imprimante injoignable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUpgradeRequired && strings.HasPrefix(*c.httpURL.Load(), "http:") {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return nil, errUpgradeRequired
	}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return nil, fmt.Errorf("imprimante: réponse HTTP %d", resp.StatusCode)
	}
	m, err := Decode(bufio.NewReader(io.LimitReader(resp.Body, maxResponse)))
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (c *Client) newReq(op uint16) *Message {
	m := NewRequest(op, c.reqID.Add(1))
	m.Add(TagOperation, Attribute{Name: "printer-uri", Tag: TagURI, Values: []any{c.uri}})
	return m
}

// StatusError is an IPP-level error status.
type StatusError struct{ Code uint16 }

func (e StatusError) Error() string { return fmt.Sprintf("erreur IPP 0x%04x", e.Code) }

func check(m *Message) error {
	if m.Code > StatusOKIgnoredOrSubstituted && m.Code >= 0x0100 {
		return StatusError{m.Code}
	}
	return nil
}

// PrinterAttributes returns the printer description/status attributes.
func (c *Client) PrinterAttributes(ctx context.Context, requested ...string) (map[string]Attribute, error) {
	req := c.newReq(OpGetPrinterAttributes)
	if len(requested) > 0 {
		vals := make([]any, len(requested))
		for i, r := range requested {
			vals[i] = r
		}
		req.Add(TagOperation, Attribute{Name: "requested-attributes", Tag: TagKeyword, Values: vals})
	}
	resp, err := c.Do(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	if err := check(resp); err != nil {
		return nil, err
	}
	return resp.Attrs(TagPrinter), nil
}

// PrintJob sends a document. jobAttrs go in the job group.
// PrintJob sends a document. compression is "" or "gzip" (the document data
// must then already be gzip-compressed).
func (c *Client) PrintJob(ctx context.Context, user, jobName, format, compression string, jobAttrs []Attribute, doc io.Reader) (int32, error) {
	req := c.newReq(OpPrintJob)
	req.Add(TagOperation, Attribute{Name: "requesting-user-name", Tag: TagName, Values: []any{user}})
	req.Add(TagOperation, Attribute{Name: "job-name", Tag: TagName, Values: []any{jobName}})
	if compression != "" {
		req.Add(TagOperation, Attribute{Name: "compression", Tag: TagKeyword, Values: []any{compression}})
	}
	req.Add(TagOperation, Attribute{Name: "document-format", Tag: TagMimeType, Values: []any{format}})
	for _, a := range jobAttrs {
		req.Add(TagJob, a)
	}
	resp, err := c.Do(ctx, req, doc)
	if err != nil {
		return 0, err
	}
	if err := check(resp); err != nil {
		return 0, err
	}
	id, ok := resp.Attrs(TagJob)["job-id"].Int()
	if !ok {
		return 0, errors.New("imprimante: job-id manquant")
	}
	return id, nil
}

// JobAttributes returns the attributes of a job.
func (c *Client) JobAttributes(ctx context.Context, jobID int32) (map[string]Attribute, error) {
	req := c.newReq(OpGetJobAttributes)
	req.Add(TagOperation, Attribute{Name: "job-id", Tag: TagInteger, Values: []any{jobID}})
	req.Add(TagOperation, Attribute{Name: "requested-attributes", Tag: TagKeyword, Values: []any{
		"job-id", "job-state", "job-state-reasons", "job-impressions-completed", "job-media-sheets-completed",
	}})
	resp, err := c.Do(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	if err := check(resp); err != nil {
		return nil, err
	}
	return resp.Attrs(TagJob), nil
}

// CancelJob cancels a job.
func (c *Client) CancelJob(ctx context.Context, user string, jobID int32) error {
	req := c.newReq(OpCancelJob)
	req.Add(TagOperation, Attribute{Name: "job-id", Tag: TagInteger, Values: []any{jobID}})
	req.Add(TagOperation, Attribute{Name: "requesting-user-name", Tag: TagName, Values: []any{user}})
	resp, err := c.Do(ctx, req, nil)
	if err != nil {
		return err
	}
	return check(resp)
}
