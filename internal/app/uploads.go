package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Upload is a PDF waiting to be printed, owned by one session.
type Upload struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Pages   int       `json:"pages"` // 0 = unknown
	Size    int64     `json:"size"`
	Created time.Time `json:"-"`
	owner   string
	path    string
}

// Uploads keeps uploaded files in a private temp directory (tmpfs in production).
type Uploads struct {
	mu         sync.Mutex
	dir        string
	files      map[string]*Upload
	ttl        time.Duration
	maxPerSess int
	maxTotal   int64
	total      int64
}

var (
	errTooManyFiles = errors.New("trop de fichiers en attente (10 max)")
	errStorageFull  = errors.New("espace temporaire plein, réessayez plus tard")
)

func NewUploads(spool string) (*Uploads, error) {
	dir, err := os.MkdirTemp(spool, "ape-uploads-")
	if err != nil {
		return nil, err
	}
	return &Uploads{dir: dir, files: map[string]*Upload{}, ttl: 30 * time.Minute, maxPerSess: 10, maxTotal: 200 << 20}, nil
}

// Reserve checks quotas and returns a new path for a file of at most size bytes.
func (u *Uploads) Reserve(owner string, size int64) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, f := range u.files {
		if f.owner == owner {
			n++
		}
	}
	if n >= u.maxPerSess {
		return "", errTooManyFiles
	}
	if u.total+size > u.maxTotal {
		return "", errStorageFull
	}
	return filepath.Join(u.dir, randomToken()+".pdf"), nil
}

// Add registers a written file.
func (u *Uploads) Add(owner, path, name string, size int64, pages int) (*Upload, error) {
	up := &Upload{ID: randomToken()[:22], Name: name, Pages: pages, Size: size, Created: time.Now(), owner: owner, path: path}
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, f := range u.files {
		if f.owner == owner {
			n++
		}
	}
	if n >= u.maxPerSess || u.total+size > u.maxTotal {
		os.Remove(path)
		if n >= u.maxPerSess {
			return nil, errTooManyFiles
		}
		return nil, errStorageFull
	}
	u.files[up.ID] = up
	u.total += size
	return up, nil
}

// Get returns an upload owned by owner.
func (u *Uploads) Get(owner, id string) *Upload {
	u.mu.Lock()
	defer u.mu.Unlock()
	f, ok := u.files[id]
	if !ok || f.owner != owner {
		return nil
	}
	cp := *f
	return &cp
}

// List returns the uploads of owner.
func (u *Uploads) List(owner string) []Upload {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := []Upload{}
	for _, f := range u.files {
		if f.owner == owner {
			out = append(out, *f)
		}
	}
	return out
}

// Remove deletes an upload owned by owner.
func (u *Uploads) Remove(owner, id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	f, ok := u.files[id]
	if !ok || f.owner != owner {
		return false
	}
	u.removeLocked(f)
	return true
}

// RemoveOwner deletes all uploads of owner (logout / session expiry).
func (u *Uploads) RemoveOwner(owner string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, f := range u.files {
		if f.owner == owner {
			u.removeLocked(f)
		}
	}
}

func (u *Uploads) removeLocked(f *Upload) {
	os.Remove(f.path)
	delete(u.files, f.ID)
	u.total -= f.Size
}

// Sweep removes expired uploads.
func (u *Uploads) Sweep() {
	now := time.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, f := range u.files {
		if now.Sub(f.Created) > u.ttl {
			u.removeLocked(f)
		}
	}
}

// Close removes the temp directory.
func (u *Uploads) Close() { os.RemoveAll(u.dir) }

// sanitizeName keeps a display-only file name: base name, printable chars, bounded length.
func sanitizeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if !utf8.ValidString(name) {
		name = strings.ToValidUTF8(name, "_")
	}
	var b strings.Builder
	for _, r := range name {
		if unicode.IsPrint(r) && r != '"' && r != '<' && r != '>' {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if r := []rune(out); len(r) > 120 {
		out = string(r[:120])
	}
	if out == "" {
		out = "document.pdf"
	}
	return out
}
