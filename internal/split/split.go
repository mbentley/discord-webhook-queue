// Package split breaks webhook payloads that exceed Discord's message limits
// into several Discord-compliant payloads, delivered in order, without dropping
// any text.
//
// Payloads that are within limits, that can't be parsed, or that use features
// which can't be split safely are returned unchanged (byte-for-byte), so this
// package never makes delivery worse than sending the original.
package split

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Discord message limits (https://docs.discord.com/developers/resources/message).
// Lengths are Unicode code points measured after trimming leading and trailing
// whitespace — verified against the live API for both content and embeds.
const (
	maxContent     = 2000
	maxEmbeds      = 10
	maxEmbedTotal  = 6000 // per message, summed across all embeds
	maxTitle       = 256
	maxDescription = 4096
	maxFields      = 25
	maxFieldName   = 256
	maxFieldValue  = 1024
	maxFooter      = 2048
	maxAuthorName  = 256

	flagIsComponentsV2 = 1 << 15

	// zeroWidthSpace names continuation fields: Discord requires a non-empty
	// field name, and this renders as blank.
	zeroWidthSpace = "​"

	fenceClose = "\n```"
)

// ErrUnsplittable reports that a payload exceeds Discord's limits but can't be
// split safely. Split returns it together with the original payload.
var ErrUnsplittable = errors.New("payload exceeds Discord limits but cannot be split safely")

// Part is one Discord-ready webhook payload.
type Part struct {
	ContentType string
	Body        []byte
}

// Split returns the payload as one or more parts, in delivery order. When no
// split is needed (or possible) it returns exactly one part holding the
// original content type and body. A non-nil error (wrapping ErrUnsplittable)
// means the payload is over the limits but was left as-is.
//
// Splitting rules:
//   - content over 2000 characters is cut at paragraph, line or word
//     boundaries; a cut inside a ``` code block closes the block and reopens it
//     (same language) in the next part.
//   - embeds and any poll, attachments or components go with the last content
//     part; embeds beyond 10 per message or 6000 characters per message are
//     moved to additional messages.
//   - an embed whose own fields are too long is spread over continuation
//     embeds: long descriptions and footers continue in following embeds,
//     long field values continue in extra fields, excess fields move to the
//     next embed, and over-long titles/author names are shortened with "…"
//     but repeated in full at the top of the description.
//   - username, avatar_url, tts, allowed_mentions, flags and other top-level
//     keys are copied to every part.
//   - multipart/form-data: payload_json is split as above and the files go with
//     the last part (other parts are sent as application/json).
//   - payloads using thread_name (each part would create a new forum thread)
//     or the IS_COMPONENTS_V2 flag are never split.
func Split(contentType string, body []byte) ([]Part, error) {
	original := []Part{{ContentType: contentType, Body: body}}

	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return original, nil
	}

	switch mediaType {
	case "application/json":
		bodies, err := splitJSON(body)
		if err != nil || bodies == nil {
			return original, err
		}
		parts := make([]Part, len(bodies))
		for i, b := range bodies {
			parts[i] = Part{ContentType: contentType, Body: b}
		}
		return parts, nil

	case "multipart/form-data":
		parts, err := splitMultipart(params["boundary"], body)
		if err != nil || parts == nil {
			return original, err
		}
		return parts, nil
	}
	return original, nil
}

type object = map[string]json.RawMessage

type field struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline *bool  `json:"inline,omitempty"`
}

// splitJSON returns nil, nil when the payload needs no split or isn't
// something it understands; the split bodies when it split; or an error
// wrapping ErrUnsplittable.
func splitJSON(body []byte) ([][]byte, error) {
	var msg object
	if err := json.Unmarshal(body, &msg); err != nil || msg == nil {
		return nil, nil // not a JSON object: let Discord decide
	}

	var content string
	if raw, ok := msg["content"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &content); err != nil {
			return nil, nil
		}
	}
	var embeds []object
	if raw, ok := msg["embeds"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &embeds); err != nil {
			return nil, nil
		}
	}
	for _, e := range embeds {
		if !embedParses(e) {
			return nil, nil
		}
	}

	if !exceedsLimits(content, embeds) {
		return nil, nil
	}

	if raw, ok := msg["thread_name"]; ok && !isNull(raw) {
		return nil, fmt.Errorf("%w: thread_name is set, so each part would create a separate forum thread", ErrUnsplittable)
	}
	if raw, ok := msg["flags"]; ok {
		var flags int64
		if json.Unmarshal(raw, &flags) == nil && flags&flagIsComponentsV2 != 0 {
			return nil, fmt.Errorf("%w: IS_COMPONENTS_V2 messages use components instead of content/embeds", ErrUnsplittable)
		}
	}

	var allEmbeds []object
	for _, e := range embeds {
		allEmbeds = append(allEmbeds, normalizeEmbed(e)...)
	}
	groups := groupEmbeds(allEmbeds)

	var contentChunks []string
	if tlen(content) > maxContent {
		contentChunks = splitText(content, maxContent)
	} else if strings.TrimSpace(content) != "" {
		contentChunks = []string{content}
	}

	base, lastOnly := object{}, object{}
	for k, v := range msg {
		switch k {
		case "content", "embeds":
		case "poll", "attachments", "components", "sticker_ids":
			lastOnly[k] = v
		default:
			base[k] = v
		}
	}

	var msgs []object
	for _, c := range contentChunks {
		m := clone(base)
		setJSON(m, "content", c)
		msgs = append(msgs, m)
	}
	for i, g := range groups {
		if i == 0 && len(msgs) > 0 {
			setJSON(msgs[len(msgs)-1], "embeds", g)
			continue
		}
		m := clone(base)
		setJSON(m, "embeds", g)
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	for k, v := range lastOnly {
		msgs[len(msgs)-1][k] = v
	}

	bodies := make([][]byte, len(msgs))
	for i, m := range msgs {
		bodies[i] = marshal(m)
	}
	return bodies, nil
}

// exceedsLimits reports whether a message with this content and these embeds
// would be rejected by Discord for length.
func exceedsLimits(content string, embeds []object) bool {
	if tlen(content) > maxContent || len(embeds) > maxEmbeds {
		return true
	}
	total := 0
	for _, e := range embeds {
		if !embedWithinLimits(e) {
			return true
		}
		total += embedLen(e)
	}
	return total > maxEmbedTotal
}

func embedParses(e object) bool {
	_, err := getFields(e)
	return err == nil
}

func embedWithinLimits(e object) bool {
	fields, _ := getFields(e)
	if tlen(getString(e, "title")) > maxTitle ||
		tlen(getString(e, "description")) > maxDescription ||
		tlen(getString(getObject(e, "author"), "name")) > maxAuthorName ||
		tlen(getString(getObject(e, "footer"), "text")) > maxFooter ||
		len(fields) > maxFields {
		return false
	}
	for _, f := range fields {
		if tlen(f.Name) > maxFieldName || tlen(f.Value) > maxFieldValue {
			return false
		}
	}
	return embedLen(e) <= maxEmbedTotal
}

// embedLen is the embed's contribution to Discord's 6000-character total.
func embedLen(e object) int {
	n := tlen(getString(e, "title")) +
		tlen(getString(e, "description")) +
		tlen(getString(getObject(e, "author"), "name")) +
		tlen(getString(getObject(e, "footer"), "text"))
	fields, _ := getFields(e)
	for _, f := range fields {
		n += tlen(f.Name) + tlen(f.Value)
	}
	return n
}

// normalizeEmbed returns the embed unchanged if it is within limits, otherwise
// spreads its text over as many continuation embeds as needed. The first embed
// keeps the header (title, url, author, thumbnail, ...); the last gets the
// footer, image and timestamp so the visual order is preserved; all share the
// color.
func normalizeEmbed(e object) []object {
	if embedWithinLimits(e) {
		return []object{e}
	}

	head, tail, shared := object{}, object{}, object{}
	for k, v := range e {
		switch k {
		case "description", "fields":
		case "footer", "image", "timestamp":
			tail[k] = v
		case "color":
			shared[k] = v
		default:
			head[k] = v
		}
	}

	desc := getString(e, "description")
	var prefix []string
	author := getObject(e, "author")
	if name := getString(author, "name"); tlen(name) > maxAuthorName {
		prefix = append(prefix, strings.TrimSpace(name))
		a := clone(author)
		setJSON(a, "name", truncate(name, maxAuthorName))
		setJSON(head, "author", a)
	}
	if title := getString(e, "title"); tlen(title) > maxTitle {
		prefix = append(prefix, strings.TrimSpace(title))
		setJSON(head, "title", truncate(title, maxTitle))
	}
	if len(prefix) > 0 {
		desc = strings.Join(append(prefix, desc), "\n\n")
	}

	// Items in reading order: description chunks, fields, then any footer
	// overflow (rendered as descriptions just above the final footer).
	type item struct {
		desc  string
		field *field
	}
	var items []item
	if strings.TrimSpace(desc) != "" {
		for _, c := range splitText(desc, maxDescription) {
			items = append(items, item{desc: c})
		}
	}
	fields, _ := getFields(e)
	for _, f := range fields {
		name, value := f.Name, f.Value
		if tlen(name) > maxFieldName {
			value = strings.TrimSpace(name) + "\n" + value
			name = zeroWidthSpace
		}
		chunks := []string{value}
		if tlen(value) > maxFieldValue {
			chunks = splitText(value, maxFieldValue)
		}
		for i, c := range chunks {
			nf := field{Name: name, Value: c, Inline: f.Inline}
			if i > 0 {
				nf.Name = zeroWidthSpace
			}
			items = append(items, item{field: &nf})
		}
	}
	footer := getObject(e, "footer")
	footerText := getString(footer, "text")
	if tlen(footerText) > maxFooter {
		chunks := splitText(footerText, maxFooter)
		for _, c := range chunks[:len(chunks)-1] {
			items = append(items, item{desc: c})
		}
		footerText = chunks[len(chunks)-1]
		f := clone(footer)
		setJSON(f, "text", footerText)
		setJSON(tail, "footer", f)
	}

	var out []object
	cur := clone(shared)
	for k, v := range head {
		cur[k] = v
	}
	curLen := embedLen(cur)
	curHasDesc := false
	var curFields []field
	flush := func() {
		if len(curFields) > 0 {
			setJSON(cur, "fields", curFields)
		}
		out = append(out, cur)
		cur, curLen, curHasDesc, curFields = clone(shared), 0, false, nil
	}
	for _, it := range items {
		if it.field == nil {
			n := tlen(it.desc)
			// A description renders above fields, so it can only open an embed.
			if curHasDesc || len(curFields) > 0 || curLen+n > maxEmbedTotal {
				flush()
			}
			setJSON(cur, "description", it.desc)
			curHasDesc = true
			curLen += n
			continue
		}
		n := tlen(it.field.Name) + tlen(it.field.Value)
		if len(curFields) >= maxFields || curLen+n > maxEmbedTotal {
			flush()
		}
		curFields = append(curFields, *it.field)
		curLen += n
	}
	if curLen+tlen(footerText) > maxEmbedTotal {
		flush()
	}
	for k, v := range tail {
		cur[k] = v
	}
	flush()
	return out
}

// groupEmbeds packs embeds, in order, into per-message groups of at most 10
// embeds and 6000 characters.
func groupEmbeds(embeds []object) [][]object {
	var groups [][]object
	var cur []object
	total := 0
	for _, e := range embeds {
		n := embedLen(e)
		if len(cur) > 0 && (len(cur) >= maxEmbeds || total+n > maxEmbedTotal) {
			groups = append(groups, cur)
			cur, total = nil, 0
		}
		cur = append(cur, e)
		total += n
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}

// splitText cuts s into chunks of at most limit code points, preferring
// paragraph breaks, then line breaks, then whitespace, and only hard-cutting
// when none exist in the second half of the window. Code blocks cut in the
// middle are closed and reopened with the same language.
func splitText(s string, limit int) []string {
	var chunks []string
	rest := strings.TrimSpace(s)
	for rest != "" {
		if tlen(rest) <= limit {
			chunks = append(chunks, strings.TrimSpace(rest))
			break
		}
		chunk, next, reopen := cutChunk(rest, limit)
		if reopen != "" {
			// Leave room to close the open code block.
			chunk, next, reopen = cutChunk(rest, limit-utf8.RuneCountInString(fenceClose))
		}
		if reopen != "" {
			chunk += fenceClose
		}
		if strings.TrimSpace(chunk) != "" {
			chunks = append(chunks, strings.TrimSpace(chunk))
		}
		rest = strings.TrimLeft(next, "\r\n")
		if strings.TrimSpace(rest) == "" {
			break
		}
		rest = reopen + rest
	}
	return chunks
}

// cutChunk takes the first chunk (at most limit code points) from s and
// reports the code-fence opener to prepend to the remainder if the chunk ends
// inside a code block.
func cutChunk(s string, limit int) (chunk, rest, reopen string) {
	r := []rune(s)
	cut := bestCut(r, limit)
	chunk = strings.TrimRightFunc(string(r[:cut]), unicode.IsSpace)
	if chunk == "" {
		cut = limit
		chunk = string(r[:cut])
	}
	return chunk, string(r[cut:]), openFence(chunk)
}

func bestCut(r []rune, limit int) int {
	if len(r) <= limit {
		return len(r)
	}
	lo := limit / 2
	for i := limit - 1; i >= lo && i > 0; i-- {
		if r[i] == '\n' && r[i-1] == '\n' {
			return i + 1
		}
	}
	for i := limit - 1; i >= lo; i-- {
		if r[i] == '\n' {
			return i + 1
		}
	}
	for i := limit - 1; i >= lo; i-- {
		if unicode.IsSpace(r[i]) {
			return i + 1
		}
	}
	return limit
}

// openFence returns "```lang\n" if chunk ends inside a ``` code block, else "".
func openFence(chunk string) string {
	if strings.Count(chunk, "```")%2 == 0 {
		return ""
	}
	after := chunk[strings.LastIndex(chunk, "```")+3:]
	if nl := strings.IndexByte(after, '\n'); nl >= 0 {
		after = after[:nl]
	}
	lang := strings.TrimSpace(after)
	if lang == "" || len(lang) > 32 || strings.ContainsFunc(lang, unicode.IsSpace) || strings.Contains(lang, "`") {
		lang = ""
	}
	return "```" + lang + "\n"
}

// splitMultipart splits the payload_json part of a multipart/form-data body.
// All earlier parts become application/json; the last part is the original
// multipart body (files and all other form fields byte-for-byte) with its
// payload_json replaced.
func splitMultipart(boundary string, body []byte) ([]Part, error) {
	if boundary == "" {
		return nil, nil
	}
	type rawPart struct {
		header textproto.MIMEHeader
		data   []byte
	}
	var raws []rawPart
	payloadIdx := -1
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil
		}
		data, err := io.ReadAll(p)
		if err != nil {
			return nil, nil
		}
		if p.FormName() == "payload_json" && payloadIdx < 0 {
			payloadIdx = len(raws)
		}
		raws = append(raws, rawPart{header: p.Header, data: data})
	}
	if payloadIdx < 0 {
		return nil, nil
	}

	bodies, err := splitJSON(raws[payloadIdx].data)
	if err != nil || bodies == nil {
		return nil, err
	}

	var parts []Part
	for _, b := range bodies[:len(bodies)-1] {
		parts = append(parts, Part{ContentType: "application/json", Body: b})
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for i, rp := range raws {
		pw, err := w.CreatePart(rp.header)
		if err != nil {
			return nil, nil
		}
		data := rp.data
		if i == payloadIdx {
			data = bodies[len(bodies)-1]
		}
		if _, err := pw.Write(data); err != nil {
			return nil, nil
		}
	}
	if err := w.Close(); err != nil {
		return nil, nil
	}
	return append(parts, Part{ContentType: w.FormDataContentType(), Body: buf.Bytes()}), nil
}

// tlen is Discord's length measure: code points after trimming whitespace.
func tlen(s string) int {
	return utf8.RuneCountInString(strings.TrimSpace(s))
}

// truncate shortens s to at most n code points, ending with "…".
func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return strings.TrimRightFunc(string(r[:n-1]), unicode.IsSpace) + "…"
}

func isNull(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

func getString(o object, key string) string {
	var s string
	if raw, ok := o[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func getObject(o object, key string) object {
	var obj object
	if raw, ok := o[key]; ok {
		_ = json.Unmarshal(raw, &obj)
	}
	return obj
}

func getFields(o object) ([]field, error) {
	raw, ok := o["fields"]
	if !ok || isNull(raw) {
		return nil, nil
	}
	var fields []field
	err := json.Unmarshal(raw, &fields)
	return fields, err
}

func clone(o object) object {
	c := make(object, len(o))
	for k, v := range o {
		c[k] = v
	}
	return c
}

func setJSON(o object, key string, v any) {
	o[key] = marshal(v)
}

// marshal encodes v without HTML escaping so mentions like <@123> stay readable.
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}
