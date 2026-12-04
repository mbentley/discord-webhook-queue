package alert

import (
	"bytes"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/mbentley/discord-webhook-queue/internal/config"
)

func TestFormatPayloadMultipartIncludesTextListsFiles(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("payload_json", `{"content":"the alert text"}`)
	fw, _ := w.CreateFormFile("file", "graph.png")
	fw.Write(make([]byte, 1234))
	w.Close()

	out := formatPayload(w.FormDataContentType(), buf.Bytes())
	if !strings.Contains(out, `"content": "the alert text"`) {
		t.Errorf("payload_json text missing:\n%s", out)
	}
	if !strings.Contains(out, `filename="graph.png"`) || !strings.Contains(out, "size=1234 bytes") {
		t.Errorf("file not listed:\n%s", out)
	}
}

func TestBuildMessageStripsHeaderInjection(t *testing.T) {
	a := New(&config.Config{SMTPFrom: "a@x", SMTPTo: "b@x"})
	msg := string(a.buildMessage("hello\r\nBcc: evil@x", "body"))
	headers := msg[:strings.Index(msg, "\r\n\r\n")]
	for _, line := range strings.Split(headers, "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), "bcc:") {
			t.Fatalf("header injected:\n%s", headers)
		}
	}
}
