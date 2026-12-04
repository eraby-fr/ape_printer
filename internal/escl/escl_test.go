package escl

import (
	"encoding/xml"
	"strings"
	"testing"
)

const sampleCaps = `<?xml version="1.0" encoding="UTF-8"?>
<scan:ScannerCapabilities xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03" xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm">
 <pwg:Version>2.63</pwg:Version><pwg:MakeAndModel>EPSON ET-3950 Series</pwg:MakeAndModel>
 <scan:Platen><scan:PlatenInputCaps><scan:MaxWidth>2550</scan:MaxWidth><scan:MaxHeight>3508</scan:MaxHeight>
  <scan:SettingProfiles><scan:SettingProfile>
   <scan:ColorModes><scan:ColorMode>RGB24</scan:ColorMode><scan:ColorMode>Grayscale8</scan:ColorMode></scan:ColorModes>
   <scan:DocumentFormats><pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat></scan:DocumentFormats>
   <scan:SupportedResolutions><scan:DiscreteResolutions>
    <scan:DiscreteResolution><scan:XResolution>300</scan:XResolution><scan:YResolution>300</scan:YResolution></scan:DiscreteResolution>
    <scan:DiscreteResolution><scan:XResolution>600</scan:XResolution><scan:YResolution>600</scan:YResolution></scan:DiscreteResolution>
    <scan:DiscreteResolution><scan:XResolution>600</scan:XResolution><scan:YResolution>1200</scan:YResolution></scan:DiscreteResolution>
   </scan:DiscreteResolutions></scan:SupportedResolutions>
  </scan:SettingProfile></scan:SettingProfiles></scan:PlatenInputCaps></scan:Platen>
 <scan:Adf><scan:AdfSimplexInputCaps><scan:SettingProfiles><scan:SettingProfile>
   <scan:DocumentFormats><scan:DocumentFormatExt>image/jpeg</scan:DocumentFormatExt></scan:DocumentFormats>
  </scan:SettingProfile></scan:SettingProfiles></scan:AdfSimplexInputCaps>
  <scan:FeederCapacity>30</scan:FeederCapacity></scan:Adf>
</scan:ScannerCapabilities>`

func TestParseCapabilities(t *testing.T) {
	var c Capabilities
	if err := xml.Unmarshal([]byte(sampleCaps), &c); err != nil {
		t.Fatal(err)
	}
	if c.MakeAndModel != "EPSON ET-3950 Series" || c.FeederCapacity != 30 {
		t.Fatalf("caps = %+v", c)
	}
	if !c.Platen.SupportsJPEG() || !c.AdfSimplex.SupportsJPEG() || c.AdfDuplex.SupportsJPEG() {
		t.Fatal("jpeg support")
	}
	if r := c.Platen.ResolutionList(); len(r) != 2 || r[0] != 300 || r[1] != 600 {
		t.Fatalf("resolutions = %v", r)
	}
	if len(c.Platen.ColorModes) != 2 || c.Platen.MaxWidth != 2550 {
		t.Fatalf("platen = %+v", c.Platen)
	}
}

func TestSettingsXML(t *testing.T) {
	x := string(Settings{Source: "Feeder", Duplex: true, ColorMode: "Grayscale8", Resolution: 300, Width: A4Width, Height: A4Height}.xml())
	for _, want := range []string{"<pwg:InputSource>Feeder</pwg:InputSource>", "<scan:Duplex>true</scan:Duplex>", "<scan:XResolution>300</scan:XResolution>", "image/jpeg"} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(string(Settings{Source: "Platen", ColorMode: "RGB24", Resolution: 150}.xml()), "Duplex") {
		t.Error("duplex sent for platen")
	}
}

func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		"192.168.1.42":                "https://192.168.1.42/eSCL",
		"https://10.0.0.5/eSCL/":      "https://10.0.0.5/eSCL",
		"http://printer.lan:8080/esc": "http://printer.lan:8080/esc",
	}
	for in, want := range ok {
		if got, err := NormalizeURL(in); err != nil || got != want {
			t.Errorf("%q -> %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "ftp://x", "http://u:p@h/", "http://h/?a=1"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got := FromPrinterURI("ipp://192.168.1.42:631/ipp/print"); got != "https://192.168.1.42/eSCL" {
		t.Errorf("derived = %q", got)
	}
}

func TestResolveJobStaysOnHost(t *testing.T) {
	c := &Client{base: "http://192.168.1.42/eSCL"}
	for loc, want := range map[string]string{
		"/eSCL/ScanJobs/abc":                        "http://192.168.1.42/eSCL/ScanJobs/abc",
		"http://192.168.1.42:80/eSCL/ScanJobs/abc/": "http://192.168.1.42/eSCL/ScanJobs/abc",
		"http://evil.example/eSCL/ScanJobs/x":       "http://192.168.1.42/eSCL/ScanJobs/x",
	} {
		if got, err := c.resolveJob(loc); err != nil || got != want {
			t.Errorf("%q -> %q %v (want %q)", loc, got, err, want)
		}
	}
}
