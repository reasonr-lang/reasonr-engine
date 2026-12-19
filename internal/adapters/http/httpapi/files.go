package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"

	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/kind/obs"
	"github.com/tycheg/reasonr-engine/port"
)

// upload is POST /api/files?name=…: the body is the content, Content-Type
// its media type. The answer is the file with its token, the value a
// command takes as a file argument (compiler plan 0028).
func (s *Server) upload(w http.ResponseWriter, r *http.Request, c *call) {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	tenant, caller, _, ok := s.authenticate(w, r, c, a, false)
	if !ok {
		return
	}
	if caller.Subject.Kind == reasonr.KindNone && len(caller.Roles) == 0 {
		http.Error(w, "only actors and roles upload files", http.StatusForbidden)
		return
	}
	max := s.opts.MaxFile
	if max <= 0 {
		max = 20 << 20
	}
	name := r.URL.Query().Get("name")
	media := r.Header.Get("Content-Type")
	if name == "" || media == "" {
		http.Error(w, "the name parameter and Content-Type are required", http.StatusBadRequest)
		return
	}
	start := time.Now()
	f, err := s.opts.Files.Put(r.Context(), tenant, name, media, kind.FileOwner(a, caller), http.MaxBytesReader(w, r.Body, max+1), max)
	s.meter.Dependency("files", "put", start, err)
	if errors.Is(err, kind.ErrFileTooLarge) {
		s.meter.Add(obs.FilesTotal, tenant, 1, "upload", "refused")
		http.Error(w, "the file is larger than "+strconv.FormatInt(max, 10)+" bytes", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		s.meter.Add(obs.FilesTotal, tenant, 1, "upload", obs.Failed)
		s.fail(w, r, c, err)
		return
	}
	s.meter.Add(obs.FilesTotal, tenant, 1, "upload", obs.OK)
	s.meter.Observe(obs.FileBytes, tenant, float64(f.Size), "upload")
	b := append(jsonString(append([]byte(nil), `{"file":`...), reasonr.FileValue(f.ID, f.Media, f.Size, f.Name)), `,"id":`...)
	b = append(jsonString(b, f.ID), `,"name":`...)
	b = append(jsonString(b, f.Name), `,"media":`...)
	b = append(jsonString(b, f.Media), `,"size":`...)
	b = append(strconv.AppendInt(b, f.Size, 10), '}')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(b)
}

// download is GET /api/files/{id}?tenant=…&t=…: the content by the link a
// query gave (filelink), whoever follows it while it lives; the id alone
// gives nothing, credentials or not.
func (s *Server) download(w http.ResponseWriter, r *http.Request, c *call) {
	id, q := r.PathValue("id"), r.URL.Query()
	tenant := port.Tenant(q.Get("tenant"))
	if s.opts.FileLinks == nil || q.Get("t") == "" || !s.opts.FileLinks.Valid(tenant, id, q.Get("t")) {
		s.meter.Add(obs.FilesTotal, tenant, 1, "download", "refused")
		http.Error(w, "a file is read by the link a query gave, and this one is missing, wrong or expired", http.StatusForbidden)
		return
	}
	start := time.Now()
	body, f, err := s.opts.Files.Open(r.Context(), tenant, id)
	s.meter.Dependency("files", "open", start, err)
	if errors.Is(err, kind.ErrNoFile) {
		s.meter.Add(obs.FilesTotal, tenant, 1, "download", "refused")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.meter.Add(obs.FilesTotal, tenant, 1, "download", obs.Failed)
		s.fail(w, r, c, err)
		return
	}
	s.meter.Add(obs.FilesTotal, tenant, 1, "download", obs.OK)
	s.meter.Observe(obs.FileBytes, tenant, float64(f.Size), "download")
	defer body.Close()
	w.Header().Set("Content-Type", f.Media)
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("Content-Disposition", "inline; filename="+strconv.Quote(f.Name))
	_, _ = io.Copy(w, body)
}
