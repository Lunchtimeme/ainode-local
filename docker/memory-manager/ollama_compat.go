package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Snapshot the configured IDs at registration. Enrollment mutates Peaks under
// the GPU lane; only read published snapshots from request handlers.
func (m *manager) ollamaCompat(b *backend, next http.Handler) http.Handler {
	if b.Name != "llm" {
		return next
	}
	configured := map[string]bool{}
	for id := range b.Peaks {
		configured[id] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		path := strings.TrimSuffix(r.URL.Path, "/")
		method := "POST"
		switch path {
		case "/api/version", "/api/tags", "/api/ps":
			method = "GET"
		case "/api/show", "/api/chat", "/api/generate", "/api/embed", "/api/embeddings":
		default:
			problem(w, 403, errors.New("unsupported Ollama route; lifecycle operations require the dashboard"))
			return
		}
		if r.Method != method && !(method == "GET" && r.Method == "HEAD") {
			w.Header().Set("Allow", method)
			problem(w, 405, errors.New("method not allowed"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		if path == "/api/version" {
			enc.Encode(map[string]string{"version": "0.6.0-compat"})
			return
		}
		ids := map[string]bool{}
		for id := range configured {
			ids[id] = true
		}
		running := ""
		status, _ := m.published.Load().(map[string]any)
		rows, _ := status["backends"].([]map[string]any)
		for _, row := range rows {
			if row["name"] != b.Name {
				continue
			}
			models, _ := row["models"].([]string)
			for _, id := range models {
				if id != b.Model {
					ids[id] = true
				}
			}
			if row["state"] == "ready" || row["state"] == "busy" {
				running, _ = row["model"].(string)
			}
		}
		if method == "GET" {
			var names []string
			for id := range ids {
				if path == "/api/tags" || id == running {
					names = append(names, id)
				}
			}
			sort.Strings(names)
			models := make([]map[string]any, 0, len(names))
			for _, id := range names {
				models = append(models, map[string]any{"name": id, "model": id, "details": map[string]any{}})
			}
			enc.Encode(map[string]any{"models": models})
			return
		}
		var req ollamaRequest
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
		if err != nil || r.Header.Get("Content-Encoding") != "" || json.Unmarshal(raw, &req) != nil {
			problem(w, 400, errors.New("expected uncompressed JSON up to 64 MiB"))
			return
		}
		id := req.Model
		if id == "" {
			id = req.Name
		}
		if id == "" {
			problem(w, 400, errors.New("model is required"))
			return
		}
		if !ids[id] {
			if strings.HasSuffix(id, ":latest") {
				id = strings.TrimSuffix(id, ":latest")
			} else {
				id += ":latest"
			}
		}
		if !ids[id] {
			problem(w, 404, errors.New("model not found"))
			return
		}
		if path == "/api/show" {
			enc.Encode(map[string]any{"model": id, "name": id, "details": map[string]any{}, "model_info": map[string]any{}, "capabilities": []string{"completion", "tools", "vision"}})
			return
		}
		req.Model = id
		target, body, err := req.translate(path)
		if err != nil {
			problem(w, 400, err)
			return
		}
		data, err := json.Marshal(body)
		if err != nil {
			problem(w, 400, err)
			return
		}
		sub := r.Clone(r.Context())
		sub.URL.Path, sub.URL.RawPath, sub.RequestURI = target, "", target
		sub.URL.RawQuery = ""
		sub.Body = io.NopCloser(bytes.NewReader(data))
		sub.ContentLength = int64(len(data))
		sub.TransferEncoding = nil
		sub.GetBody = nil
		sub.Header.Del("Content-Length")
		sub.Header.Del("Accept-Encoding")
		sub.Header.Set("Content-Type", "application/json")
		sub.Header.Set("Accept", "application/json")
		stream, _ := body["stream"].(bool)
		if stream {
			sub.Header.Set("Accept", "text/event-stream")
		}
		out := &ollamaWriter{dst: w, header: make(http.Header), path: path, model: id, stream: stream, start: time.Now()}
		// ReverseProxy aborts the HTTP connection on a copy failure. Our
		// response has independent framing, so terminate it with an Ollama error.
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					panic(v)
				}
				if !out.failed {
					out.fail(502, "gateway response interrupted")
				}
			}
		}()
		next.ServeHTTP(out, sub)
		out.finish()
	})
}

type ollamaRequest struct {
	Model, Name, Prompt, System, Suffix, Template string
	Raw                                           bool
	Context                                       []int
	Stream                                        *bool
	Input, Format, Think                          any
	Dimensions                                    int
	Images                                        []string
	Messages                                      []struct {
		Role, Content, Thinking string
		Images                  []string
		ToolCalls               []ollamaTool `json:"tool_calls"`
		ToolName                string       `json:"tool_name"`
		ToolID                  string       `json:"tool_call_id"`
	}
	Tools   []json.RawMessage
	Options map[string]any
}
type ollamaTool struct {
	ID       string `json:"id,omitempty"`
	Index    int    `json:"index,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	} `json:"function"`
}

func ollamaContent(text string, images []string) (any, error) {
	if len(images) == 0 {
		return text, nil
	}
	parts := []any{map[string]string{"type": "text", "text": text}}
	for _, image := range images {
		raw, err := base64.StdEncoding.DecodeString(image)
		if err != nil || len(raw) == 0 {
			return nil, errors.New("invalid base64 image")
		}
		mime := http.DetectContentType(raw)
		if !strings.HasPrefix(mime, "image/") {
			return nil, errors.New("unsupported image format")
		}
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:" + mime + ";base64," + image}})
	}
	return parts, nil
}

func (q ollamaRequest) translate(path string) (string, map[string]any, error) {
	body := map[string]any{"model": q.Model}
	if path == "/api/embed" || path == "/api/embeddings" {
		if path == "/api/embeddings" {
			q.Input = q.Prompt
		}
		switch input := q.Input.(type) {
		case string:
			if input == "" {
				return "", nil, errors.New("empty embedding input")
			}
		case []any:
			if len(input) == 0 {
				return "", nil, errors.New("empty embedding batch")
			}
			for _, v := range input {
				if _, ok := v.(string); !ok {
					return "", nil, errors.New("expected text inputs")
				}
			}
		default:
			return "", nil, errors.New("expected input string or array")
		}
		body["input"] = q.Input
		if q.Dimensions > 0 {
			body["dimensions"] = q.Dimensions
		}
		return "/v1/embeddings", body, nil
	}
	body["stream"] = q.Stream == nil || *q.Stream
	for key, v := range q.Options {
		switch key {
		case "num_predict":
			if n, ok := v.(float64); ok && n > 0 {
				body["max_tokens"] = n
			}
		case "temperature", "top_p", "top_k", "min_p", "stop", "seed", "repeat_penalty", "repeat_last_n", "presence_penalty", "frequency_penalty":
			body[key] = v
		}
	}
	switch format := q.Format.(type) {
	case nil:
	case string:
		if format == "json" {
			body["response_format"] = map[string]string{"type": "json_object"}
		} else if format != "" {
			return "", nil, errors.New("unsupported format")
		}
	case map[string]any:
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": format}}
	default:
		return "", nil, errors.New("unsupported format")
	}
	if q.Template != "" || len(q.Context) > 0 {
		return "", nil, errors.New("templates and token contexts are unsupported")
	}
	var messages []map[string]any
	if path == "/api/generate" {
		if q.Prompt == "" && len(q.Images) == 0 {
			return "", nil, errors.New("load/unload requests are unsupported")
		}
		if q.Raw || q.Suffix != "" {
			if q.System != "" || len(q.Images) > 0 {
				return "", nil, errors.New("raw or suffix generation cannot use system or images")
			}
			body["prompt"] = q.Prompt
			if q.Suffix != "" {
				body["suffix"] = q.Suffix
			}
			return "/v1/completions", body, nil
		}
		if q.System != "" {
			messages = append(messages, map[string]any{"role": "system", "content": q.System})
		}
		content, err := ollamaContent(q.Prompt, q.Images)
		if err != nil {
			return "", nil, err
		}
		messages = append(messages, map[string]any{"role": "user", "content": content})
	} else {
		if len(q.Messages) == 0 {
			return "", nil, errors.New("messages are required; load/unload requests are unsupported")
		}
		var pending []ollamaTool
		for i, msg := range q.Messages {
			content, err := ollamaContent(msg.Content, msg.Images)
			if err != nil {
				return "", nil, err
			}
			item := map[string]any{"role": msg.Role, "content": content}
			if msg.Thinking != "" {
				item["reasoning_content"] = msg.Thinking
			}
			for j, call := range msg.ToolCalls {
				if call.ID == "" {
					call.ID = fmt.Sprintf("call_%d_%d", i, j)
				}
				call.Type = "function"
				if _, ok := call.Function.Arguments.(string); !ok {
					args, _ := json.Marshal(call.Function.Arguments)
					call.Function.Arguments = string(args)
				}
				msg.ToolCalls[j] = call
				pending = append(pending, call)
			}
			if len(msg.ToolCalls) > 0 {
				item["tool_calls"] = msg.ToolCalls
			}
			if msg.Role == "tool" {
				for j, call := range pending {
					if msg.ToolID != "" && msg.ToolID != call.ID || msg.ToolID == "" && msg.ToolName != "" && msg.ToolName != call.Function.Name {
						continue
					}
					msg.ToolID = call.ID
					pending = append(pending[:j], pending[j+1:]...)
					break
				}
				if msg.ToolID == "" {
					return "", nil, errors.New("unmatched tool result")
				}
				item["tool_call_id"] = msg.ToolID
			}
			messages = append(messages, item)
		}
	}
	body["messages"] = messages
	if len(q.Tools) > 0 {
		body["tools"] = q.Tools
	}
	if think, ok := q.Think.(bool); ok {
		body["chat_template_kwargs"] = map[string]bool{"enable_thinking": think}
	}
	return "/v1/chat/completions", body, nil
}

// Keep upstream headers private (notably Content-Length). Process SSE lines
// synchronously so backpressure and cancellation stay on the gateway request.
type ollamaWriter struct {
	dst                               http.ResponseWriter
	header                            http.Header
	status                            int
	model, path, reason               string
	stream, sent, ended, failed, seen bool
	start                             time.Time
	buf                               bytes.Buffer
	usage                             ollamaUsage
	calls                             []ollamaTool
}
type ollamaUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
}
type ollamaDelta struct {
	Content   string
	Reasoning string       `json:"reasoning_content"`
	Calls     []ollamaTool `json:"tool_calls"`
}

func (o *ollamaWriter) Header() http.Header { return o.header }
func (o *ollamaWriter) WriteHeader(code int) {
	if code >= 200 && o.status == 0 {
		o.status = code
	}
}

// ReverseProxy may call Flush concurrently. Only flush complete NDJSON records.
func (o *ollamaWriter) Unwrap() http.ResponseWriter { return o.dst }
func (o *ollamaWriter) Flush()                      {}
func (o *ollamaWriter) Write(p []byte) (int, error) {
	o.WriteHeader(200)
	n := len(p)
	if !o.stream || o.status >= 300 {
		if o.buf.Len()+n > 64<<20 {
			o.fail(502, "gateway response too large")
			return 0, errors.New("gateway response too large")
		}
		return o.buf.Write(p)
	}
	for len(p) > 0 && !o.ended && !o.failed {
		line, rest, complete := bytes.Cut(p, []byte("\n"))
		if o.buf.Len()+len(line) > 16<<20 {
			o.fail(502, "gateway event too large")
			return 0, errors.New("gateway event too large")
		}
		o.buf.Write(line)
		if !complete {
			break
		}
		o.event(o.buf.Bytes())
		o.buf.Reset()
		p = rest
	}
	if o.failed {
		return 0, errors.New("Ollama stream failed")
	}
	return n, nil
}
func (o *ollamaWriter) fail(code int, msg string) {
	o.failed = true
	if o.sent {
		json.NewEncoder(o.dst).Encode(map[string]string{"error": msg})
		return
	}
	problem(o.dst, code, errors.New(msg))
}
func (o *ollamaWriter) event(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] == ':' || bytes.HasPrefix(line, []byte("event:")) {
		return
	}
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if string(line) == "[DONE]" {
		o.ended = true
		return
	}
	if len(line) > 0 {
		o.decode(line)
	}
}
func (o *ollamaWriter) finish() {
	if o.failed {
		return
	}
	if !o.stream || o.status >= 300 {
		o.decode(o.buf.Bytes())
		return
	}
	if !o.ended {
		o.event(o.buf.Bytes())
	}
	if o.failed {
		return
	}
	if !o.seen || !o.ended && o.reason == "" {
		o.fail(502, "incomplete gateway stream")
		return
	}
	o.emit(ollamaDelta{}, true)
}
func (o *ollamaWriter) decode(raw []byte) {
	var res struct {
		Error any
		Usage *ollamaUsage
		Data  []struct {
			Index     *int
			Embedding []float64
		}
		Choices []struct {
			Message, Delta *ollamaDelta
			Text           *string
			Reason         string `json:"finish_reason"`
		}
	}
	err := json.Unmarshal(raw, &res)
	if o.status >= 300 || res.Error != nil || err != nil {
		code := o.status
		if code < 400 {
			code = 502
		}
		msg, _ := res.Error.(string)
		if e, ok := res.Error.(map[string]any); ok {
			msg, _ = e["message"].(string)
		}
		if msg == "" {
			msg = "invalid gateway response"
		}
		o.fail(code, msg)
		return
	}
	if res.Usage != nil {
		o.usage = *res.Usage
	}
	if o.path == "/api/embed" || o.path == "/api/embeddings" {
		if len(res.Data) == 0 {
			o.fail(502, "missing embeddings")
			return
		}
		vectors := make([][]float64, len(res.Data))
		for i, v := range res.Data {
			if v.Index != nil {
				i = *v.Index
			}
			if i < 0 || i >= len(vectors) || vectors[i] != nil || len(v.Embedding) == 0 {
				o.fail(502, "invalid embeddings")
				return
			}
			vectors[i] = v.Embedding
		}
		if o.path == "/api/embeddings" {
			json.NewEncoder(o.dst).Encode(map[string]any{"embedding": vectors[0]})
			return
		}
		json.NewEncoder(o.dst).Encode(map[string]any{"model": o.model, "embeddings": vectors, "prompt_eval_count": o.usage.Prompt, "total_duration": time.Since(o.start).Nanoseconds()})
		return
	}
	if len(res.Choices) == 0 {
		if !o.stream || res.Usage == nil {
			o.fail(502, "missing gateway choices")
		}
		return
	}
	c := res.Choices[0]
	if c.Reason != "" {
		o.reason = c.Reason
	}
	var d ollamaDelta
	switch {
	case c.Message != nil:
		d = *c.Message
	case c.Delta != nil:
		d = *c.Delta
	case c.Text != nil:
		d.Content = *c.Text
	default:
		if !o.stream || c.Reason == "" {
			o.fail(502, "missing gateway message")
			return
		}
	}
	o.seen = true
	// Tool arguments are JSON strings split at arbitrary token boundaries.
	for i, part := range d.Calls {
		if c.Delta != nil {
			i = part.Index
		}
		if i < 0 || i > 128 {
			o.fail(502, "invalid tool index")
			return
		}
		for len(o.calls) <= i {
			o.calls = append(o.calls, ollamaTool{})
		}
		call := &o.calls[i]
		if part.ID != "" {
			call.ID = part.ID
		}
		call.Function.Name += part.Function.Name

		switch args := part.Function.Arguments.(type) {
		case string:
			buf, _ := call.Function.Arguments.(*bytes.Buffer)
			if buf == nil {
				buf = new(bytes.Buffer)
				call.Function.Arguments = buf
			}
			buf.WriteString(args)
		case nil:
		default:
			call.Function.Arguments = args
		}
	}
	if !o.stream || d.Content != "" || d.Reasoning != "" {
		d.Calls = nil // only emit assembled calls
		o.emit(d, !o.stream)
	}
}
func (o *ollamaWriter) completeTools() bool {
	for i := range o.calls {
		f := &o.calls[i].Function
		if args, ok := f.Arguments.(*bytes.Buffer); ok {
			var object map[string]any
			if json.Unmarshal(args.Bytes(), &object) != nil || object == nil {
				o.fail(502, "invalid tool arguments")
				return false
			}
			f.Arguments = object
		}
		if obj, ok := f.Arguments.(map[string]any); f.Name == "" || !ok || obj == nil {
			o.fail(502, "incomplete tool call")
			return false
		}
	}
	return true
}

func (o *ollamaWriter) emit(d ollamaDelta, done bool) {
	if done && len(o.calls) > 0 {
		if !o.completeTools() {
			return
		}
		if o.stream {
			o.emit(ollamaDelta{Calls: o.calls}, false)
			if o.failed {
				return
			}
		} else {
			d.Calls = o.calls
		}
	}
	out := map[string]any{"model": o.model, "created_at": time.Now().UTC(), "done": done}
	if done {
		if o.reason == "" || o.reason == "tool_calls" {
			o.reason = "stop"
		}
		out["done_reason"] = o.reason
		out["prompt_eval_count"] = o.usage.Prompt
		out["eval_count"] = o.usage.Completion
		out["total_duration"] = time.Since(o.start).Nanoseconds()
	}
	msg := out
	if o.path == "/api/chat" {
		msg = map[string]any{"role": "assistant", "content": d.Content}
		out["message"] = msg
	} else {
		out["response"] = d.Content
	}
	if d.Reasoning != "" {
		msg["thinking"] = d.Reasoning
	}
	if len(d.Calls) > 0 {
		msg["tool_calls"] = d.Calls
	}
	if o.stream && !o.sent {
		o.dst.Header().Set("Content-Type", "application/x-ndjson")
	}
	o.sent = true
	if err := json.NewEncoder(o.dst).Encode(out); err != nil {
		o.failed = true
		return
	}
	if o.stream {
		http.NewResponseController(o.dst).Flush()
	}
}
