// Package files keeps the content of uploaded files (compiler plan 0028):
// in memory, or in a directory with one file and its metadata per upload.
package files

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func read(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, kind.ErrFileTooLarge
	}
	return data, nil
}

// Memory keeps files in memory: tests and one process.
type Memory struct {
	mu    sync.Mutex
	files map[port.Tenant]map[string]memFile
}

type memFile struct {
	f        reasonr.File
	data     []byte
	owner    string
	at       time.Time
	attached bool
	sealed   *port.SubjectRef
}

// NewMemory returns an empty store.
func NewMemory() *Memory { return &Memory{files: map[port.Tenant]map[string]memFile{}} }

var _ kind.FileStore = (*Memory)(nil)

func (m *Memory) Put(_ context.Context, tenant port.Tenant, name, media, owner string, r io.Reader, max int64) (reasonr.File, error) {
	data, err := read(r, max)
	if err != nil {
		return reasonr.File{}, err
	}
	f := reasonr.File{ID: newID(), Media: media, Size: int64(len(data)), Name: name}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.files[tenant] == nil {
		m.files[tenant] = map[string]memFile{}
	}
	m.files[tenant][f.ID] = memFile{f: f, data: data, owner: owner, at: time.Now()}
	return f, nil
}

// Restore stores a file with its value, taken (kind.FileRestorer).
func (m *Memory) Restore(_ context.Context, tenant port.Tenant, f reasonr.File, data []byte) error {
	if !validID(f.ID) {
		return fmt.Errorf("files: the identifier %q of a restored file: %w", f.ID, kind.ErrNoFile)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.files[tenant] == nil {
		m.files[tenant] = map[string]memFile{}
	}
	m.files[tenant][f.ID] = memFile{f: f, data: data, at: time.Now(), attached: true}
	return nil
}

func (m *Memory) Open(_ context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := m.files[tenant][id]
	if !ok {
		return nil, reasonr.File{}, kind.ErrNoFile
	}
	return io.NopCloser(bytes.NewReader(mf.data)), mf.f, nil
}

func (m *Memory) Stat(_ context.Context, tenant port.Tenant, id string) (reasonr.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := m.files[tenant][id]
	if !ok {
		return reasonr.File{}, kind.ErrNoFile
	}
	return mf.f, nil
}

func (m *Memory) Owner(_ context.Context, tenant port.Tenant, id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := m.files[tenant][id]
	if !ok {
		return "", kind.ErrNoFile
	}
	return mf.owner, nil
}

func (m *Memory) Attach(_ context.Context, tenant port.Tenant, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if mf, ok := m.files[tenant][id]; ok && !mf.attached {
			mf.attached = true
			m.files[tenant][id] = mf
		}
	}
	return nil
}

func (m *Memory) sealedFor(_ context.Context, tenant port.Tenant, id string) (*port.SubjectRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := m.files[tenant][id]
	if !ok {
		return nil, kind.ErrNoFile
	}
	return mf.sealed, nil
}

func (m *Memory) replace(_ context.Context, tenant port.Tenant, id string, data []byte, subj port.SubjectRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := m.files[tenant][id]
	if !ok {
		return kind.ErrNoFile
	}
	mf.data, mf.sealed = data, &subj
	m.files[tenant][id] = mf
	return nil
}

// Census releases the taken files no row references and takes again the
// released ones a row references (kind.FileCensus): a released file is
// swept FileKeep after its release.
func (m *Memory) Census(_ context.Context, tenant port.Tenant, refs map[string]bool) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, mf := range m.files[tenant] {
		switch {
		case mf.attached && !refs[id]:
			mf.attached, mf.at = false, time.Now()
			n++
		case !mf.attached && refs[id]:
			mf.attached = true
		default:
			continue
		}
		m.files[tenant][id] = mf
	}
	return n, nil
}

func (m *Memory) Sweep(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, files := range m.files {
		for id, mf := range files {
			if !mf.attached && mf.at.Before(before) {
				delete(files, id)
				n++
			}
		}
	}
	return n, nil
}

// Dir keeps files in a directory: <dir>/<tenant>/<id> and <id>.json with
// the file's value, its owner, when it was stored and whether a command
// took it.
type Dir struct{ Root string }

// dirMeta is a file's <id>.json.
type dirMeta struct {
	reasonr.File
	Owner    string    `json:"owner,omitempty"`
	At       time.Time `json:"at,omitzero"`
	Attached bool      `json:"attached,omitempty"`
	// Sealed is the subject whose key the content is sealed with (plan
	// 0049); nil — in the clear.
	Sealed *port.SubjectRef `json:"sealed,omitempty"`
}

var _ kind.FileStore = (*Dir)(nil)

func (d *Dir) path(tenant port.Tenant, id string) (string, error) {
	if !validID(id) {
		return "", kind.ErrNoFile
	}
	t := string(tenant)
	if t == "" || t != filepath.Base(t) || t == "." || t == ".." {
		return "", fmt.Errorf("files: invalid tenant %q", t)
	}
	return filepath.Join(d.Root, t, id), nil
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (d *Dir) Put(_ context.Context, tenant port.Tenant, name, media, owner string, r io.Reader, max int64) (reasonr.File, error) {
	data, err := read(r, max)
	if err != nil {
		return reasonr.File{}, err
	}
	f := reasonr.File{ID: newID(), Media: media, Size: int64(len(data)), Name: name}
	p, err := d.path(tenant, f.ID)
	if err != nil {
		return reasonr.File{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return reasonr.File{}, err
	}
	meta, _ := json.Marshal(dirMeta{File: f, Owner: owner, At: time.Now().UTC()})
	if err := os.WriteFile(p, data, 0o640); err != nil {
		return reasonr.File{}, err
	}
	return f, os.WriteFile(p+".json", meta, 0o640)
}

// Restore stores a file with its value, taken (kind.FileRestorer).
func (d *Dir) Restore(_ context.Context, tenant port.Tenant, f reasonr.File, data []byte) error {
	p, err := d.path(tenant, f.ID)
	if err != nil {
		return fmt.Errorf("files: the identifier %q of a restored file: %w", f.ID, err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	meta, _ := json.Marshal(dirMeta{File: f, At: time.Now().UTC(), Attached: true})
	if err := os.WriteFile(p, data, 0o640); err != nil {
		return err
	}
	return os.WriteFile(p+".json", meta, 0o640)
}

func (d *Dir) meta(tenant port.Tenant, id string) (dirMeta, error) {
	p, err := d.path(tenant, id)
	if err != nil {
		return dirMeta{}, err
	}
	data, err := os.ReadFile(p + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return dirMeta{}, kind.ErrNoFile
	}
	if err != nil {
		return dirMeta{}, err
	}
	var m dirMeta
	return m, json.Unmarshal(data, &m)
}

func (d *Dir) Stat(_ context.Context, tenant port.Tenant, id string) (reasonr.File, error) {
	m, err := d.meta(tenant, id)
	return m.File, err
}

func (d *Dir) Owner(_ context.Context, tenant port.Tenant, id string) (string, error) {
	m, err := d.meta(tenant, id)
	return m.Owner, err
}

func (d *Dir) Attach(_ context.Context, tenant port.Tenant, ids []string) error {
	for _, id := range ids {
		m, err := d.meta(tenant, id)
		if errors.Is(err, kind.ErrNoFile) || err == nil && m.Attached {
			continue
		}
		if err != nil {
			return err
		}
		m.Attached = true
		data, _ := json.Marshal(m)
		p, _ := d.path(tenant, id)
		if err := os.WriteFile(p+".json", data, 0o640); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dir) sealedFor(_ context.Context, tenant port.Tenant, id string) (*port.SubjectRef, error) {
	m, err := d.meta(tenant, id)
	return m.Sealed, err
}

func (d *Dir) replace(_ context.Context, tenant port.Tenant, id string, data []byte, subj port.SubjectRef) error {
	m, err := d.meta(tenant, id)
	if err != nil {
		return err
	}
	p, _ := d.path(tenant, id)
	tmp := p + ".sealing"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	m.Sealed = &subj
	meta, _ := json.Marshal(m)
	return os.WriteFile(p+".json", meta, 0o640)
}

// Census releases the taken files no row references and takes again the
// released ones a row references (kind.FileCensus).
func (d *Dir) Census(_ context.Context, tenant port.Tenant, refs map[string]bool) (int, error) {
	dir, err := d.path(tenant, strings.Repeat("0", 32))
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(filepath.Dir(dir))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validID(id) {
			continue
		}
		m, err := d.meta(tenant, id)
		if err != nil {
			continue
		}
		switch {
		case m.Attached && !refs[id]:
			m.Attached, m.At = false, time.Now().UTC()
			n++
		case !m.Attached && refs[id]:
			m.Attached = true
		default:
			continue
		}
		data, _ := json.Marshal(m)
		p, _ := d.path(tenant, id)
		if err := os.WriteFile(p+".json", data, 0o640); err != nil {
			return n, err
		}
	}
	return n, nil
}

// Sweep removes the files of every tenant directory that no command took
// and that were stored before the time; a file stored before owners were
// kept (no time) stays.
func (d *Dir) Sweep(_ context.Context, before time.Time) (int, error) {
	tenants, err := os.ReadDir(d.Root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range tenants {
		if !t.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(d.Root, t.Name()))
		if err != nil {
			return n, err
		}
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !validID(id) {
				continue
			}
			m, err := d.meta(port.Tenant(t.Name()), id)
			if err != nil || m.Attached || m.At.IsZero() || !m.At.Before(before) {
				continue
			}
			p, _ := d.path(port.Tenant(t.Name()), id)
			_ = os.Remove(p)
			if err := os.Remove(p + ".json"); err == nil {
				n++
			}
		}
	}
	return n, nil
}

func (d *Dir) Open(ctx context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error) {
	f, err := d.Stat(ctx, tenant, id)
	if err != nil {
		return nil, f, err
	}
	p, _ := d.path(tenant, id)
	r, err := os.Open(p)
	return r, f, err
}

// Test is a store of a test mode engine: a test's file (its id starts with
// "test-", as file(name:, media:, size:) of a test makes it) has no content,
// and Stat says so; other files are the store's. Open gives a test's file a
// stand-in, so that a demo's documents show: an image with the file's name,
// or that name as text.
type Test struct {
	kind.FileStore
}

// Open returns a stand-in for a test's file.
func (t Test) Open(ctx context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error) {
	name, ok := strings.CutPrefix(id, "test-")
	if !ok {
		return t.FileStore.Open(ctx, tenant, id)
	}
	var data []byte
	media := "text/plain; charset=utf-8"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".svg":
		media = "image/svg+xml"
		var esc bytes.Buffer
		_ = xml.EscapeText(&esc, []byte(name))
		data = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="480" height="320" viewBox="0 0 480 320">` +
			`<rect width="480" height="320" fill="#e8edf3"/><rect x="16" y="16" width="448" height="288" fill="none" stroke="#9aa7b6" stroke-dasharray="8 6"/>` +
			`<text x="240" y="150" text-anchor="middle" font-family="sans-serif" font-size="22" fill="#4a5868">` + esc.String() + `</text>` +
			`<text x="240" y="185" text-anchor="middle" font-family="sans-serif" font-size="14" fill="#7b8896">a test's file</text></svg>`)
	default:
		data = []byte("A test's file: " + name + "\n")
	}
	return io.NopCloser(bytes.NewReader(data)), reasonr.File{ID: id, Media: media, Size: int64(len(data)), Name: name}, nil
}

// Restore passes a restored file to the store under the test one.
func (t Test) Restore(ctx context.Context, tenant port.Tenant, f reasonr.File, data []byte) error {
	r, ok := t.FileStore.(kind.FileRestorer)
	if !ok {
		return errors.New("files: the store takes no restored files")
	}
	return r.Restore(ctx, tenant, f, data)
}

// Owner returns kind.ErrTestFile for a test's file.
func (t Test) Owner(ctx context.Context, tenant port.Tenant, id string) (string, error) {
	if strings.HasPrefix(id, "test-") {
		return "", kind.ErrTestFile
	}
	return t.FileStore.Owner(ctx, tenant, id)
}

// Stat returns kind.ErrTestFile for a test's file.
func (t Test) Stat(ctx context.Context, tenant port.Tenant, id string) (reasonr.File, error) {
	if strings.HasPrefix(id, "test-") {
		return reasonr.File{}, kind.ErrTestFile
	}
	return t.FileStore.Stat(ctx, tenant, id)
}
