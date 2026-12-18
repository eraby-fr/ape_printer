package app

import (
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/eraby-fr/ape_printer/internal/pdfinfo"
)

func TestParsePageRanges(t *testing.T) {
	r, err := parsePageRanges(" 5, 1-3 ,2-4")
	if err != nil {
		t.Fatal(err)
	}
	if len(r) != 1 || r[0].Lo != 1 || r[0].Hi != 5 {
		t.Fatalf("merged = %v", r)
	}
	if n := selectedPages(r, 3); n != 3 {
		t.Fatalf("selected = %d", n)
	}
	for _, bad := range []string{"0", "3-1", "a", "1-", "-2", "1;2", "99999"} {
		if _, err := parsePageRanges(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPDFInfo(t *testing.T) {
	pdf := testPagePDF([]string{"x"})
	if !pdfinfo.HasSignature(pdf) {
		t.Fatal("signature")
	}
	if n := pdfinfo.CountPages(pdf); n != 1 {
		t.Fatalf("pages = %d", n)
	}
	if pdfinfo.HasSignature([]byte("<html>")) {
		t.Fatal("html accepted")
	}
}

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("172.16.0.0/12")}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if ip := clientIP(r, trusted); ip != "203.0.113.9" {
		t.Fatalf("untrusted proxy honoured: %s", ip)
	}
	r.RemoteAddr = "172.18.0.1:1234"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 198.51.100.7")
	if ip := clientIP(r, trusted); ip != "198.51.100.7" {
		t.Fatalf("got %s", ip)
	}
}

func TestLoginLimiter(t *testing.T) {
	l := NewLoginLimiter()
	for i := 0; i < freeAttempts-1; i++ {
		l.Fail("a")
	}
	if ok, _ := l.Allowed("a"); !ok {
		t.Fatal("blocked too early")
	}
	l.Fail("a")
	if ok, _ := l.Allowed("a"); ok {
		t.Fatal("not blocked")
	}
	if ok, _ := l.Allowed("b"); !ok {
		t.Fatal("other ip blocked")
	}
}

func TestAuthenticator(t *testing.T) {
	a := NewAuthenticator("membre-password", "admin-password")
	if a.Check("membre-password") != RoleUser || a.Check("admin-password") != RoleAdmin || a.Check("x") != "" {
		t.Fatal("roles")
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":           "passwd",
		`C:\Users\x\doc<script>.pdf`: "docscript.pdf",
		"":                           "document.pdf",
		"a\u0000b.pdf":               "ab.pdf",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("%q -> %q (want %q)", in, got, want)
		}
	}
}

// "Éco" on a raster printer without draft mode (ET-3956: 4 and 5 only) is
// printed in normal quality, lightened by the service.
func TestValidateEcoRaster(t *testing.T) {
	set := Settings{MaxCopies: 5}
	pr := PrintRequest{Files: []string{"a"}, Copies: 1, Color: "monochrome", Sides: "one-sided", Quality: 3, Orientation: "auto"}
	sp, err := pr.validate(set, Caps{Raster: true, EcoRaster: true, Quality: []int{4, 5}})
	if err != nil || !sp.Eco || sp.Quality != 4 {
		t.Fatalf("spec = %+v, err = %v", sp, err)
	}
	sp, _ = pr.validate(set, Caps{Raster: true, Quality: []int{3, 4, 5}})
	if sp.Eco || sp.Quality != 3 {
		t.Fatalf("printer with draft: spec = %+v", sp)
	}
}
