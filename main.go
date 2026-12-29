package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed docs/index.html docs/app.js docs/style.css
var assets embed.FS

type app struct {
	s                            *Store
	ai                           AI
	token, uiOrigin, allowedHost string
	slots                        chan struct{}
}

func equal(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}
func reply(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}
func fail(w http.ResponseWriter, code int, message string) {
	reply(w, code, map[string]string{"error": message})
}
func failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCapacity):
		fail(w, 409, "Workspace has reached its document limit.")
	case errors.Is(err, errQuota):
		fail(w, 429, "Free-mode allowance exhausted. No paid fallback is configured.")
	case errors.Is(err, errMissing):
		fail(w, 404, "Document not found.")
	default:
		fail(w, 503, "Storage or inference unavailable. Try again later.")
	}
}
func (a app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	h.Set("X-Frame-Options", "DENY")
	if a.allowedHost != "" && !strings.EqualFold(r.Host, a.allowedHost) {
		fail(w, 403, "Unexpected host.")
		return
	}
	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet {
			fail(w, 405, "GET required.")
			return
		}
		reply(w, 200, map[string]string{"status": "ok"})
		return
	}
	if r.URL.Path == "/readyz" {
		if r.Method != http.MethodGet {
			fail(w, 405, "GET required.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if a.s.Ready(ctx) != nil {
			fail(w, 503, "Not ready.")
			return
		}
		reply(w, 200, map[string]string{"status": "ok"})
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			fail(w, 405, "GET required.")
			return
		}
		file, mime := "", ""
		switch r.URL.Path {
		case "/":
			file, mime = "index.html", "text/html; charset=utf-8"
		case "/app.js":
			file, mime = "app.js", "text/javascript; charset=utf-8"
		case "/style.css":
			file, mime = "style.css", "text/css; charset=utf-8"
		default:
			http.NotFound(w, r)
			return
		}
		b, err := assets.ReadFile("docs/" + file)
		if err != nil {
			fail(w, 500, "Asset unavailable.")
			return
		}
		h.Set("Content-Type", mime)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "" {
		// A same-origin request has the configured host, while Pages requires
		// one explicitly configured HTTPS origin. No wildcard credentials.
		u, e := url.Parse(origin)
		same := e == nil && u.Host == r.Host && (u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback())
		if origin != a.uiOrigin && !same {
			fail(w, 403, "Origin not allowed.")
			return
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Vary", "Origin")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	}
	if r.Method == http.MethodOptions {
		if origin == "" {
			fail(w, 400, "Origin required.")
			return
		}
		w.WriteHeader(204)
		return
	}
	if a.token != "" && !equal(r.Header.Get("Authorization"), "Bearer "+a.token) {
		fail(w, 401, "Workspace access token required.")
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		fail(w, 503, "Workspace busy.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	switch {
	case r.URL.Path == "/api/status" && r.Method == http.MethodGet:
		usage, err := a.s.Usage(ctx)
		if err != nil {
			failure(w, err)
			return
		}
		reply(w, 200, map[string]any{"mode": a.ai.Profile(), "daily_calls": usage, "limits": map[string]int{"chat": 40, "embed": 60}, "max_documents": maxDocs})
	case r.URL.Path == "/api/documents" && r.Method == http.MethodGet:
		d, err := a.s.List(ctx)
		if err != nil {
			failure(w, err)
			return
		}
		reply(w, 200, map[string]any{"documents": d})
	case r.URL.Path == "/api/documents" && r.Method == http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload+65536)
		reader, err := r.MultipartReader()
		if err != nil {
			fail(w, 400, "Upload one document.")
			return
		}
		part, err := reader.NextPart()
		if err != nil || part.FormName() != "file" {
			fail(w, 400, "Upload one file.")
			return
		}
		name, err := documentName(part.FileName())
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		b, err := io.ReadAll(io.LimitReader(part, maxUpload+1))
		part.Close()
		if err != nil || len(b) == 0 || len(b) > maxUpload {
			fail(w, 413, "File must be between 1 byte and 2 MiB.")
			return
		}
		if extra, e := reader.NextPart(); e != io.EOF {
			if extra != nil {
				extra.Close()
			}
			fail(w, 400, "Send exactly one file.")
			return
		}
		d, reused, err := a.s.Upload(ctx, name, b)
		if err != nil {
			failure(w, err)
			return
		}
		status := 201
		if reused {
			status = 200
		}
		reply(w, status, map[string]any{"document": d, "reused": reused})
	case strings.HasPrefix(r.URL.Path, "/api/documents/") && r.Method == http.MethodDelete:
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/documents/"), 10, 64)
		if err != nil || id <= 0 {
			fail(w, 404, "Document not found.")
			return
		}
		if err = a.s.Delete(ctx, id); err != nil {
			failure(w, err)
			return
		}
		w.WriteHeader(204)
	case r.URL.Path == "/api/ask" && r.Method == http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			fail(w, 413, "Question too large.")
			return
		}
		var in struct {
			IDs      []int64 `json:"document_ids"`
			Question string  `json:"question"`
		}
		if strictJSON(raw, &in) != nil || !validIDs(in.IDs) || strings.TrimSpace(in.Question) == "" || len(in.Question) > 1200 {
			fail(w, 400, "Select documents and enter a question up to 1200 bytes.")
			return
		}
		out, err := (Agent{ai: a.ai, store: a.s}).Ask(ctx, in.IDs, strings.TrimSpace(in.Question))
		if err != nil {
			failure(w, err)
			return
		}
		reply(w, 200, out)
	default:
		fail(w, 404, "Not found.")
	}
}
func config() (listen, dsn, token, uiOrigin, host, mode string, err error) {
	listen = os.Getenv("KP_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
		if p := os.Getenv("PORT"); p != "" {
			listen = "0.0.0.0:" + p
		}
	}
	dsn = os.Getenv("KP_DATABASE_URL")
	token = os.Getenv("KP_ACCESS_TOKEN")
	uiOrigin = os.Getenv("KP_UI_ORIGIN")
	host = os.Getenv("KP_ALLOWED_HOST")
	mode = os.Getenv("KP_AI_MODE")
	if mode == "" {
		mode = "mock"
	}
	ip, port, e := net.SplitHostPort(listen)
	if e != nil || port == "" || dsn == "" {
		err = errors.New("KP_LISTEN and KP_DATABASE_URL are required")
		return
	}
	loop := net.ParseIP(ip) != nil && net.ParseIP(ip).IsLoopback()
	if loop && host == "" {
		host = listen
	}
	if !loop && (len(token) < 24 || host == "") {
		err = errors.New("non-loopback requires KP_ACCESS_TOKEN (24+ bytes) and KP_ALLOWED_HOST")
		return
	}
	if token != "" && len(token) < 24 {
		err = errors.New("access token too short")
		return
	}
	if uiOrigin != "" {
		u, e := url.Parse(uiOrigin)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || len(token) < 24 {
			err = errors.New("Pages origin must be exact HTTPS origin with access token")
			return
		}
	}
	u, e := url.Parse(dsn)
	if e != nil || u.User == nil || u.Hostname() == "" || strings.Contains(u.Hostname(), ",") || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		err = errors.New("invalid database URL")
		return
	}
	query, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		err = errors.New("invalid database options")
		return
	}
	dbip := net.ParseIP(u.Hostname())
	if u.Query().Get("sslmode") != "verify-full" && !(dbip != nil && dbip.IsLoopback() && u.Query().Get("sslmode") == "disable") {
		err = errors.New("non-local database requires sslmode=verify-full")
		return
	}
	// Disallow pgx connection overrides and ambiguous query arguments.
	for k, vs := range query {
		if (k != "sslmode" && k != "sslrootcert") || len(vs) != 1 {
			err = errors.New("unsupported database option")
			return
		}
	}
	if mode != "mock" && mode != "hosted-free" {
		err = errors.New("unknown AI mode")
		return
	}
	if mode == "hosted-free" {
		if os.Getenv("KP_FREE_ACCOUNTS_CONFIRMED") != "true" || len(token) < 24 || os.Getenv("GROQ_API_KEY") == "" || os.Getenv("CLOUDFLARE_API_TOKEN") == "" || !regexp.MustCompile("^[a-fA-F0-9]{32}$").MatchString(os.Getenv("CLOUDFLARE_ACCOUNT_ID")) {
			err = errors.New("hosted-free requires verified free-only accounts, runtime credentials and private access token")
			return
		}
	}
	return
}
func main() {
	listen, dsn, token, origin, host, mode, err := config()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var ai AI = MockAI{}
	profile := ai.Profile()
	if mode == "hosted-free" {
		profile = (&HostedAI{}).Profile()
	}
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	s, err := openStore(startup, dsn, profile)
	cancel()
	if err != nil {
		log.Fatal(err)
	}
	defer s.db.Close()
	if mode == "hosted-free" {
		ai = newHostedAI(os.Getenv("GROQ_API_KEY"), os.Getenv("CLOUDFLARE_API_TOKEN"), os.Getenv("CLOUDFLARE_ACCOUNT_ID"), s)
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		log.Fatal("listen failed")
	}
	done := make(chan struct{})
	go func() { worker(ctx, s, ai); close(done) }()
	server := &http.Server{Handler: app{s: s, ai: ai, token: token, uiOrigin: origin, allowedHost: host, slots: make(chan struct{}, 8)}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 55 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		<-ctx.Done()
		c, cc := context.WithTimeout(context.Background(), 5*time.Second)
		defer cc()
		if server.Shutdown(c) != nil {
			_ = server.Close()
		}
	}()
	log.Print("KnowledgePilot ready (", mode, ")")
	err = server.Serve(l)
	if err != nil && err != http.ErrServerClosed {
		log.Print("server stopped")
	}
	stop()
	<-shutdown
	<-done
}
