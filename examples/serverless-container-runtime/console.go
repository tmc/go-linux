package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

//go:embed console.html
var consolePage []byte

// server routes a request by its host: http://ID.localhost:PORT/ is the
// app of space ID, and any other host is the console, where apps are
// asked for and watched.
type server struct {
	rt      *runtime
	builder *builder
	domain  string
	console *http.ServeMux
}

func newServer(rt *runtime, b *builder, domain string) *server {
	srv := &server{rt: rt, builder: b, domain: domain, console: http.NewServeMux()}
	srv.console.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := w.Write(consolePage); err != nil {
			log.Printf("console: %v", err)
		}
	})
	srv.console.HandleFunc("GET /api/spaces", srv.listSpaces)
	srv.console.HandleFunc("POST /api/spaces", srv.createSpace)
	srv.console.HandleFunc("POST /api/spaces/{id}/changes", srv.changeSpace)
	srv.console.HandleFunc("POST /api/spaces/{id}/build", srv.buildAgain)
	return srv
}

func (srv *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if id, ok := spaceID(r.Host, srv.domain); ok {
		s, ok := srv.rt.space(id)
		if !ok {
			http.Error(w, "no such app", http.StatusNotFound)
			return
		}
		s.ServeHTTP(w, r)
		return
	}
	srv.console.ServeHTTP(w, r)
}

// spaceID is the space a request's Host names (RFC 9110's host and
// optional port): ID.domain.
func spaceID(hostPort, domain string) (string, bool) {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		host = hostPort // no port
	}
	id, ok := strings.CutSuffix(strings.ToLower(host), "."+domain)
	if !ok || id == "" || strings.Contains(id, ".") {
		return "", false
	}
	return id, true
}

type spaceView struct {
	ID      string      `json:"id"`
	URL     string      `json:"url"`
	Request string      `json:"request"`
	Changes []string    `json:"changes"`
	Created time.Time   `json:"created"`
	Status  spaceStatus `json:"status"`
}

func (srv *server) listSpaces(w http.ResponseWriter, r *http.Request) {
	port := ""
	if _, p, err := net.SplitHostPort(r.Host); err == nil {
		port = ":" + p
	}
	views := []spaceView{}
	running := 0
	for _, s := range srv.rt.list() {
		v := spaceView{
			ID: s.id, URL: "http://" + s.id + "." + srv.domain + port + "/",
			Request: s.request, Changes: s.changes(), Created: s.created, Status: s.statusNow(),
		}
		if v.Status.Running {
			running++
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"running": running, "spaces": views})
}

func (srv *server) createSpace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Request string `json:"request"`
	}
	if err := decodeJSON(w, r, &in); err != nil || strings.TrimSpace(in.Request) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say what app to build"})
		return
	}
	s, err := srv.rt.create(strings.TrimSpace(in.Request))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := srv.builder.enqueue(s, ""); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": s.id})
}

func (srv *server) changeSpace(w http.ResponseWriter, r *http.Request) {
	s, ok := srv.rt.space(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such app"})
		return
	}
	var in struct {
		Change string `json:"change"`
	}
	if err := decodeJSON(w, r, &in); err != nil || strings.TrimSpace(in.Change) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say what to change"})
		return
	}
	built := s.statusNow().Generation > 0
	if !built {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the app has not been built yet"})
		return
	}
	if err := srv.builder.enqueue(s, strings.TrimSpace(in.Change)); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": s.id})
}

// buildAgain builds an app whose first build failed.
func (srv *server) buildAgain(w http.ResponseWriter, r *http.Request) {
	s, ok := srv.rt.space(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such app"})
		return
	}
	var in struct{}
	if err := decodeJSON(w, r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	built := s.statusNow().Generation > 0
	if built {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the app is built: ask for a change instead"})
		return
	}
	if err := srv.builder.enqueue(s, ""); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": s.id})
}

// decodeJSON reads a request's JSON body. It takes only a body sent as
// application/json, which a page of another site cannot send without
// asking first (CORS), and the console answers no such question.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return errors.New("the body is not application/json")
	}
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("console: %v", err)
	}
}
