package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// Live screens over the WebSocket (compiler plan 0049): a browser holds
// six HTTP/1.1 connections to a host for all its tabs, and a live screen's
// event stream would hold one for as long as it is open — the seventh
// screen's requests would wait. So the web runtime watches its screens over
// its one WebSocket:
//
//	→ {"watch":"<id>","path":"/app/{App}/{Screen}?…"}   ← {"watch":"<id>","event":"data"|"patch","data":…}
//	→ {"unwatch":"<id>"}                                 ← {"watch":"<id>","status":<code>} — no stream
//
// The engine runs the screen's own event stream (GET with Accept:
// text/event-stream) with the connection's caller and sends its events.

// errWatchGone stops a watched screen's stream: its connection is gone.
var errWatchGone = errors.New("httpapi: the watching connection is gone")

type watchMessage struct {
	Watch   string `json:"watch"`
	Unwatch string `json:"unwatch"`
	Path    string `json:"path"`
}

// watches are a connection's watched screens, each stopped by its cancel.
type watches struct {
	mu   sync.Mutex
	stop map[string]context.CancelFunc
}

func (w *watches) stopAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, stop := range w.stop {
		stop()
		delete(w.stop, id)
	}
}

// watchMessage handles a client's text frame.
func (s *Server) watchMessage(ctx context.Context, up *http.Request, ws *wsConn, w *watches, p []byte) {
	var m watchMessage
	if json.Unmarshal(p, &m) != nil || s.inner == nil {
		return
	}
	if m.Unwatch != "" {
		w.mu.Lock()
		if stop := w.stop[m.Unwatch]; stop != nil {
			stop()
			delete(w.stop, m.Unwatch)
		}
		w.mu.Unlock()
		return
	}
	if m.Watch == "" {
		return
	}
	u, err := url.Parse(m.Path)
	if err != nil || !strings.HasPrefix(u.Path, "/app/") || u.Host != "" {
		_ = ws.write(opText, watchStatus(m.Watch, http.StatusBadRequest))
		return
	}
	wctx, stop := context.WithCancel(ctx)
	w.mu.Lock()
	if old := w.stop[m.Watch]; old != nil {
		old()
	}
	w.stop[m.Watch] = stop
	w.mu.Unlock()
	go s.watch(wctx, up, ws, m.Watch, u)
}

// watch runs a screen's event stream as the connection's caller and sends
// its events until it ends or is stopped.
func (s *Server) watch(ctx context.Context, up *http.Request, ws *wsConn, id string, u *url.URL) {
	req := up.Clone(ctx)
	req.Method, req.URL, req.RequestURI = http.MethodGet, u, u.RequestURI()
	for _, h := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions"} {
		req.Header.Del(h)
	}
	if req.Header.Get("Authorization") == "" {
		if a := WSCredentials(up.Header); a != "" {
			req.Header.Set("Authorization", a)
		}
	}
	if as := WSActAs(up.Header); as != "" {
		req.Header.Set(ports.ActAsHeader, as)
	}
	req.Header.Set("Accept", "text/event-stream")
	ew := &eventWriter{id: id, ws: ws, header: http.Header{}}
	s.inner.ServeHTTP(ew, req)
	if !ew.streaming() && ctx.Err() == nil {
		_ = ws.write(opText, watchStatus(id, ew.code()))
	}
}

func watchStatus(id string, code int) []byte {
	b, _ := json.Marshal(struct {
		Watch  string `json:"watch"`
		Status int    `json:"status"`
	}{id, code})
	return b
}

// eventWriter is the response of a watched screen's event stream: it sends
// each whole event over the WebSocket as it is written.
type eventWriter struct {
	id     string
	ws     *wsConn
	header http.Header
	status int
	buf    []byte
	failed bool
}

func (e *eventWriter) Header() http.Header { return e.header }

func (e *eventWriter) WriteHeader(code int) {
	if e.status == 0 {
		e.status = code
	}
}

func (e *eventWriter) code() int {
	if e.status == 0 {
		return http.StatusOK
	}
	return e.status
}

func (e *eventWriter) streaming() bool {
	return e.code() == http.StatusOK && strings.HasPrefix(e.header.Get("Content-Type"), "text/event-stream")
}

func (e *eventWriter) Write(p []byte) (int, error) {
	if e.status == 0 {
		e.WriteHeader(http.StatusOK)
	}
	if !e.streaming() {
		return len(p), nil // an answer that is not a stream: its status is sent at the end
	}
	if e.failed {
		return 0, errWatchGone
	}
	e.buf = append(e.buf, p...)
	for {
		i := bytes.Index(e.buf, []byte("\n\n"))
		if i < 0 {
			break
		}
		block := e.buf[:i]
		e.buf = e.buf[i+2:]
		if msg := e.message(block); msg != nil && e.ws.write(opText, msg) != nil {
			e.failed = true
			return 0, errWatchGone // the connection is gone: the stream stops
		}
	}
	return len(p), nil
}

// Flush: the events are sent as they are written.
func (e *eventWriter) Flush() {}

// message is the WebSocket message of an event; nil for a comment.
func (e *eventWriter) message(block []byte) []byte {
	event, data := "message", []byte(nil)
	for _, line := range bytes.Split(block, []byte("\n")) {
		if v, ok := bytes.CutPrefix(line, []byte("event: ")); ok {
			event = string(v)
		} else if v, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
			data = append(data, v...)
		}
	}
	if data == nil {
		return nil
	}
	if !json.Valid(data) {
		data = []byte(strconv.Quote(string(data)))
	}
	b, _ := json.Marshal(struct {
		Watch string          `json:"watch"`
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}{e.id, event, data})
	return b
}
