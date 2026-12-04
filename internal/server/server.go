package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/mbentley/discord-webhook-queue/internal/alert"
	"github.com/mbentley/discord-webhook-queue/internal/config"
	"github.com/mbentley/discord-webhook-queue/internal/delivery"
	"github.com/mbentley/discord-webhook-queue/internal/split"
	"github.com/mbentley/discord-webhook-queue/internal/store"
)

// Server is the HTTP server exposing the ingest, status, and metrics endpoints.
type Server struct {
	cfg     *config.Config
	store   *store.Store
	engine  *delivery.Engine
	alerter *alert.Alerter
	http    *http.Server
}

// New creates and configures the HTTP server. Call ListenAndServe to start it.
func New(cfg *config.Config, s *store.Store, e *delivery.Engine, a *alert.Alerter) *Server {
	srv := &Server{cfg: cfg, store: s, engine: e, alerter: a}

	mux := http.NewServeMux()

	// Root info page and static assets — no auth, reveal nothing sensitive.
	mux.HandleFunc("GET /", srv.handleRoot)
	mux.HandleFunc("GET /favicon.svg", srv.handleFavicon)
	mux.HandleFunc("GET /favicon.ico", srv.handleFavicon)

	// Ingest endpoints are NEVER auth-gated: senders (discord.sh, Grafana, etc.)
	// cannot inject custom headers, so requiring a token here would break them.
	// POST executes the webhook (sends a message); PATCH modifies the webhook's
	// default name/avatar (discord.sh --modify). Both are queued in order.
	mux.HandleFunc("POST /webhooks/{id}/{token}", srv.handleIngest)
	mux.HandleFunc("PATCH /webhooks/{id}/{token}", srv.handleIngest)

	// Status, metrics, alert-test, and queue management endpoints honour the optional auth token.
	if cfg.AuthToken != "" {
		mux.Handle("GET /metrics", srv.authMiddleware(promhttp.Handler()))
		mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
			srv.authMiddleware(http.HandlerFunc(srv.handleStatus)).ServeHTTP(w, r)
		})
		mux.HandleFunc("POST /alert/test", func(w http.ResponseWriter, r *http.Request) {
			srv.authMiddleware(http.HandlerFunc(srv.handleAlertTest)).ServeHTTP(w, r)
		})
		mux.HandleFunc("GET /queue", func(w http.ResponseWriter, r *http.Request) {
			srv.authMiddleware(http.HandlerFunc(srv.handleListQueue)).ServeHTTP(w, r)
		})
		mux.HandleFunc("DELETE /queue/{id}", func(w http.ResponseWriter, r *http.Request) {
			srv.authMiddleware(http.HandlerFunc(srv.handleDeleteMessage)).ServeHTTP(w, r)
		})
		mux.HandleFunc("DELETE /queue", func(w http.ResponseWriter, r *http.Request) {
			srv.authMiddleware(http.HandlerFunc(srv.handleClearQueue)).ServeHTTP(w, r)
		})
	} else {
		mux.Handle("GET /metrics", promhttp.Handler())
		mux.HandleFunc("GET /status", srv.handleStatus)
		mux.HandleFunc("POST /alert/test", srv.handleAlertTest)
		mux.HandleFunc("GET /queue", srv.handleListQueue)
		mux.HandleFunc("DELETE /queue/{id}", srv.handleDeleteMessage)
		mux.HandleFunc("DELETE /queue", srv.handleClearQueue)
	}

	srv.http = &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: loggingMiddleware(mux),
		// Generous read timeout to accommodate large multipart uploads (e.g. Grafana images).
		ReadTimeout:  60 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	return srv
}

// ListenAndServe starts the HTTP server. It returns http.ErrServerClosed on graceful shutdown.
// It uses a custom listener that strips non-standard Expect headers from incoming requests
// before Go's HTTP server processes them (e.g. discord.sh sends "Expect: application/json"
// which would otherwise cause Go to return 417 before the handler is invoked).
func (s *Server) ListenAndServe() error {
	l, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	slog.Info("HTTP server listening", "addr", s.cfg.ListenAddr)
	return s.http.Serve(&expectStrippingListener{l})
}

// expectStrippingListener wraps a net.Listener so that each accepted connection
// has non-standard Expect headers removed before Go's HTTP parser sees them.
type expectStrippingListener struct{ net.Listener }

func (l *expectStrippingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go stripExpectHeader(conn, pw)
	return &pipeConn{Conn: conn, r: pr}, nil
}

// stripExpectHeader reads the HTTP request headers from src, drops any Expect
// header whose value is not "100-continue", then pipes the rest through to dst.
func stripExpectHeader(src net.Conn, dst *io.PipeWriter) {
	br := bufio.NewReader(src)
	var hdr bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			dst.CloseWithError(err)
			return
		}
		// Blank line = end of headers.
		if line == "\r\n" || line == "\n" {
			hdr.WriteString(line)
			break
		}
		// Drop non-standard Expect values — only "100-continue" is valid.
		if strings.HasPrefix(strings.ToLower(line), "expect:") {
			val := strings.TrimSpace(line[len("expect:"):])
			if strings.EqualFold(val, "100-continue") {
				hdr.WriteString(line)
			}
			continue
		}
		hdr.WriteString(line)
	}
	if _, err := dst.Write(hdr.Bytes()); err != nil {
		dst.CloseWithError(err)
		return
	}
	io.Copy(dst, br)
	dst.Close()
}

// pipeConn overlays a net.Conn with a separate reader. HTTP responses are written
// directly to the underlying Conn; HTTP requests are read from the pre-processed pipe.
type pipeConn struct {
	net.Conn
	r io.Reader
}

func (c *pipeConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// responseRecorder wraps http.ResponseWriter to capture the status code.
type responseRecorder struct {
	http.ResponseWriter
	status int
}

func (rr *responseRecorder) WriteHeader(code int) {
	rr.status = code
	rr.ResponseWriter.WriteHeader(code)
}

// loggingMiddleware logs each HTTP request (before) and response (after) with
// method, path, status, duration, and remote addr.
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.Info("http request",
			"method", r.Method,
			"path", redactPath(r.URL.Path),
			"remote_addr", r.RemoteAddr,
		)
		start := time.Now()
		rr := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rr, r)
		slog.Info("http response",
			"status", rr.status,
			"duration", time.Since(start),
		)
	})
}

// redactPath hides the webhook token in ingest paths so it never reaches the
// logs: /webhooks/{id}/{token} becomes /webhooks/{id}/<redacted>. The webhook
// ID is kept since it is useful for correlating log lines and is not a secret.
func redactPath(p string) string {
	const prefix = "/webhooks/"
	if rest, ok := strings.CutPrefix(p, prefix); ok {
		if id, _, found := strings.Cut(rest, "/"); found {
			return prefix + id + "/<redacted>"
		}
	}
	return p
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.http.Shutdown(ctx)
}

// authMiddleware rejects requests that do not carry the configured static token.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(s.cfg.AuthHeader) != s.cfg.AuthToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleIngest accepts a Discord webhook request (POST to send a message, PATCH
// to modify the webhook), stores it in the queue, and returns 204 No Content.
// Only POSTs are split: a PATCH carries webhook settings, not message text.
func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	webhookID := r.PathValue("id")
	webhookToken := r.PathValue("token")

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Error("failed to read ingest request body", "err", err)
		http.Error(w, `{"error":"failed to read body"}`, http.StatusInternalServerError)
		return
	}

	// Preserve the full Content-Type header — multipart payloads embed the
	// boundary in it, which is required to replay the request to Discord.
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}

	// Preserve the query string (thread_id, wait, with_components) so it can be
	// forwarded to Discord unchanged.
	query := r.URL.RawQuery

	payloads := []store.Payload{{ContentType: contentType, Body: body}}
	if s.cfg.SplitOversizedMessages && r.Method == http.MethodPost {
		payloads = splitPayload(webhookID, contentType, body)
	}

	ids, err := s.store.Enqueue(r.Method, webhookID, webhookToken, query, payloads)
	if err != nil {
		slog.Error("failed to enqueue message", "err", err)
		http.Error(w, `{"error":"failed to enqueue"}`, http.StatusInternalServerError)
		return
	}

	logAttrs := []any{
		"id", ids[0],
		"webhook_id", webhookID,
		"content_type", contentType,
		"bytes", len(body),
	}
	if r.Method != http.MethodPost {
		logAttrs = append(logAttrs, "method", r.Method)
	}
	if query != "" {
		logAttrs = append(logAttrs, "query", query)
	}
	if len(ids) > 1 {
		logAttrs = append(logAttrs, "parts", len(ids), "last_id", ids[len(ids)-1])
		slog.Warn("oversized message split into multiple parts", logAttrs...)
	} else {
		slog.Info("message enqueued", logAttrs...)
	}
	w.WriteHeader(http.StatusNoContent)
}

// splitPayload splits a payload that exceeds Discord's length limits. It never
// loses the message: if splitting isn't possible, or the splitter panics, the
// original payload is returned unchanged.
func splitPayload(webhookID, contentType string, body []byte) (payloads []store.Payload) {
	original := []store.Payload{{ContentType: contentType, Body: body}}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("message splitter panicked; enqueuing original payload unchanged",
				"webhook_id", webhookID, "panic", r)
			payloads = original
		}
	}()

	parts, err := split.Split(contentType, body)
	if err != nil {
		slog.Warn("message exceeds Discord limits but was not split; Discord will likely reject it",
			"webhook_id", webhookID, "reason", err)
	}
	payloads = make([]store.Payload, len(parts))
	for i, p := range parts {
		payloads[i] = store.Payload{ContentType: p.ContentType, Body: p.Body}
	}
	return payloads
}

// statusResponse is the JSON shape returned by GET /status.
type statusResponse struct {
	State         string     `json:"state"`
	QueueDepth    int        `json:"queue_depth"`
	RejectedCount int        `json:"rejected_count"`
	LastFailureAt *time.Time `json:"last_failure_at"`
}

// handleRoot serves the interactive UI page.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, renderUI(s.cfg.AuthHeader))
}

// handleFavicon serves the SVG favicon for both /favicon.svg and /favicon.ico.
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprint(w, faviconSVG)
}

// handleAlertTest sends a test alert email and returns the result as JSON.
func (s *Server) handleAlertTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := s.alerter.SendTest(); err != nil {
		if err.Error() == "SMTP not configured" {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"error":"SMTP not configured"}`)
			return
		}
		slog.Error("alert test failed", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":%q}`, err.Error())
		return
	}
	slog.Info("test alert email sent")
	fmt.Fprintf(w, `{"ok":true}`)
}

// handleListQueue returns all queued messages as a JSON array, omitting sensitive fields.
func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListQueue()
	if err != nil {
		slog.Error("failed to list queue", "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to list queue"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// handleDeleteMessage removes a single queued message by ID.
// Returns 204 on success, 404 if not found or currently in_flight, 400 if the ID is not an integer.
func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"id must be an integer"}`))
		return
	}

	deleted, err := s.store.Delete(id)
	if err != nil {
		slog.Error("failed to delete message", "id", id, "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to delete message"}`))
		return
	}
	if !deleted {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"message not found or currently in_flight"}`))
		return
	}

	slog.Info("message deleted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

// handleClearQueue removes all queued messages that are not currently in_flight.
// Returns 200 with a JSON body containing the number of messages removed.
func (s *Server) handleClearQueue(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.DeleteAllPending(r.Context())
	if err != nil {
		slog.Error("failed to clear queue", "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to clear queue"}`))
		return
	}

	slog.Info("queue cleared", "deleted", n)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"deleted":%d}`, n)
}

// handleStatus returns the current daemon state as JSON. Always 200.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	engineStatus := s.engine.Status()

	depth, err := s.store.QueueDepth()
	if err != nil {
		slog.Error("failed to get queue depth for status", "err", err)
		depth = -1
	}

	rejected, err := s.store.RejectedCount()
	if err != nil {
		slog.Error("failed to get rejected count for status", "err", err)
		rejected = -1
	}

	resp := statusResponse{
		State:         engineStatus.State,
		QueueDepth:    depth,
		RejectedCount: rejected,
		LastFailureAt: engineStatus.LastFailureAt,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}
