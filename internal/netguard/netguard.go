// Package netguard builds HTTP clients restricted to local-network addresses
// (SSRF protection for the admin-configurable printer and scanner addresses).
package netguard

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// ErrForbidden is returned when a destination resolves to a disallowed address.
var ErrForbidden = errors.New("adresse non autorisée (réseau local uniquement)")

// Policy decides which IP addresses may be contacted.
type Policy struct {
	AllowLoopback bool // development only
	AllowPublic   bool // never in production
}

// Allowed reports whether ip may be contacted.
func (p Policy) Allowed(ip netip.Addr) bool {
	ip = ip.Unmap()
	switch {
	case ip.IsLoopback():
		return p.AllowLoopback
	case ip.IsUnspecified(), ip.IsMulticast(), ip.IsInterfaceLocalMulticast(), ip.IsLinkLocalMulticast():
		return false
	case ip.IsPrivate(), ip.IsLinkLocalUnicast():
		return true
	default:
		return p.AllowPublic
	}
}

// NewClient returns an HTTP client that only dials allowed addresses (checked on
// the resolved address actually dialed, which defeats DNS rebinding), never
// follows redirects, uses no proxy, and accepts the self-signed certificates
// that LAN printers use.
func NewClient(p Policy, responseHeaderTimeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !p.Allowed(ap.Addr()) {
				return ErrForbidden
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // LAN device, address restricted above
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
