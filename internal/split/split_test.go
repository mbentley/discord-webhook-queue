package split

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
	"testing"
	"unicode/utf8"
)

// ---- independent validation helpers (deliberately not reusing split.go) ----

type tField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline *bool  `json:"inline"`
}

type tEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Color       *int   `json:"color"`
	Author      *struct {
		Name string `json:"name"`
	} `json:"author"`
	Footer *struct {
		Text string `json:"text"`
	} `json:"footer"`
	Image     json.RawMessage `json:"image"`
	Timestamp string          `json:"timestamp"`
	Fields    []tField        `json:"fields"`
}

type tMsg struct {
	Content  string          `json:"content"`
	Username string          `json:"username"`
	TTS      bool            `json:"tts"`
	Embeds   []tEmbed        `json:"embeds"`
	Poll     json.RawMessage `json:"poll"`
}

func cp(s string) int { return utf8.RuneCountInString(strings.TrimSpace(s)) }

// checkPart decodes a JSON part and fails the test if it violates any Discord limit.
func checkPart(t *testing.T, body []byte) tMsg {
	t.Helper()
	var m tMsg
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("part is not valid JSON: %v\n%s", err, body)
	}
	if cp(m.Content) > 2000 {
		t.Errorf("content is %d code points", cp(m.Content))
	}
	if len(m.Embeds) > 10 {
		t.Errorf("%d embeds in one message", len(m.Embeds))
	}
	if strings.TrimSpace(m.Content) == "" && len(m.Embeds) == 0 && m.Poll == nil {
		t.Errorf("part is empty: %s", body)
	}
	total := 0
	for i, e := range m.Embeds {
		n := cp(e.Title) + cp(e.Description)
		if cp(e.Title) > 256 {
			t.Errorf("embed %d title %d", i, cp(e.Title))
		}
		if cp(e.Description) > 4096 {
			t.Errorf("embed %d description %d", i, cp(e.Description))
		}
		if e.Author != nil {
			if cp(e.Author.Name) > 256 {
				t.Errorf("embed %d author name %d", i, cp(e.Author.Name))
			}
			n += cp(e.Author.Name)
		}
		if e.Footer != nil {
			if cp(e.Footer.Text) > 2048 {
				t.Errorf("embed %d footer %d", i, cp(e.Footer.Text))
			}
			n += cp(e.Footer.Text)
		}
		if len(e.Fields) > 25 {
			t.Errorf("embed %d has %d fields", i, len(e.Fields))
		}
		for j, f := range e.Fields {
			if cp(f.Name) > 256 || cp(f.Value) > 1024 {
				t.Errorf("embed %d field %d name %d value %d", i, j, cp(f.Name), cp(f.Value))
			}
			if cp(f.Name) == 0 || cp(f.Value) == 0 {
				t.Errorf("embed %d field %d has empty name or value", i, j)
			}
			n += cp(f.Name) + cp(f.Value)
		}
		total += n
	}
	if total > 6000 {
		t.Errorf("embed total %d", total)
	}
	return m
}

func checkAll(t *testing.T, parts []Part) []tMsg {
	t.Helper()
	var msgs []tMsg
	for _, p := range parts {
		msgs = append(msgs, checkPart(t, p.Body))
	}
	return msgs
}

// norm strips everything the splitter may add or remove at cut points
// (whitespace, fences, ellipses, zero-width names) so text can be compared.
func norm(s string) string {
	s = strings.ReplaceAll(s, zeroWidthSpace, "")
	s = strings.ReplaceAll(s, "…", "")
	s = strings.ReplaceAll(s, "`", "")
	return strings.Join(strings.Fields(s), "")
}

// isSubsequence reports whether want appears in got in order, allowing extra
// runes in got (e.g. a reopened code block repeats its language tag).
func isSubsequence(want, got string) bool {
	g := []rune(got)
	j := 0
	for _, r := range want {
		for j < len(g) && g[j] != r {
			j++
		}
		if j == len(g) {
			return false
		}
		j++
	}
	return true
}

func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustSplit(t *testing.T, body []byte) []Part {
	t.Helper()
	parts, err := Split("application/json", body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return parts
}

func lines(n int, prefix string) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		b.WriteString(prefix)
		b.WriteString(strings.Repeat("word ", 10))
		b.WriteString("\n")
	}
	return b.String()
}

// ---- tests ----

func TestWithinLimitsReturnsOriginalBytes(t *testing.T) {
	body := []byte(`{ "content" : "hello <@123>",   "username":"x", "embeds":[{"title":"t"}] }`)
	parts := mustSplit(t, body)
	if len(parts) != 1 || !bytes.Equal(parts[0].Body, body) || parts[0].ContentType != "application/json" {
		t.Fatalf("expected original payload unchanged, got %d parts: %s", len(parts), parts[0].Body)
	}
}

func TestUnparseableReturnedUnchanged(t *testing.T) {
	for _, body := range []string{
		`not json`,
		`{"content": "unterminated`,
		`["array"]`,
		`{"content": 5}`,
		`{"content": "` + strings.Repeat("a", 3000) + `", "embeds": "nope"}`,
		`{"content": "` + strings.Repeat("a", 3000) + `", "embeds": [{"fields": "nope"}]}`,
	} {
		parts, err := Split("application/json", []byte(body))
		if err != nil || len(parts) != 1 || string(parts[0].Body) != body {
			t.Errorf("expected unchanged for %.40q, got %d parts err=%v", body, len(parts), err)
		}
	}
}

func TestNonJSONContentTypeUnchanged(t *testing.T) {
	body := []byte(strings.Repeat("a", 5000))
	parts, err := Split("text/plain", body)
	if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].Body, body) {
		t.Fatal("expected unchanged")
	}
}

func TestContentSplitPreservesTextAndCopiesFields(t *testing.T) {
	content := lines(5000, "line ")
	body := jsonBody(t, map[string]any{
		"content": content, "username": "bot", "tts": true, "avatar_url": "https://x/y.png", "wait": true,
	})
	parts := mustSplit(t, body)
	if len(parts) != 3 {
		t.Fatalf("expected 3 parts, got %d", len(parts))
	}
	msgs := checkAll(t, parts)
	var joined string
	for i, m := range msgs {
		if m.Username != "bot" || !m.TTS {
			t.Errorf("part %d missing copied username/tts", i)
		}
		var raw map[string]json.RawMessage
		json.Unmarshal(parts[i].Body, &raw)
		if string(raw["avatar_url"]) != `"https://x/y.png"` || string(raw["wait"]) != "true" {
			t.Errorf("part %d missing avatar_url/wait: %s", i, parts[i].Body)
		}
		if strings.HasSuffix(m.Content, " ") || strings.Contains(m.Content, "wo\n") {
			t.Errorf("part %d cut mid-word or not trimmed", i)
		}
		joined += m.Content + "\n"
	}
	if norm(joined) != norm(content) {
		t.Fatal("content text not preserved")
	}
}

func TestTrailingWhitespaceNotCounted(t *testing.T) {
	body := jsonBody(t, map[string]any{"content": "  \n" + strings.Repeat("b", 2000) + "\n\n   \n"})
	if parts := mustSplit(t, body); len(parts) != 1 || !bytes.Equal(parts[0].Body, body) {
		t.Fatal("2000 code points plus surrounding whitespace should not be split")
	}
}

func TestCountsCodePointsNotBytes(t *testing.T) {
	if parts := mustSplit(t, jsonBody(t, map[string]any{"content": strings.Repeat("😀", 2000)})); len(parts) != 1 {
		t.Fatalf("2000 emoji should fit, got %d parts", len(parts))
	}
	parts := mustSplit(t, jsonBody(t, map[string]any{"content": strings.Repeat("😀", 2001)}))
	if len(parts) != 2 {
		t.Fatalf("2001 emoji should split into 2, got %d", len(parts))
	}
	msgs := checkAll(t, parts)
	if cp(msgs[0].Content)+cp(msgs[1].Content) != 2001 {
		t.Fatal("emoji lost")
	}
}

func TestHardCutWithoutWhitespace(t *testing.T) {
	parts := mustSplit(t, jsonBody(t, map[string]any{"content": strings.Repeat("a", 4500)}))
	msgs := checkAll(t, parts)
	if len(msgs) != 3 || cp(msgs[0].Content) != 2000 || cp(msgs[1].Content) != 2000 || cp(msgs[2].Content) != 500 {
		t.Fatalf("unexpected hard-cut sizes")
	}
}

func TestPrefersParagraphBreak(t *testing.T) {
	para1 := strings.Repeat("alpha beta\n", 150) // ~1650 chars
	para2 := strings.Repeat("gamma delta ", 100)
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"content": para1 + "\n" + para2})))
	if strings.TrimSpace(msgs[0].Content) != strings.TrimSpace(para1) {
		t.Fatalf("expected first part to end at the paragraph break, got %d chars", cp(msgs[0].Content))
	}
}

func TestCodeBlockClosedAndReopened(t *testing.T) {
	code := ""
	for i := 0; len(code) < 3500; i++ {
		code += "    fmt.Println(\"line\")\n"
	}
	content := "Here is the log:\n```go\n" + code + "```\nend of message"
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"content": content})))
	if len(msgs) < 2 {
		t.Fatalf("expected split, got %d", len(msgs))
	}
	for i, m := range msgs {
		if strings.Count(m.Content, "```")%2 != 0 {
			t.Errorf("part %d has unbalanced code fences:\n%s", i, m.Content)
		}
	}
	if !strings.HasSuffix(msgs[0].Content, "\n```") {
		t.Error("first part should close the code block")
	}
	if !strings.HasPrefix(msgs[1].Content, "```go\n    fmt") {
		t.Errorf("second part should reopen the go code block with indentation intact, got %.30q", msgs[1].Content)
	}
}

func TestEmbedsPollGoWithLastContentPart(t *testing.T) {
	body := jsonBody(t, map[string]any{
		"content": lines(4500, "x "),
		"embeds":  []any{map[string]any{"title": "Alert", "description": "details"}},
		"poll":    map[string]any{"question": map[string]any{"text": "?"}},
	})
	msgs := checkAll(t, mustSplit(t, body))
	last := len(msgs) - 1
	for i, m := range msgs {
		if (len(m.Embeds) > 0) != (i == last) || (m.Poll != nil) != (i == last) {
			t.Errorf("part %d: embeds=%d poll=%v; want embeds/poll only on the last part", i, len(m.Embeds), m.Poll != nil)
		}
	}
	if msgs[last].Embeds[0].Title != "Alert" {
		t.Error("embed changed")
	}
}

func TestMoreThanTenEmbeds(t *testing.T) {
	var embeds []any
	for i := 0; i < 13; i++ {
		embeds = append(embeds, map[string]any{"title": "e" + strings.Repeat("!", i)})
	}
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"content": "hi", "embeds": embeds})))
	if len(msgs) != 2 || len(msgs[0].Embeds) != 10 || len(msgs[1].Embeds) != 3 {
		t.Fatalf("expected 10+3 embeds, got %d parts", len(msgs))
	}
	if msgs[0].Content != "hi" || msgs[1].Content != "" {
		t.Error("content should only be on the first part")
	}
	if msgs[1].Embeds[2].Title != "e!!!!!!!!!!!!" {
		t.Error("embed order not preserved")
	}
}

func TestEmbedTotalOver6000(t *testing.T) {
	var embeds []any
	for i := 0; i < 3; i++ {
		embeds = append(embeds, map[string]any{"description": strings.Repeat("d", 2500)})
	}
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"embeds": embeds})))
	if len(msgs) != 2 || len(msgs[0].Embeds) != 2 || len(msgs[1].Embeds) != 1 {
		t.Fatalf("expected 2+1 embeds, got %d parts", len(msgs))
	}
}

func TestLongDescriptionContinuesInNextEmbeds(t *testing.T) {
	desc := lines(10000, "desc ")
	body := jsonBody(t, map[string]any{"embeds": []any{map[string]any{
		"title": "Title", "url": "https://example.com", "color": 123,
		"description": desc,
		"footer":      map[string]any{"text": "footer"},
		"image":       map[string]any{"url": "attachment://graph.png"},
		"timestamp":   "2026-01-01T00:00:00Z",
	}}})
	msgs := checkAll(t, mustSplit(t, body))
	var embeds []tEmbed
	for _, m := range msgs {
		embeds = append(embeds, m.Embeds...)
	}
	if len(embeds) < 3 {
		t.Fatalf("expected continuation embeds, got %d", len(embeds))
	}
	var joined string
	for i, e := range embeds {
		joined += e.Description + "\n"
		if e.Color == nil || *e.Color != 123 {
			t.Errorf("embed %d lost color", i)
		}
		isLast := i == len(embeds)-1
		if (e.Title == "Title") != (i == 0) {
			t.Errorf("embed %d: title should only be on the first embed", i)
		}
		if (e.Footer != nil) != isLast || (e.Image != nil) != isLast || (e.Timestamp != "") != isLast {
			t.Errorf("embed %d: footer/image/timestamp should only be on the last embed", i)
		}
	}
	if norm(joined) != norm(desc) {
		t.Fatal("description text not preserved")
	}
}

func TestTooManyFieldsAndLongValues(t *testing.T) {
	var fields []any
	for i := 0; i < 30; i++ {
		fields = append(fields, map[string]any{"name": "n", "value": "v", "inline": true})
	}
	longValue := lines(2500, "val ")
	fields = append(fields, map[string]any{"name": "Long", "value": longValue})
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"embeds": []any{map[string]any{"title": "T", "fields": fields}}})))
	var all []tField
	for _, m := range msgs {
		for _, e := range m.Embeds {
			all = append(all, e.Fields...)
		}
	}
	if len(all) < 33 {
		t.Fatalf("expected 30 + at least 3 value chunks, got %d fields", len(all))
	}
	if all[0].Inline == nil || !*all[0].Inline {
		t.Error("inline flag lost")
	}
	if all[30].Name != "Long" {
		t.Errorf("first chunk should keep the field name, got %q", all[30].Name)
	}
	var joined string
	for _, f := range all[30:] {
		if f != all[30] && f.Name != zeroWidthSpace {
			t.Errorf("continuation field name = %q", f.Name)
		}
		joined += f.Value + "\n"
	}
	if norm(joined) != norm(longValue) {
		t.Fatal("field value text not preserved")
	}
}

func TestLongTitleAuthorFieldNameFooterKeepFullText(t *testing.T) {
	title := strings.Repeat("T", 300)
	author := strings.Repeat("A", 300)
	fieldName := strings.Repeat("N", 300)
	footer := lines(3000, "foot ")
	msgs := checkAll(t, mustSplit(t, jsonBody(t, map[string]any{"embeds": []any{map[string]any{
		"title":       title,
		"author":      map[string]any{"name": author, "url": "https://a"},
		"description": "body",
		"fields":      []any{map[string]any{"name": fieldName, "value": "fv"}},
		"footer":      map[string]any{"text": footer, "icon_url": "https://i"},
	}}})))
	var all strings.Builder
	var embeds []tEmbed
	for _, m := range msgs {
		embeds = append(embeds, m.Embeds...)
	}
	first := embeds[0]
	if !strings.HasSuffix(first.Title, "…") || cp(first.Title) != 256 {
		t.Errorf("title should be shortened to 256 with ellipsis, got %d", cp(first.Title))
	}
	if !strings.HasSuffix(first.Author.Name, "…") {
		t.Error("author name should be shortened")
	}
	if !strings.Contains(first.Description, title) || !strings.Contains(first.Description, author) {
		t.Error("full title and author name should be repeated in the description")
	}
	for _, e := range embeds {
		all.WriteString(e.Description + "\n")
		for _, f := range e.Fields {
			all.WriteString(f.Name + "\n" + f.Value + "\n")
		}
		if e.Footer != nil {
			all.WriteString(e.Footer.Text + "\n")
		}
	}
	for name, want := range map[string]string{"field name": fieldName, "footer": footer} {
		if !strings.Contains(norm(all.String()), norm(want)) {
			t.Errorf("%s text not preserved", name)
		}
	}
}

func TestThreadNameAndComponentsV2NotSplit(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"thread_name":   {"thread_name": "new thread"},
		"components_v2": {"flags": flagIsComponentsV2 | 4096},
	} {
		m := map[string]any{"content": strings.Repeat("a", 2500)}
		for k, v := range extra {
			m[k] = v
		}
		body := jsonBody(t, m)
		parts, err := Split("application/json", body)
		if !errors.Is(err, ErrUnsplittable) {
			t.Errorf("%s: expected ErrUnsplittable, got %v", name, err)
		}
		if len(parts) != 1 || !bytes.Equal(parts[0].Body, body) {
			t.Errorf("%s: original payload must be returned", name)
		}
	}
	// Other flags (e.g. SUPPRESS_NOTIFICATIONS) still split.
	if parts := mustSplit(t, jsonBody(t, map[string]any{"content": strings.Repeat("a", 2500), "flags": 4096})); len(parts) != 2 {
		t.Error("SUPPRESS_NOTIFICATIONS message should still split")
	}
}

func buildMultipart(t *testing.T, payloadJSON string, fileData []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="payload_json"`)
	h.Set("Content-Type", "application/json")
	pw, _ := w.CreatePart(h)
	pw.Write([]byte(payloadJSON))
	fw, _ := w.CreateFormFile("file", "graph.png")
	fw.Write(fileData)
	w.Close()
	return w.FormDataContentType(), buf.Bytes()
}

func TestMultipartSplitKeepsFileOnLastPart(t *testing.T) {
	fileData := make([]byte, 50000)
	rand.New(rand.NewSource(1)).Read(fileData)
	payload := string(jsonBody(t, map[string]any{"content": lines(4500, "m "), "username": "grafana"}))
	ct, body := buildMultipart(t, payload, fileData)

	parts, err := Split(ct, body)
	if err != nil || len(parts) != 3 {
		t.Fatalf("expected 3 parts, got %d (err %v)", len(parts), err)
	}
	for _, p := range parts[:2] {
		if p.ContentType != "application/json" {
			t.Errorf("leading parts should be JSON, got %s", p.ContentType)
		}
		checkPart(t, p.Body)
	}

	mediaType, params, err := mime.ParseMediaType(parts[2].ContentType)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("last part content type %q", parts[2].ContentType)
	}
	mr := multipart.NewReader(bytes.NewReader(parts[2].Body), params["boundary"])
	var gotFile, gotPayload bool
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(p)
		switch p.FormName() {
		case "file":
			gotFile = true
			if p.FileName() != "graph.png" || !bytes.Equal(data, fileData) {
				t.Error("file not preserved byte-for-byte")
			}
		case "payload_json":
			gotPayload = true
			if m := checkPart(t, data); m.Username != "grafana" {
				t.Error("username not copied to the last part")
			}
		}
	}
	if !gotFile || !gotPayload {
		t.Fatal("last part missing file or payload_json")
	}
}

func TestMultipartUnchangedWhenNotNeeded(t *testing.T) {
	ct, body := buildMultipart(t, `{"content":"short"}`, []byte("PNGDATA"))
	parts, err := Split(ct, body)
	if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].Body, body) || parts[0].ContentType != ct {
		t.Fatal("expected unchanged multipart")
	}

	// No payload_json at all.
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("content", strings.Repeat("a", 3000))
	w.Close()
	parts, _ = Split(w.FormDataContentType(), buf.Bytes())
	if len(parts) != 1 || !bytes.Equal(parts[0].Body, buf.Bytes()) {
		t.Fatal("multipart without payload_json should be unchanged")
	}
}

// TestRandomized splits many random texts (with paragraphs, code blocks,
// emoji and long unbroken runs) and checks every part is within limits and
// no text is lost. It also guards against infinite loops.
func TestRandomized(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	tokens := []string{"word", "longerword", "😀", "é", "<@123>", "\n", "\n\n", " ", "  ", "```", "```go\n", "\t",
		strings.Repeat("x", 300), "`inline`", "**bold**"}
	gen := func(n int) string {
		var b strings.Builder
		for utf8.RuneCountInString(b.String()) < n {
			b.WriteString(tokens[rng.Intn(len(tokens))])
			if rng.Intn(3) > 0 {
				b.WriteString(" ")
			}
		}
		return b.String()
	}
	for i := 0; i < 300; i++ {
		content := gen(rng.Intn(9000) + 1)
		desc := gen(rng.Intn(12000) + 1)
		fv := gen(rng.Intn(3000) + 1)
		body := jsonBody(t, map[string]any{
			"content": content,
			"embeds": []any{map[string]any{
				"title":       gen(rng.Intn(400) + 1),
				"description": desc,
				"fields":      []any{map[string]any{"name": "f", "value": fv}},
			}},
		})
		parts := mustSplit(t, body)
		msgs := checkAll(t, parts)

		var gotContent, gotDesc, gotFields strings.Builder
		for _, m := range msgs {
			gotContent.WriteString(m.Content + "\n")
			for _, e := range m.Embeds {
				gotDesc.WriteString(e.Description + "\n")
				for _, f := range e.Fields {
					gotFields.WriteString(f.Value + "\n")
				}
			}
		}
		if !isSubsequence(norm(content), norm(gotContent.String())) {
			t.Fatalf("iteration %d: content not preserved", i)
		}
		if !isSubsequence(norm(desc), norm(gotDesc.String())) {
			t.Fatalf("iteration %d: description not preserved", i)
		}
		if !isSubsequence(norm(fv), norm(gotFields.String())) {
			t.Fatalf("iteration %d: field value not preserved", i)
		}
		if t.Failed() {
			t.Fatalf("iteration %d failed", i)
		}
	}
}
