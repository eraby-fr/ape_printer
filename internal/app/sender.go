package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/eraby-fr/ape_printer/internal/ipp"
)

// Documents are sent to the printer in the background, one at a time: the
// printer reads them at its printing speed (≈0.6 Mo/s for an ET-3956 printing
// photos), so a long document takes as long to send as to print, far longer
// than any HTTP request from the browser may wait.
const (
	sendIdleTimeout = 2 * time.Minute // printer reading nothing for that long: give up
	sendMaxDuration = 2 * time.Hour   // absolute bound of one send
	sendQueueSize   = 16

	// The printer takes one job at a time: while it prints, it refuses the
	// next one (server-error-busy). The job then waits, retried every
	// busyRetry, until the printer is free or busyMaxWait has passed.
	busyRetry   = 5 * time.Second
	busyMaxWait = 2 * time.Hour
)

// sendDoc is one encoding of the document to send.
type sendDoc struct {
	f           *os.File // positioned anywhere; read from its start
	compression string   // "" | "gzip"
}

// sendTask is a document waiting to be sent to the printer.
type sendTask struct {
	job    *Job
	ctx    context.Context // canceled when the user cancels the job
	user   string
	format string
	attrs  []ipp.Attribute
	docs   []sendDoc // tried in order: gzip first, then uncompressed if gzip is refused
}

func (t *sendTask) close() {
	for _, d := range t.docs {
		d.f.Close()
	}
}

// errSendQueueFull is returned when too many documents wait to be sent.
var errSendQueueFull = errors.New("trop de documents en attente d'envoi, réessayez dans quelques minutes")

// queueSend records a job in state "queued" and queues its document. It takes
// ownership of the files of docs (closed once sent). The files may already be
// unlinked: they are read through their descriptors.
func (p *PrinterManager) queueSend(owner, user, name, format string, total int, attrs []ipp.Attribute, docs []sendDoc) (*Job, error) {
	if p.getClient() == nil {
		closeDocs(docs)
		return nil, errNotConfigured
	}
	p.startSender()
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{ID: randomToken()[:16], Name: name, Owner: owner, Total: total, State: "queued", Created: time.Now(), cancel: cancel}
	t := &sendTask{job: j, ctx: ctx, user: user, format: format, attrs: attrs, docs: docs}
	select {
	case p.sendQ <- t:
	default:
		cancel()
		closeDocs(docs)
		return nil, errSendQueueFull
	}
	p.mu.Lock()
	p.jobs = append(p.jobs, j)
	if len(p.jobs) > 50 {
		p.jobs = p.jobs[len(p.jobs)-50:]
	}
	p.mu.Unlock()
	return j, nil
}

func closeDocs(docs []sendDoc) {
	for _, d := range docs {
		d.f.Close()
	}
}

func (p *PrinterManager) startSender() {
	p.senderOnce.Do(func() {
		p.sendQ = make(chan *sendTask, sendQueueSize)
		go func() {
			for t := range p.sendQ {
				p.send(t)
			}
		}()
	})
}

// send delivers one queued document and updates its job.
func (p *PrinterManager) send(t *sendTask) {
	defer t.close()
	defer t.job.cancel()
	j := t.job
	fail := func(msg string, err error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if j.State == "canceled" {
			return
		}
		j.State, j.Error = "aborted", msg
		p.log.Error("print send", "job", j.ID, "err", err)
	}
	if t.ctx.Err() != nil {
		return // canceled while waiting in the queue
	}
	c := p.getClient()
	if c == nil {
		fail("aucune imprimante configurée", errNotConfigured)
		return
	}
	start := time.Now()
	retry := p.busyRetry
	if retry <= 0 {
		retry = busyRetry
	}
	waited := false
	for i := 0; i < len(t.docs); i++ {
		d := t.docs[i]
		if d.compression == "gzip" && p.noGzip.Load() && i < len(t.docs)-1 {
			continue
		}
		if !p.setState(j, "sending") {
			return // canceled
		}
		id, err := p.sendDoc(t, c, d)
		if busy(err) && time.Since(start) < busyMaxWait {
			// Another job is printing: wait for the printer, then resend.
			if !p.setState(j, "queued") {
				return
			}
			p.setSent(j, 0)
			if !waited {
				waited = true
				p.log.Info("printer busy, job waiting", "job", j.ID)
			}
			select {
			case <-t.ctx.Done():
				return
			case <-time.After(retry):
			}
			i--
			continue
		}
		if err == nil {
			p.mu.Lock()
			j.IPPID, j.Sent = id, 100
			canceled := j.State == "canceled"
			if !canceled {
				j.State = "pending"
			}
			p.statusAt = time.Time{} // force refresh
			p.mu.Unlock()
			if canceled { // canceled just as the printer accepted it
				cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				c.CancelJob(cctx, t.user, id)
				cancel()
			}
			p.log.Info("print sent", "job", j.ID, "waited", waited, "ipp", id, "compression", d.compression, "ms", time.Since(start).Milliseconds())
			return
		}
		var se ipp.StatusError
		if d.compression == "gzip" && i < len(t.docs)-1 && errors.As(err, &se) && se.Code >= 0x0400 && se.Code <= 0x04FF {
			// Refused by the printer: never compress again, resend uncompressed.
			p.noGzip.Store(true)
			p.log.Warn("gzip refused by printer, falling back", "status", se.Code)
			p.setSent(j, 0)
			continue
		}
		switch {
		case errors.Is(err, errSendIdle):
			fail("l'imprimante a cessé de recevoir le document", err)
		case errors.As(err, &se):
			fail("l'imprimante a refusé le document", err)
		default:
			fail("envoi à l'imprimante interrompu", err)
		}
		return
	}
}

// busy reports whether the printer refused a job because it is printing another.
func busy(err error) bool {
	var se ipp.StatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.Code == ipp.StatusServerBusy || se.Code == ipp.StatusServerTemporaryError || se.Code == ipp.StatusServerServiceUnavailable
}

// setState moves a job still in flight to state; it returns false if the job
// was canceled meanwhile.
func (p *PrinterManager) setState(j *Job, state string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j.State == "canceled" {
		return false
	}
	j.State = state
	return true
}

func (p *PrinterManager) setSent(j *Job, pct int) {
	p.mu.Lock()
	j.Sent = pct
	p.mu.Unlock()
}

// errSendIdle is returned when the printer stopped reading the document.
var errSendIdle = errors.New("l'imprimante ne lit plus le document")

// sendDoc posts one document. The send is only bounded by inactivity: it is
// aborted when the printer reads nothing for p.idle (and by sendMaxDuration).
func (p *PrinterManager) sendDoc(t *sendTask, c *ipp.Client, d sendDoc) (int32, error) {
	if _, err := d.f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	st, err := d.f.Stat()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeoutCause(t.ctx, sendMaxDuration, errors.New("envoi trop long"))
	defer cancel()
	ctx, cancelIdle := context.WithCancelCause(ctx)
	defer cancelIdle(nil)
	idle := p.idle
	if idle <= 0 {
		idle = sendIdleTimeout
	}
	r := &watchedReader{f: d.f, size: st.Size(), idle: idle,
		timer:    time.AfterFunc(idle, func() { cancelIdle(errSendIdle) }),
		progress: func(pct int) { p.setSent(t.job, pct) }}
	defer r.timer.Stop()
	id, err := c.PrintJob(ctx, t.user, t.job.Name, t.format, d.compression, t.attrs, r)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return 0, errors.Join(cause, err)
		}
	}
	return id, err
}

// watchedReader reads a document for upload, resetting an inactivity timer on
// every read and reporting the percentage sent. Once the whole document has
// been read the timer is stopped: the printer's reply is then bounded by the
// IPP client's response timeout.
type watchedReader struct {
	f        *os.File
	size     int64
	idle     time.Duration
	timer    *time.Timer
	progress func(int)

	mu   sync.Mutex
	read int64
	pct  int
}

func (r *watchedReader) Size() int64 { return r.size }

func (r *watchedReader) Read(b []byte) (int, error) {
	n, err := r.f.Read(b)
	r.mu.Lock()
	r.read += int64(n)
	pct := 99
	if r.size > 0 && r.read < r.size {
		pct = int(r.read * 100 / r.size)
	}
	changed := pct != r.pct
	r.pct = pct
	done := r.read >= r.size
	r.mu.Unlock()
	if err != nil || done {
		r.timer.Stop()
	} else {
		r.timer.Reset(r.idle)
	}
	if changed {
		r.progress(pct)
	}
	return n, err
}

// printErrMsg is the message shown for an error of PrintPDF: queueing errors
// are explained, others (conversion, files) get the generic message.
func printErrMsg(err error, generic string) string {
	if errors.Is(err, errSendQueueFull) || errors.Is(err, errNotConfigured) {
		return "Impression impossible : " + err.Error() + "."
	}
	return generic
}

func printErrStatus(err error) int {
	if errors.Is(err, errSendQueueFull) || errors.Is(err, errNotConfigured) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}
