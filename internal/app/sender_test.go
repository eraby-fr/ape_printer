package app

import (
	"bufio"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eraby-fr/ape_printer/internal/ipp"
)

// fakePrinter is an IPP printer that reads document data through read
// (which may be slow or stall), then answers Print-Job with job-id 7.
func fakePrinter(t *testing.T, read func(r io.Reader) error) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		br := bufio.NewReader(r.Body)
		req, err := ipp.Decode(br)
		if err != nil || req.Code != ipp.OpPrintJob {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := read(br); err != nil {
			return
		}
		resp := &ipp.Message{Major: 2, Code: ipp.StatusOK, RequestID: req.RequestID}
		resp.Add(ipp.TagOperation, ipp.Attribute{Name: "attributes-charset", Tag: ipp.TagCharset, Values: []any{"utf-8"}})
		resp.Add(ipp.TagJob, ipp.Attribute{Name: "job-id", Tag: ipp.TagInteger, Values: []any{int32(7)}})
		w.Header().Set("Content-Type", "application/ipp")
		resp.Encode(w)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestManager(t *testing.T, srv *httptest.Server, idle time.Duration) *PrinterManager {
	t.Helper()
	p := NewPrinterManager(ipp.AddressPolicy{AllowLoopback: true}, slog.New(slog.NewTextHandler(io.Discard, nil)), "", t.TempDir(), "")
	p.idle = idle
	if err := p.SetURI("ipps://" + strings.TrimPrefix(srv.URL, "https://") + "/ipp/print"); err != nil {
		t.Fatal(err)
	}
	return p
}

// testDoc returns an open document of size bytes.
func testDoc(t *testing.T, size int64) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "doc.pwg")
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func waitJob(t *testing.T, p *PrinterManager, id string, within time.Duration, ok func(Job) bool) Job {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		for _, j := range p.Jobs(50) {
			if j.ID == id && ok(j) {
				return j
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s: %+v", id, p.Jobs(1))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A printer reading slowly but steadily (as when printing photos) must receive
// the whole document, however many idle periods the send lasts in total.
// The idle timeout must exceed the gaps between reads, which the kernel's
// socket buffers make much longer than the printer's own pace.
func TestSendSlowPrinterCompletes(t *testing.T) {
	const size = 12 << 20
	var got int64
	srv := fakePrinter(t, func(r io.Reader) error {
		for { // ≈4 Mo/s, so at least 192 × 15 ms ≈ 2.9 s
			n, err := io.CopyN(io.Discard, r, 64<<10)
			got += n
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			time.Sleep(15 * time.Millisecond)
		}
	})
	idle := time.Second
	p := newTestManager(t, srv, idle)
	start := time.Now()
	j, err := p.queueSend("o", "u", "doc", "image/pwg-raster", 1, nil, []sendDoc{{f: testDoc(t, size)}})
	if err != nil {
		t.Fatal(err)
	}
	if j.State != "queued" {
		t.Fatalf("state = %s, want queued", j.State)
	}
	done := waitJob(t, p, j.ID, 30*time.Second, func(j Job) bool { return !inFlight(j.State) })
	if done.State != "pending" || done.IPPID != 7 || done.Sent != 100 {
		t.Fatalf("job = %+v", done)
	}
	if got != size {
		t.Fatalf("printer received %d bytes, want %d", got, size)
	}
	if d := time.Since(start); d < 2*idle {
		t.Fatalf("send took %v: too fast to prove the timeout is not a total one", d)
	}
}

// A printer that stops reading makes the job fail after the idle timeout.
func TestSendStalledPrinterAborts(t *testing.T) {
	release := make(chan struct{})
	srv := fakePrinter(t, func(r io.Reader) error {
		io.CopyN(io.Discard, r, 64<<10)
		<-release // stalls until the end of the test
		return io.ErrUnexpectedEOF
	})
	t.Cleanup(func() { close(release) }) // runs before srv.Close
	p := newTestManager(t, srv, 300*time.Millisecond)
	j, err := p.queueSend("o", "u", "doc", "image/pwg-raster", 1, nil, []sendDoc{{f: testDoc(t, 64<<20)}})
	if err != nil {
		t.Fatal(err)
	}
	failed := waitJob(t, p, j.ID, 20*time.Second, func(j Job) bool { return !inFlight(j.State) })
	if failed.State != "aborted" || failed.Error == "" {
		t.Fatalf("job = %+v", failed)
	}
}

// Canceling a job while it is being sent stops the upload.
func TestSendCancel(t *testing.T) {
	closed := make(chan struct{})
	srv := fakePrinter(t, func(r io.Reader) error {
		// Reads slowly until the client closes the connection.
		buf := make([]byte, 32<<10)
		for {
			if _, err := r.Read(buf); err != nil {
				close(closed)
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	p := newTestManager(t, srv, time.Minute)
	j, err := p.queueSend("o", "u", "doc", "image/pwg-raster", 1, nil, []sendDoc{{f: testDoc(t, 64<<20)}})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, p, j.ID, 5*time.Second, func(j Job) bool { return j.Sent > 0 })
	if err := p.Cancel(t.Context(), j.ID, "o", false, "u"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("upload not stopped")
	}
	if got := waitJob(t, p, j.ID, time.Second, func(Job) bool { return true }); got.State != "canceled" {
		t.Fatalf("state = %s", got.State)
	}
}

// A printer busy printing another job refuses the next one: the job waits in
// state "queued" and is resent once the printer is free.
func TestSendWaitsForBusyPrinter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		br := bufio.NewReader(r.Body)
		req, err := ipp.Decode(br)
		if err != nil || req.Code != ipp.OpPrintJob {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		code, id := ipp.StatusOK, int32(7)
		if calls.Add(1) <= 3 {
			code = ipp.StatusServerBusy // refused at once, as the ET-3956 does
		} else {
			io.Copy(io.Discard, br)
		}
		resp := &ipp.Message{Major: 2, Code: code, RequestID: req.RequestID}
		resp.Add(ipp.TagOperation, ipp.Attribute{Name: "attributes-charset", Tag: ipp.TagCharset, Values: []any{"utf-8"}})
		if code == ipp.StatusOK {
			resp.Add(ipp.TagJob, ipp.Attribute{Name: "job-id", Tag: ipp.TagInteger, Values: []any{id}})
		}
		w.Header().Set("Content-Type", "application/ipp")
		resp.Encode(w)
	}))
	t.Cleanup(srv.Close)
	p := newTestManager(t, srv, time.Minute)
	p.busyRetry = 50 * time.Millisecond
	j, err := p.queueSend("o", "u", "doc", "image/pwg-raster", 1, nil, []sendDoc{{f: testDoc(t, 1<<20)}})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, p, j.ID, 5*time.Second, func(j Job) bool { return j.State == "queued" && calls.Load() >= 2 })
	done := waitJob(t, p, j.ID, 5*time.Second, func(j Job) bool { return !inFlight(j.State) })
	if done.State != "pending" || done.IPPID != 7 || calls.Load() != 4 {
		t.Fatalf("job = %+v after %d calls", done, calls.Load())
	}
}

// A job waiting for a busy printer can be canceled.
func TestSendCancelWhileBusy(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := ipp.Decode(bufio.NewReader(r.Body))
		if err != nil {
			return
		}
		resp := &ipp.Message{Major: 2, Code: ipp.StatusServerBusy, RequestID: req.RequestID}
		resp.Add(ipp.TagOperation, ipp.Attribute{Name: "attributes-charset", Tag: ipp.TagCharset, Values: []any{"utf-8"}})
		w.Header().Set("Content-Type", "application/ipp")
		resp.Encode(w)
	}))
	t.Cleanup(srv.Close)
	p := newTestManager(t, srv, time.Minute)
	p.busyRetry = 50 * time.Millisecond
	j, err := p.queueSend("o", "u", "doc", "image/pwg-raster", 1, nil, []sendDoc{{f: testDoc(t, 1<<10)}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := p.Cancel(t.Context(), j.ID, "o", false, "u"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := waitJob(t, p, j.ID, time.Second, func(Job) bool { return true }); got.State != "canceled" {
		t.Fatalf("state = %s", got.State)
	}
}
