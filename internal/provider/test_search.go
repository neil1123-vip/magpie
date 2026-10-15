package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// TestSearch checks Anthropic Messages and Codex web.run on the provider,
// without the gateway's search fallback.
func (p Provider) TestSearch(ctx context.Context, picked []string) ([]Result, error) {
	if p.Account != nil {
		return nil, errors.New("native search detection is for API-key providers")
	}
	if p.Anthropic == "" && p.Responses == "" {
		return nil, errors.New("configure an Anthropic or Responses URL first")
	}
	q, err := p.detecting("")
	if err != nil {
		return nil, err
	}
	ctx = q.Via(ctx)
	if len(picked) > 0 {
		q.Models = picked
	}
	var out []Result
	for _, proto := range []Protocol{Anthropic, Responses} {
		if q.Base(proto) == "" {
			continue
		}
		key, ok := q.keyFor(proto)
		trial := q
		if ok && len(trial.Exposed()) == 0 && len(trial.Available()) == 0 {
			list := key.WithKey(KeyAccount{Key: key.Key, Protocol: proto})
			list.ID, list.Gemini = "", "" // Discover only this API, without saving auth.
			trial.Models = list.detectModels(list.Via(ctx))
		}
		model := trial.testModel(key, proto)
		if !ok {
			out = append(out, Result{Protocol: proto, Model: model, Error: "no key is on for this endpoint"})
			continue
		}
		out = append(out, key.testSearch(ctx, proto, model))
	}
	return out, nil
}

func (p Provider) testSearch(ctx context.Context, proto Protocol, model string) (r Result) {
	r = Result{Protocol: proto, Model: model}
	if model == "" {
		r.Error = "no model to try: expose one, or refresh the model list"
		return
	}
	ctx, cancel := context.WithTimeout(p.Via(ctx), 45*time.Second)
	defer cancel()
	start := time.Now()
	defer func() { r.Millis = time.Since(start).Milliseconds() }()
	const query = "official Go programming language website"
	sent := UpstreamName(p, model)
	body := map[string]any{"model": sent}
	url := strings.TrimRight(p.Base(proto), "/")
	if proto == Anthropic {
		url += "/v1/messages"
		body["stream"] = true
		body["max_tokens"] = 2048
		body["messages"] = []any{map[string]any{"role": "user", "content": "Use web_search to search the web for the " + query + ". Then answer with its URL in one sentence."}}
		body["tools"] = []any{map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": 1}}
	} else {
		url += "/alpha/search"
		body["id"] = randomUUID()
		body["commands"] = map[string]any{"search_query": []map[string]string{{"q": query}}}
		body["settings"] = map[string]any{"allowed_callers": []string{"direct"}, "external_web_access": true}
		body["max_output_tokens"] = 10000
		p.ExtraBody = nil // The gateway sends Codex's standalone search body as it came.
	}
	b, err := json.Marshal(body)
	if err != nil {
		r.Error = err.Error()
		return
	}
	ctx, b = p.tested(ctx, sent, url, string(b))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		r.Error = err.Error()
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if proto == Anthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if err = p.Sign(ctx, req, proto, b); err != nil {
		r.Error = err.Error()
		return
	}
	res, err := p.Do(http.DefaultClient, req)
	if err == nil && proto == Anthropic {
		transient := p
		transient.ID = "" // A probe may retry auth, but must not save it.
		res, err = RetryOneAuth(transient, req, res, func(r *http.Request) (*http.Response, error) { return p.Do(http.DefaultClient, r) })
	}
	if err != nil {
		r.Error = strings.TrimPrefix(err.Error(), "Post \""+url+"\": ")
		return
	}
	defer res.Body.Close()
	r.Status = res.StatusCode
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		r.Error = APIError(b, res.Status)
		return
	}
	r.OK, err = nativeSearchAnswer(res.Body, proto, strings.Contains(res.Header.Get("Content-Type"), "text/event-stream"))
	if err != nil {
		r.Error = err.Error()
	}
	return
}

// Read the whole reply, since search can fail inside an HTTP 200.
func nativeSearchAnswer(r io.Reader, proto Protocol, stream bool) (bool, error) {
	const limit = 2 << 20
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return false, err
	}
	if len(b) > limit {
		return false, errors.New("search response is too large")
	}
	if proto == Responses {
		return codexSearchAnswer(b)
	}
	found, completed := false, !stream
	calls := map[string]bool{}
	var failure error
	block := func(v gjson.Result) {
		switch v.Get("type").String() {
		case "server_tool_use":
			if v.Get("name").String() == "web_search" && v.Get("id").String() != "" {
				calls[v.Get("id").String()] = true
			}
		case "web_search_tool_result":
			content := v.Get("content")
			if content.Get("type").String() == "web_search_tool_result_error" {
				failure = errors.New("web_search: " + content.Get("error_code").String())
			}
			if calls[v.Get("tool_use_id").String()] {
				for _, hit := range content.Array() {
					if hit.Get("type").String() == "web_search_result" && hit.Get("url").String() != "" {
						found = true
					}
				}
			}
		}
	}
	read := func(b []byte) error {
		if !gjson.ValidBytes(b) {
			return errors.New("invalid JSON in the search response")
		}
		v := gjson.ParseBytes(b)
		switch v.Get("type").String() {
		case "error":
			return errors.New(APIError(b, "search request failed"))
		case "response.failed", "response.incomplete":
			return errors.New(APIError([]byte(v.Get("response").Raw), "search request failed"))
		case "message_stop":
			completed = true
		}
		for _, path := range []string{"", "response"} {
			reply := v
			if path != "" {
				reply = v.Get(path)
			}
			if e := reply.Get("error"); e.Exists() && e.Type != gjson.Null {
				return errors.New(APIError([]byte(reply.Raw), "search request failed"))
			}
			if status := reply.Get("status").String(); status == "failed" || status == "incomplete" {
				return errors.New(APIError([]byte(reply.Raw), "search request failed"))
			} else if status != "" && status != "completed" {
				continue
			}
			block(reply.Get("item"))
			block(reply.Get("content_block"))
			for _, list := range []string{"output", "content"} {
				for _, item := range reply.Get(list).Array() {
					block(item)
				}
			}
		}
		return nil
	}
	if stream {
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64*1024), limit+1)
		var data bytes.Buffer
		dispatch := func() error {
			defer data.Reset()
			if data.Len() == 0 || strings.TrimSpace(data.String()) == "[DONE]" {
				return nil
			}
			return read(data.Bytes())
		}
		for sc.Scan() {
			if len(sc.Bytes()) == 0 {
				if err := dispatch(); err != nil {
					return false, err
				}
				continue
			}
			if field, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				if data.Len() != 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(field, " "))
			}
		}
		if err := sc.Err(); err != nil {
			return false, err
		}
		if err := dispatch(); err != nil {
			return false, err
		}
		if !completed {
			return false, errors.New("search response ended before completion")
		}
	} else {
		if err := read(b); err != nil {
			return false, err
		}
	}
	if failure != nil {
		return false, failure
	}
	return found, nil
}

func codexSearchAnswer(b []byte) (bool, error) {
	var reply struct {
		Output          string            `json:"output"`
		EncryptedOutput *string           `json:"encrypted_output"`
		Results         []json.RawMessage `json:"results"`
		Error           json.RawMessage   `json:"error"`
	}
	if err := json.Unmarshal(b, &reply); err != nil {
		return false, errors.New("invalid Codex search response")
	}
	if len(reply.Error) > 0 && !bytes.Equal(reply.Error, []byte("null")) {
		return false, errors.New(APIError(b, "search request failed"))
	}
	if strings.TrimSpace(reply.Output) == "" {
		return false, nil
	}
	for _, result := range reply.Results {
		if searchResultURL(gjson.GetBytes(result, "url").String()) {
			return true, nil
		}
	}
	// Older Codex search replies can carry only the cited pages in output.
	var link string
	for line := range strings.Lines(reply.Output) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "\ue200cite\ue202") && searchResultURL(link) {
			return true, nil
		}
		link = ""
		if i := strings.LastIndex(line, " ("); i > 0 && strings.HasSuffix(line, ")") {
			link = line[i+2 : len(line)-1]
		}
	}
	return false, nil
}

func searchResultURL(link string) bool {
	u, err := url.Parse(link)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}
