package sensitive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// ResponseProcessor processes a response stream (SSE or raw bytes) applying
// one-way response filtering and vault token restoration.
type ResponseProcessor struct {
	session *Session
	sse     bool
	rawBuf  []byte
	stream  *sseStream
}

// NewResponseProcessor returns nil when response processing is not needed.
func (s *Session) NewResponseProcessor(sse bool) *ResponseProcessor {
	if s == nil || s.eng == nil || !s.ResponseActive() {
		return nil
	}
	return &ResponseProcessor{session: s, sse: sse}
}

func (p *ResponseProcessor) Feed(data []byte) []byte {
	if p == nil || len(data) == 0 {
		return data
	}
	if p.sse {
		if p.stream == nil {
			p.stream = newSSEStream(p.session)
		}
		return p.stream.Feed(data)
	}
	p.rawBuf = append(p.rawBuf, data...)
	return nil
}

func (p *ResponseProcessor) Flush() []byte {
	if p == nil {
		return nil
	}
	if p.sse {
		if p.stream == nil {
			p.stream = newSSEStream(p.session)
		}
		return p.stream.Flush()
	}
	if len(p.rawBuf) == 0 {
		return nil
	}
	buf := p.rawBuf
	p.rawBuf = nil
	return p.session.processRawResponse(buf)
}

type statefulField struct {
	pipe     *TextPipeline
	template map[string]any
	path     []any
	prefix   []string
	lastUsed int
}

type sseStream struct {
	session       *Session
	window        int
	buf           []byte
	procs         map[string]*statefulField
	activeKeys    map[string]bool
	heldTerminals []string
	seq           int
}

func newSSEStream(s *Session) *sseStream {
	return &sseStream{
		session:    s,
		window:     s.eng.cfg.StreamWindowBytes,
		procs:      make(map[string]*statefulField),
		activeKeys: make(map[string]bool),
	}
}

var textKeys = map[string]bool{
	"content":           true,
	"text":              true,
	"thinking":          true,
	"delta":             true,
	"partial_json":      true,
	"arguments":         true,
	"reasoning":         true,
	"reasoning_content": true,
	"refusal":           true,
	"message":           true,
	"output_text":       true,
	"summary_text":      true,
	"transcript":        true,
}

type eventCtx struct {
	typ      string
	root     map[string]any
	template map[string]any
	prefix   []string
	usedKeys map[string]bool
	flushNow bool
	changed  bool
}

func (s *sseStream) Feed(data []byte) []byte {
	s.buf = append(s.buf, data...)
	var out []byte
	consumed := 0
	for {
		block, sepLen := nextSSEBlock(s.buf[consumed:])
		if sepLen == 0 {
			break
		}
		out = append(out, s.processEvent(block)...)
		consumed += sepLen
	}
	if consumed > 0 {
		n := copy(s.buf, s.buf[consumed:])
		s.buf = s.buf[:n]
	}
	return out
}

func (s *sseStream) Flush() []byte {
	var out []byte
	if len(s.buf) > 0 {
		remaining := string(s.buf)
		s.buf = nil
		out = append(out, s.processEvent([]byte(remaining))...)
	}
	out = append(out, s.flushAllProcs()...)
	for _, term := range s.heldTerminals {
		out = append(out, term...)
	}
	s.heldTerminals = nil
	return out
}

// nextSSEBlock finds the next complete SSE event block. It returns the block
// bytes (without separator) and the consumed length including separator.
func nextSSEBlock(buf []byte) ([]byte, int) {
	idxLF := bytes.Index(buf, []byte("\n\n"))
	idxCRLF := bytes.Index(buf, []byte("\r\n\r\n"))
	idx, sep := -1, 0
	switch {
	case idxLF >= 0 && (idxCRLF < 0 || idxLF <= idxCRLF):
		idx, sep = idxLF, 2
	case idxCRLF >= 0:
		idx, sep = idxCRLF, 4
	}
	if idx < 0 {
		return nil, 0
	}
	return buf[:idx], idx + sep
}

func splitSSELines(block []byte) []string {
	raw := strings.Split(string(block), "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		lines = append(lines, strings.TrimSuffix(line, "\r"))
	}
	return lines
}

func (s *sseStream) processEvent(block []byte) []byte {
	lines := splitSSELines(block)
	var prefix []string
	var dataLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			v := strings.TrimPrefix(line, "data:")
			v = strings.TrimPrefix(v, " ")
			dataLines = append(dataLines, v)
		} else if line != "" {
			prefix = append(prefix, line)
		}
	}
	if len(dataLines) == 0 {
		return []byte(string(block) + "\n\n")
	}
	data := strings.Join(dataLines, "\n")
	if data == "[DONE]" {
		out := s.flushAllProcs()
		s.heldTerminals = append(s.heldTerminals, renderSSEBlock(prefix, data))
		return out
	}
	var root map[string]any
	if err := decodeSSEObject(data, &root); err != nil {
		processed := s.session.ProcessResponseText(data)
		return []byte(renderSSEBlock(prefix, processed))
	}
	typ, _ := root["type"].(string)
	terminal := typ == "message_stop" || typ == "response.completed" || typ == "response.failed" ||
		typ == "response.incomplete" || typ == "response.done"
	finishSignal := hasFinishSignal(root)
	// Events that close a block/item must not follow a withheld tail delta.
	boundarySignal := strings.HasSuffix(typ, ".done") || typ == "content_block_stop" ||
		typ == "content_block_start" || typ == "response.output_item.added"
	flushAll := terminal || finishSignal || boundarySignal
	ctx := &eventCtx{
		typ:      typ,
		root:     root,
		template: root,
		prefix:   prefix,
		usedKeys: make(map[string]bool),
		flushNow: flushAll,
	}
	// Feed the current event's text before flushing pipelines on finish/
	// boundary events: a provider may attach the final fragment of a split
	// token to the same chunk that carries finish_reason. Flushing first
	// would emit that prefix in a separate delta and prevent restoration.
	s.rewriteValue(root, "", nil, ctx)
	var out []byte
	if flushAll {
		out = append(out, s.flushAllProcs()...)
		s.activeKeys = make(map[string]bool)
	} else if len(ctx.usedKeys) > 0 {
		keys := make([]string, 0, len(s.activeKeys))
		for k := range s.activeKeys {
			if !ctx.usedKeys[k] && !s.isJSONArgsProc(k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, s.flushProc(k)...)
		}
		s.activeKeys = ctx.usedKeys
	}
	encoded := []byte(data)
	if ctx.changed {
		if marshaled, err := marshalJSONNoEscape(root); err == nil {
			encoded = marshaled
		}
	}
	rendered := renderSSEBlock(prefix, string(encoded))
	if terminal {
		s.heldTerminals = append(s.heldTerminals, rendered)
		return out
	}
	return append(out, rendered...)
}

func hasFinishSignal(root map[string]any) bool {
	if choices, ok := root["choices"].([]any); ok {
		for _, c := range choices {
			if cm, ok := c.(map[string]any); ok {
				if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
					return true
				}
			}
		}
	}
	if sr, ok := root["stop_reason"].(string); ok && sr != "" {
		return true
	}
	if dm, ok := root["delta"].(map[string]any); ok {
		if sr, ok := dm["stop_reason"].(string); ok && sr != "" {
			return true
		}
	}
	if cands, ok := root["candidates"].([]any); ok {
		for _, c := range cands {
			if cm, ok := c.(map[string]any); ok {
				if fr, ok := cm["finishReason"].(string); ok && fr != "" {
					return true
				}
			}
		}
	}
	return false
}

// renderSSEBlock renders event prefix lines and a data payload.
func renderSSEBlock(prefix []string, payload string) string {
	var b strings.Builder
	for _, line := range prefix {
		if strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	for _, line := range strings.Split(payload, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.String()
}

func (s *sseStream) rewriteValue(v any, key string, path []any, ctx *eventCtx) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := x[k]
			switch childVal := child.(type) {
			case map[string]any, []any:
				x[k] = s.rewriteValue(childVal, k, appendPath(path, k), ctx)
			case string:
				if out := s.processTextLeaf(childVal, k, path, ctx); out != childVal {
					x[k] = out
					ctx.changed = true
				}
			case json.Number:
				if out := s.processScalarLeaf(childVal, k); out != childVal {
					x[k] = out
					ctx.changed = true
				}
			}
		}
		return x
	case []any:
		for i, item := range x {
			switch itemVal := item.(type) {
			case map[string]any, []any:
				x[i] = s.rewriteValue(itemVal, key, appendPath(path, i), ctx)
			case string:
				if out := s.processTextLeaf(itemVal, key, path, ctx); out != itemVal {
					x[i] = out
					ctx.changed = true
				}
			case json.Number:
				if out := s.processScalarLeaf(itemVal, key); out != itemVal {
					x[i] = out
					ctx.changed = true
				}
			}
		}
		return x
	default:
		return v
	}
}

func appendPath(path []any, seg any) []any {
	out := make([]any, len(path)+1)
	copy(out, path)
	out[len(path)] = seg
	return out
}

func (s *sseStream) processTextLeaf(val, key string, parentPath []any, ctx *eventCtx) string {
	if val == "" || isOpaqueLeaf(key, parentPath) {
		return val
	}
	stateKey, stateful := statefulFieldKey(val, key, parentPath, ctx)
	if !stateful {
		out, _ := s.session.processResponseString(val, key)
		return out
	}
	f := s.procs[stateKey]
	if f == nil {
		f = &statefulField{
			pipe: newTextPipeline(s.session.eng, s.session.Vault, s.session,
				s.session.FilterResponse, s.session.RestoreResponse, s.window),
		}
		if isJSONArgsField(key, parentPath, ctx) {
			f.pipe.jsonArgs = true
		}
		s.procs[stateKey] = f
	}
	out := string(f.pipe.Feed([]byte(val)))
	if ctx.flushNow {
		out += string(f.pipe.Flush())
	}
	ctx.usedKeys[stateKey] = true
	s.seq++
	f.lastUsed = s.seq
	f.template = ctx.template
	f.path = appendPath(parentPath, key)
	f.prefix = ctx.prefix
	return out
}

func statefulFieldKey(val, key string, parentPath []any, ctx *eventCtx) (string, bool) {
	// OpenAI Chat SSE: choices[i].delta.{content,reasoning,...}
	if len(parentPath) == 3 && parentPath[0] == "choices" && parentPath[2] == "delta" {
		idx, ok := intSeg(parentPath[1])
		if ok && (key == "content" || key == "reasoning" || key == "reasoning_content" || key == "refusal") {
			return fmt.Sprintf("openai|choices.%d.delta.%s", idx, key), true
		}
	}
	// OpenAI audio transcript: choices[i].delta.audio.transcript
	if len(parentPath) == 4 && parentPath[0] == "choices" && parentPath[2] == "delta" &&
		parentPath[3] == "audio" && key == "transcript" {
		if idx, ok := intSeg(parentPath[1]); ok {
			return fmt.Sprintf("openai|choices.%d.delta.audio.transcript", idx), true
		}
	}
	// OpenAI tool call arguments: choices[i].delta.tool_calls[j].function.arguments
	if len(parentPath) == 6 && parentPath[0] == "choices" && parentPath[2] == "delta" &&
		parentPath[3] == "tool_calls" && parentPath[5] == "function" && key == "arguments" {
		ci, ok1 := intSeg(parentPath[1])
		ti, ok2 := intSeg(parentPath[4])
		if ok1 && ok2 {
			return fmt.Sprintf("openai|choices.%d.tool_calls.%d.arguments", ci, ti), true
		}
	}
	// Legacy OpenAI function_call arguments
	if len(parentPath) == 4 && parentPath[0] == "choices" && parentPath[2] == "delta" &&
		parentPath[3] == "function_call" && key == "arguments" {
		if ci, ok := intSeg(parentPath[1]); ok {
			return fmt.Sprintf("openai|choices.%d.function_call.arguments", ci), true
		}
	}
	// Claude content_block_delta: delta.{text,thinking,partial_json}
	if ctx.typ == "content_block_delta" && len(parentPath) == 1 && parentPath[0] == "delta" {
		if key == "text" || key == "thinking" || key == "partial_json" {
			return fmt.Sprintf("claude|delta.%s|index=%v", key, ctx.root["index"]), true
		}
	}
	// Responses API delta events: top-level delta string
	if len(parentPath) == 0 && key == "delta" && strings.HasSuffix(ctx.typ, ".delta") {
		return fmt.Sprintf("resp|%s|item=%v|out=%v|content=%v", ctx.typ,
			ctx.root["item_id"], ctx.root["output_index"], ctx.root["content_index"]), true
	}
	// Gemini SSE: candidates[i].content.parts[j].text
	if len(parentPath) >= 5 && parentPath[len(parentPath)-3] == "content" &&
		parentPath[len(parentPath)-2] == "parts" && key == "text" {
		if parentPath[len(parentPath)-5] == "candidates" {
			ci, ok1 := intSeg(parentPath[len(parentPath)-4])
			pi, ok2 := intSeg(parentPath[len(parentPath)-1])
			if ok1 && ok2 {
				return fmt.Sprintf("gemini|candidates.%d.parts.%d.text", ci, pi), true
			}
		}
	}
	return "", false
}

func intSeg(v any) (int, bool) {
	n, ok := v.(int)
	return n, ok
}

func decodeSSEObject(data string, out *map[string]any) error {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return err
	}
	if root == nil {
		return fmt.Errorf("not a JSON object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing data")
	}
	*out = root
	return nil
}

func isOpaqueLeaf(key string, parentPath []any) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = opaqueKeyReplacer.Replace(norm)
	switch norm {
	case "b64json", "filedata", "inlinedata", "signature", "thoughtsignature", "encryptedcontent":
		return true
	}
	if norm == "data" && len(parentPath) > 0 {
		if parentKey, ok := parentPath[len(parentPath)-1].(string); ok {
			switch strings.ToLower(parentKey) {
			case "audio", "inlinedata", "inline_data", "source":
				return true
			}
		}
	}
	return false
}

func isJSONArgsField(key string, parentPath []any, ctx *eventCtx) bool {
	if isJSONTextKey(key) {
		return true
	}
	return len(parentPath) == 0 && key == "delta" && strings.HasSuffix(ctx.typ, ".delta") &&
		strings.Contains(ctx.typ, "function_call_arguments")
}

func (s *sseStream) isJSONArgsProc(key string) bool {
	f := s.procs[key]
	return f != nil && f.pipe != nil && f.pipe.jsonArgs
}

func (s *sseStream) processScalarLeaf(v any, key string) any {
	if !s.session.FilterResponse || isStructuralKey(key) {
		return v
	}
	var numStr string
	switch n := v.(type) {
	case json.Number:
		numStr = n.String()
	case float64:
		numStr = strconv.FormatFloat(n, 'f', -1, 64)
	default:
		return v
	}
	entity, ok := sensitiveKeyType(key)
	if !ok || !s.session.eng.keyEntityEnabled(entity) {
		return v
	}
	if isPlaceholderValue(numStr) {
		return v
	}
	s.session.record("response", entity, 1)
	return "[REDACTED_" + string(entity) + "]"
}

func (s *sseStream) flushProc(key string) []byte {
	f := s.procs[key]
	if f == nil {
		return nil
	}
	tail := string(f.pipe.Flush())
	if tail == "" || f.template == nil || len(f.path) == 0 {
		return nil
	}
	cloned, _ := cloneJSONValue(f.template).(map[string]any)
	if cloned == nil {
		return nil
	}
	clearTextFields(cloned)
	if !setPathValue(cloned, f.path, tail) {
		return nil
	}
	encoded, err := marshalJSONNoEscape(cloned)
	if err != nil {
		return nil
	}
	return []byte(renderSSEBlock(f.prefix, string(encoded)))
}

func (s *sseStream) flushAllProcs() []byte {
	keys := make([]string, 0, len(s.procs))
	for k, f := range s.procs {
		if f.lastUsed > 0 {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		return s.procs[keys[i]].lastUsed < s.procs[keys[j]].lastUsed
	})
	var out []byte
	for _, k := range keys {
		out = append(out, s.flushProc(k)...)
	}
	s.activeKeys = make(map[string]bool)
	return out
}

func clearTextFields(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			switch child := val.(type) {
			case string:
				if textKeys[k] {
					x[k] = ""
				}
			case map[string]any, []any:
				clearTextFields(child)
			}
		}
	case []any:
		for _, item := range x {
			switch item.(type) {
			case map[string]any, []any:
				clearTextFields(item)
			}
		}
	}
}

func setPathValue(root any, path []any, value string) bool {
	if len(path) == 0 {
		return false
	}
	cur := root
	for i, seg := range path {
		last := i == len(path)-1
		if last {
			key, ok := seg.(string)
			if !ok {
				return false
			}
			m, ok := cur.(map[string]any)
			if !ok {
				return false
			}
			m[key] = value
			return true
		}
		switch s := seg.(type) {
		case string:
			m, ok := cur.(map[string]any)
			if !ok {
				return false
			}
			cur = m[s]
		case int:
			arr, ok := cur.([]any)
			if !ok || s < 0 || s >= len(arr) {
				return false
			}
			cur = arr[s]
		default:
			return false
		}
		if cur == nil {
			return false
		}
	}
	return false
}

func cloneJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneJSONValue(val)
		}
		return out
	default:
		return v
	}
}
