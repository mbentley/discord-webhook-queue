package alert

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strings"
	"sync"
	"time"

	"github.com/mbentley/discord-webhook-queue/internal/config"
)

// Alerter tracks Discord failure state and sends SMTP alerts when thresholds are crossed.
type Alerter struct {
	cfg *config.Config

	mu            sync.Mutex
	failing       bool
	failureStart  time.Time
	lastAlertSent time.Time

	// rejections tracks per-webhook rejection email throttling, keyed by webhook ID.
	rejections map[string]*rejectionThrottle
}

// rejectionThrottle limits rejection emails to one per webhook per
// rejectionEmailInterval, counting the rejections that were not emailed.
type rejectionThrottle struct {
	lastSent   time.Time
	suppressed int
}

const (
	// rejectionEmailInterval is the minimum gap between rejection emails for the
	// same webhook, so a deleted webhook that keeps receiving messages can't flood
	// the inbox. Suppressed rejections are reported in the next email.
	rejectionEmailInterval = time.Hour

	// maxEmailPayloadBytes caps how much of a rejected payload is included in the email.
	maxEmailPayloadBytes = 64 * 1024
)

// Rejection describes a message Discord permanently refused.
type Rejection struct {
	MessageID     int64
	Method        string // POST (send message) or PATCH (modify webhook)
	WebhookID     string
	ReceivedAt    time.Time
	ContentType   string
	Payload       []byte
	Error         string
	Part, Parts   int // position within a split message; Parts is 1 if not split
	TotalRejected int // rejected messages currently stored, including this one
}

// New creates a new Alerter.
func New(cfg *config.Config) *Alerter {
	return &Alerter{cfg: cfg, rejections: make(map[string]*rejectionThrottle)}
}

// NotifyUnhealthy is called by the delivery engine when it enters probing mode.
// failureStart is the time the first failure occurred.
func (a *Alerter) NotifyUnhealthy(failureStart time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.failing {
		a.failing = true
		a.failureStart = failureStart
		a.lastAlertSent = time.Time{} // reset so this new outage triggers its own alert
	}
}

// NotifyHealthy is called by the delivery engine when delivery recovers.
// Resets outage state so the next failure is treated as a new incident.
func (a *Alerter) NotifyHealthy() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failing = false
	a.failureStart = time.Time{}
	a.lastAlertSent = time.Time{}
}

// Check evaluates whether an alert email should be sent and sends it if so.
// Should be called by the delivery engine after each failed delivery attempt.
func (a *Alerter) Check(queueDepth int) {
	if !a.cfg.SMTPEnabled() {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.failing {
		return
	}

	now := time.Now()
	failureDuration := now.Sub(a.failureStart)

	if failureDuration < a.cfg.FailureAlertThreshold() {
		return
	}

	// Send if: no alert yet for this outage, or 24h have passed since the last one.
	if !a.lastAlertSent.IsZero() && now.Sub(a.lastAlertSent) < a.cfg.RepeatAlertInterval() {
		return
	}

	if err := a.sendEmail(failureDuration, queueDepth); err != nil {
		slog.Error("failed to send SMTP alert", "err", err)
		return
	}

	a.lastAlertSent = now
	slog.Info("SMTP alert sent", "failure_duration", failureDuration.Round(time.Second))
}

func (a *Alerter) sendEmail(failureDuration time.Duration, queueDepth int) error {
	_, port, err := net.SplitHostPort(a.cfg.ListenAddr)
	if err != nil || port == "" {
		port = "8080"
	}
	statusURL := fmt.Sprintf("http://%s:%s/status", a.cfg.AlertHostLabel, port)

	subject := fmt.Sprintf("[discord-webhook-queue] %s: Discord delivery failing for %s",
		a.cfg.AlertHostLabel,
		failureDuration.Round(time.Second),
	)

	msg := a.buildMessage(subject,
		fmt.Sprintf(
			"discord-webhook-queue on %s has been unable to deliver messages to Discord.\r\n"+
				"\r\n"+
				"Failure duration : %s\r\n"+
				"Pending messages : %d\r\n"+
				"\r\n"+
				"Check queue status at: %s\r\n",
			a.cfg.AlertHostLabel,
			failureDuration.Round(time.Second),
			queueDepth,
			statusURL,
		),
	)

	return a.dispatch(msg)
}

// NotifyRejected emails an alert that Discord permanently rejected a message.
// Sending happens in the background so a slow or unreachable SMTP server never
// stalls delivery. Emails are throttled to one per webhook per
// rejectionEmailInterval; rejections in between are counted and reported in the
// next email for that webhook.
func (a *Alerter) NotifyRejected(r Rejection) {
	if !a.cfg.SMTPEnabled() {
		return
	}

	a.mu.Lock()
	st, ok := a.rejections[r.WebhookID]
	if !ok {
		st = &rejectionThrottle{}
		a.rejections[r.WebhookID] = st
	}
	now := time.Now()
	if !st.lastSent.IsZero() && now.Sub(st.lastSent) < rejectionEmailInterval {
		st.suppressed++
		suppressed := st.suppressed
		a.mu.Unlock()
		slog.Info("rejection email suppressed (one per webhook per hour)",
			"id", r.MessageID,
			"webhook_id", r.WebhookID,
			"suppressed_since_last_email", suppressed,
		)
		return
	}
	suppressed := st.suppressed
	st.suppressed = 0
	st.lastSent = now
	a.mu.Unlock()

	go func() {
		if err := a.dispatch(a.rejectionMessage(r, suppressed)); err != nil {
			slog.Error("failed to send rejection email", "id", r.MessageID, "err", err)
			// Allow the next rejection for this webhook to try again, and carry the
			// count forward so the missed ones are still reported.
			a.mu.Lock()
			if st.lastSent.Equal(now) {
				st.lastSent = time.Time{}
				st.suppressed += suppressed + 1
			}
			a.mu.Unlock()
			return
		}
		slog.Info("rejection email sent", "id", r.MessageID, "webhook_id", r.WebhookID)
	}()
}

func (a *Alerter) rejectionMessage(r Rejection, suppressed int) []byte {
	_, port, err := net.SplitHostPort(a.cfg.ListenAddr)
	if err != nil || port == "" {
		port = "8080"
	}
	queueURL := fmt.Sprintf("http://%s:%s/queue", a.cfg.AlertHostLabel, port)

	subject := fmt.Sprintf("[discord-webhook-queue] %s: message %d rejected by Discord",
		a.cfg.AlertHostLabel, r.MessageID)

	var b strings.Builder
	fmt.Fprintf(&b, "Discord permanently rejected a message queued on %s.\r\n", a.cfg.AlertHostLabel)
	b.WriteString("It will NOT be retried. It is kept in the queue with status \"rejected\".\r\n\r\n")
	fmt.Fprintf(&b, "Message ID       : %d\r\n", r.MessageID)
	fmt.Fprintf(&b, "Webhook ID       : %s\r\n", r.WebhookID)
	if r.Method != "" && r.Method != "POST" {
		fmt.Fprintf(&b, "Request          : %s (modify webhook settings, not a chat message)\r\n", r.Method)
	}
	if r.Parts > 1 {
		fmt.Fprintf(&b, "Part             : %d of %d (an oversized message was split; the other parts are delivered independently)\r\n", r.Part, r.Parts)
	}
	fmt.Fprintf(&b, "Received at      : %s\r\n", r.ReceivedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Content type     : %s\r\n", r.ContentType)
	fmt.Fprintf(&b, "Payload size     : %d bytes\r\n", len(r.Payload))
	fmt.Fprintf(&b, "Discord response : %s\r\n", r.Error)
	fmt.Fprintf(&b, "Rejected stored  : %d\r\n", r.TotalRejected)
	if suppressed > 0 {
		fmt.Fprintf(&b, "\r\n%d other message(s) to this webhook were rejected since the last email\r\n"+
			"and were not emailed individually. See the queue for details.\r\n", suppressed)
	}
	fmt.Fprintf(&b, "\r\nQueue: %s\r\n", queueURL)
	fmt.Fprintf(&b, "Remove it with: DELETE /queue/%d\r\n", r.MessageID)

	b.WriteString("\r\n---- Payload ----\r\n")
	b.WriteString(formatPayload(r.ContentType, r.Payload))
	b.WriteString("\r\n")

	return a.buildMessage(subject, b.String())
}

// formatPayload renders a rejected payload for the email body, truncated at
// maxEmailPayloadBytes. JSON is pretty-printed. For multipart/form-data the
// text fields (e.g. payload_json) are included and file parts are listed by
// name and size. Other types are described rather than included.
func formatPayload(contentType string, payload []byte) string {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	var out string
	switch mediaType {
	case "", "application/json":
		out = prettyJSON(payload)
	case "multipart/form-data":
		out = formatMultipart(params["boundary"], payload)
	default:
		out = fmt.Sprintf("(%s payload not included; retrieve message from the database if needed)", mediaType)
	}
	if len(out) > maxEmailPayloadBytes {
		return string(bytes.ToValidUTF8([]byte(out[:maxEmailPayloadBytes]), nil)) +
			fmt.Sprintf("\r\n... (truncated; %d bytes total)", len(out))
	}
	return out
}

func prettyJSON(b []byte) string {
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		return string(b)
	}
	return out.String()
}

func formatMultipart(boundary string, payload []byte) string {
	if boundary == "" {
		return "(multipart payload without boundary; retrieve message from the database if needed)"
	}
	var b strings.Builder
	mr := multipart.NewReader(bytes.NewReader(payload), boundary)
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fmt.Fprintf(&b, "(could not parse remaining multipart data: %v)\r\n", err)
			break
		}
		data, _ := io.ReadAll(p)
		if p.FileName() != "" {
			fmt.Fprintf(&b, "[file] field=%q filename=%q type=%q size=%d bytes (not included)\r\n",
				p.FormName(), p.FileName(), p.Header.Get("Content-Type"), len(data))
			continue
		}
		fmt.Fprintf(&b, "[field] %s:\r\n%s\r\n", p.FormName(), prettyJSON(data))
	}
	return b.String()
}

// SendTest sends a test alert email to verify SMTP configuration. Returns an
// error if SMTP is not configured or if the send fails.
func (a *Alerter) SendTest() error {
	if !a.cfg.SMTPEnabled() {
		return fmt.Errorf("SMTP not configured")
	}

	subject := fmt.Sprintf("[discord-webhook-queue] %s: TEST alert email", a.cfg.AlertHostLabel)

	msg := a.buildMessage(subject,
		fmt.Sprintf(
			"This is a TEST alert from discord-webhook-queue on %s.\r\n"+
				"\r\n"+
				"If you received this, your SMTP configuration is working correctly.\r\n"+
				"\r\n"+
				"Failure duration : N/A (test)\r\n"+
				"Pending messages : 0\r\n",
			a.cfg.AlertHostLabel,
		),
	)

	return a.dispatch(msg)
}

// buildMessage assembles a plain-text email. The body is quoted-printable
// encoded so long lines (e.g. a rejected 2000-character message) stay within
// SMTP's 998-character line limit. CR/LF are stripped from the subject to
// prevent header injection via sender-controlled values such as webhook IDs.
func (a *Alerter) buildMessage(subject, bodyText string) []byte {
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)

	var body bytes.Buffer
	qp := quotedprintable.NewWriter(&body)
	qp.Write([]byte(bodyText))
	qp.Close()

	return []byte(fmt.Sprintf(
		"Subject: %s\r\n"+
			"From: %s\r\n"+
			"To: %s\r\n"+
			"MIME-Version: 1.0\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n"+
			"Content-Transfer-Encoding: quoted-printable\r\n"+
			"\r\n"+
			"%s",
		mime.QEncoding.Encode("utf-8", subject),
		a.cfg.SMTPFrom,
		a.cfg.SMTPTo,
		body.String(),
	))
}

func (a *Alerter) dispatch(msg []byte) error {
	addr := fmt.Sprintf("%s:%d", a.cfg.SMTPHost, a.cfg.SMTPPort)

	var auth smtp.Auth
	if a.cfg.SMTPUsername != "" {
		auth = smtp.PlainAuth("", a.cfg.SMTPUsername, a.cfg.SMTPPassword, a.cfg.SMTPHost)
	}

	if a.cfg.SMTPStartTLS {
		return sendWithStartTLS(addr, a.cfg.SMTPHost, auth, a.cfg.SMTPFrom, a.cfg.SMTPTo, msg)
	}

	return smtp.SendMail(addr, auth, a.cfg.SMTPFrom, []string{a.cfg.SMTPTo}, msg)
}

func sendWithStartTLS(addr, host string, auth smtp.Auth, from, to string, body []byte) error {
	c, err := smtp.Dial(addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host}); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
	}

	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := c.Mail(from); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("smtp RCPT TO: %w", err)
	}

	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}

	return c.Quit()
}
