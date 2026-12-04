package ipp

import (
	"bufio"
	"bytes"
	"net/netip"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	m := NewRequest(OpPrintJob, 42)
	m.Add(TagOperation, Attribute{Name: "printer-uri", Tag: TagURI, Values: []any{"ipp://x/ipp/print"}})
	m.Add(TagJob, Attribute{Name: "copies", Tag: TagInteger, Values: []any{int32(3)}})
	m.Add(TagJob, Attribute{Name: "page-ranges", Tag: TagRange, Values: []any{Range{1, 3}, Range{5, 5}}})
	m.Add(TagJob, Attribute{Name: "sides", Tag: TagKeyword, Values: []any{"two-sided-long-edge"}})
	var buf bytes.Buffer
	if err := m.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("%PDF-data")
	br := bufio.NewReader(&buf)
	got, err := Decode(br)
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != OpPrintJob || got.RequestID != 42 {
		t.Fatalf("header: %+v", got)
	}
	j := got.Attrs(TagJob)
	if c, _ := j["copies"].Int(); c != 3 {
		t.Fatalf("copies = %d", c)
	}
	if r := j["page-ranges"].Values; len(r) != 2 || r[1].(Range) != (Range{5, 5}) {
		t.Fatalf("ranges = %v", r)
	}
	rest, _ := br.ReadString(0)
	if rest != "%PDF-data" {
		t.Fatalf("data = %q", rest)
	}
}

func TestDecodeSkipsCollections(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{2, 0, 0, 0, 0, 0, 0, 1, TagPrinter})
	w := bufio.NewWriter(&buf)
	writeTLV(w, TagBeginCollection, "media-col-default", nil)
	writeTLV(w, TagMemberName, "", []byte("media-size"))
	writeTLV(w, TagBeginCollection, "", nil)
	writeTLV(w, TagMemberName, "", []byte("x-dimension"))
	writeTLV(w, TagInteger, "", []byte{0, 0, 0x52, 0x08})
	writeTLV(w, TagEndCollection, "", nil)
	writeTLV(w, TagEndCollection, "", nil)
	writeTLV(w, TagKeyword, "sides-supported", []byte("one-sided"))
	w.WriteByte(TagEnd)
	w.Flush()
	m, err := Decode(bufio.NewReader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	if s := m.Attrs(TagPrinter)["sides-supported"].String(); s != "one-sided" {
		t.Fatalf("sides = %q", s)
	}
}

func TestDecodeTruncated(t *testing.T) {
	for _, b := range [][]byte{{2, 0}, {2, 0, 0, 0, 0, 0, 0, 1, TagPrinter, TagKeyword, 0, 50}} {
		if _, err := Decode(bufio.NewReader(bytes.NewReader(b))); err == nil {
			t.Fatalf("expected error for %v", b)
		}
	}
}

func TestNormalizeURI(t *testing.T) {
	ok := map[string]string{
		"192.168.1.42":              "ipp://192.168.1.42:631/ipp/print",
		"printer.lan:8631":          "ipp://printer.lan:8631/ipp/print",
		"ipps://10.0.0.5/ipp/print": "ipps://10.0.0.5:631/ipp/print",
		"http://10.0.0.5:631/ipp/x": "http://10.0.0.5:631/ipp/x",
	}
	for in, want := range ok {
		got, err := NormalizeURI(in)
		if err != nil || got != want {
			t.Errorf("%q -> %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "file:///etc/passwd", "gopher://x", "ipp://user:pw@host/", "ipp://host/?a=b"} {
		if _, err := NormalizeURI(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestAddressPolicy(t *testing.T) {
	p := AddressPolicy{}
	for _, a := range []string{"192.168.1.10", "10.1.2.3", "172.20.0.2", "fd00::1", "169.254.3.4", "fe80::1"} {
		if !p.Allowed(netip.MustParseAddr(a)) {
			t.Errorf("%s refused", a)
		}
	}
	for _, a := range []string{"127.0.0.1", "::1", "8.8.8.8", "0.0.0.0", "224.0.0.1", "::ffff:127.0.0.1", "2001:db8::1"} {
		if p.Allowed(netip.MustParseAddr(a)) {
			t.Errorf("%s allowed", a)
		}
	}
	if !(AddressPolicy{AllowLoopback: true}).Allowed(netip.MustParseAddr("127.0.0.1")) {
		t.Error("loopback refused in dev mode")
	}
}
