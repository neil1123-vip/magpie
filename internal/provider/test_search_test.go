package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/tidwall/gjson"
)

const searchMessage = `{"content":[{"type":"server_tool_use","id":"search-1","name":"web_search","input":{"query":"Go"}},{"type":"web_search_tool_result","tool_use_id":"search-1","content":[{"type":"web_search_result","url":"https://go.dev","title":"Go"}]}]}`
const codexSearchResponse = `{"encrypted_output":null,"output":"Go (https://go.dev)","results":[{"type":"text_result","ref_id":"turn0search0","url":"https://go.dev"}]}`
const oldSearchResponse = `{"status":"completed","output":[{"type":"web_search_call","id":"search-1","status":"completed","action":{"type":"search","query":"Go"}}]}`
const searchMessageStream = "data: " + `{"type":"content_block_start","content_block":{"type":"server_tool_use","id":"s","name":"web_search"}}` + "\n\ndata: " + `{"type":"content_block_start","content_block":{"type":"web_search_tool_result","tool_use_id":"s","content":[{"type":"web_search_result","url":"https://go.dev"}]}}` + "\n\n"
const completedSearchMessageStream = searchMessageStream + "data: {\"type\":\"message_stop\"}\n\n"

func TestNativeSearchEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		proto      Protocol
		stream, ok bool
		err        string
	}{
		{"messages", searchMessage, Anthropic, false, true, ""},
		{"Codex web.run", codexSearchResponse, Responses, false, true, ""},
		{"legacy Codex web.run", `{"output":"Go (https://go.dev)\n\ue200cite\ue202turn0search0\ue201 [wordlim: 200] The Go programming language"}`, Responses, false, true, ""},
		{"old Responses tool", oldSearchResponse, Responses, false, false, "invalid Codex search response"},
		{"Codex diagnostic", `{"output":"web search failed (https://example.com/status)","results":[]}`, Responses, false, false, ""},
		{"only encrypted output", `{"encrypted_output":"ciphertext"}`, Responses, false, false, ""},
		{"Codex missing output", strings.Replace(codexSearchResponse, `"output":"Go (https://go.dev)",`, "", 1), Responses, false, false, ""},
		{"Codex invalid URL", strings.ReplaceAll(codexSearchResponse, "https://go.dev", "https:///go.dev"), Responses, false, false, ""},
		{"Codex invalid results type", `{"output":"Go","results":"https://go.dev"}`, Responses, false, false, "invalid Codex search response"},
		{"Codex embedded error with results", strings.Replace(codexSearchResponse, `"encrypted_output":null`, `"error":{"message":"search lost"}`, 1), Responses, false, false, "search lost"},
		{"Codex HTML", `<html>error</html>`, Responses, false, false, "invalid Codex search response"},
		{"plain answer", `{"content":[{"type":"text","text":"I searched https://go.dev"}]}`, Anthropic, false, false, ""},
		{"tool announced", `{"content":[{"type":"server_tool_use","id":"s","name":"web_search"}]}`, Anthropic, false, false, ""},
		{"unmatched result", `{"content":[{"type":"web_search_tool_result","tool_use_id":"unknown","content":[{"type":"web_search_result","url":"https://go.dev"}]}]}`, Anthropic, false, false, ""},
		{"empty results", `{"content":[{"type":"server_tool_use","id":"s","name":"web_search"},{"type":"web_search_tool_result","tool_use_id":"s","content":[]}]}`, Anthropic, false, false, ""},
		{"tool error in 200", `{"content":[{"type":"server_tool_use","id":"s","name":"web_search"},{"type":"web_search_tool_result","tool_use_id":"s","content":{"type":"web_search_tool_result_error","error_code":"unavailable"}}]}`, Anthropic, false, false, "unavailable"},
		{"Anthropic HTML", `<html>error</html>`, Anthropic, false, false, "invalid JSON"},
		{"wrong protocol", searchMessage, Responses, false, false, ""},
		{"message stream", completedSearchMessageStream + "data: [DONE]\n\n", Anthropic, true, true, ""},
		{"multiline event", strings.Replace(completedSearchMessageStream, `,"content_block":`, ",\ndata: \"content_block\":", 1), Anthropic, true, true, ""},
		{"event at EOF", strings.TrimSuffix(completedSearchMessageStream, "\n\n"), Anthropic, true, true, ""},
		{"message without completion", searchMessageStream, Anthropic, true, false, "before completion"},
		{"late stream error", completedSearchMessageStream + "data: " + `{"type":"error","error":{"message":"upstream search failed"}}` + "\n\n", Anthropic, true, false, "upstream search failed"},
		{"truncated stream JSON", "data: {\"type\":", Anthropic, true, false, "invalid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := nativeSearchAnswer(strings.NewReader(tc.body), tc.proto, tc.stream)
			if ok != tc.ok || (tc.err == "" && err != nil) || (tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err))) {
				t.Fatalf("got %v, %v; want %v, %q", ok, err, tc.ok, tc.err)
			}
		})
	}
}

func TestNativeSearchReadLimits(t *testing.T) {
	const limit = 2 << 20
	for _, stream := range []bool{false, true} {
		body, proto := codexSearchResponse, Responses
		if stream {
			body, proto = completedSearchMessageStream+":", Anthropic
		}
		for _, extra := range []int{0, 1} {
			padded := body + strings.Repeat(" ", limit-len(body)+extra)
			ok, err := nativeSearchAnswer(strings.NewReader(padded), proto, stream)
			if extra == 0 && (!ok || err != nil) {
				t.Fatalf("exact limit (stream %v): %v, %v", stream, ok, err)
			}
			if extra == 1 && (ok || err == nil || !strings.Contains(err.Error(), "too large")) {
				t.Fatalf("over limit (stream %v): %v, %v", stream, ok, err)
			}
		}
	}
	padded := completedSearchMessageStream + strings.Repeat("\r\n", limit/2)
	if ok, err := nativeSearchAnswer(strings.NewReader(padded), Anthropic, true); ok || err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("CRLF over limit: %v, %v", ok, err)
	}
	broken := errors.New("search disconnected")
	if ok, err := nativeSearchAnswer(io.MultiReader(strings.NewReader(codexSearchResponse), iotest.ErrReader(broken)), Responses, false); ok || !errors.Is(err, broken) {
		t.Fatalf("read failure: %v, %v", ok, err)
	}
}

func TestProviderNativeSearch(t *testing.T) {
	detectHome(t)
	for _, proto := range []Protocol{Anthropic, Responses} {
		t.Run(string(proto), func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				posts++
				b, _ := io.ReadAll(r.Body)
				var body map[string]any
				if err := json.Unmarshal(b, &body); err != nil {
					t.Error(err)
				}
				if body["model"] != "claude-test" || r.Header.Get("X-Relay") != "typed" {
					t.Errorf("form not respected: %s, headers %v", b, r.Header)
				}
				session := r.Header.Get("X-Session")
				if !strings.HasPrefix(session, "magpie-test-") || r.Header.Get("X-Thread") != session {
					t.Errorf("conversation differs in body and headers: %s, headers %v", b, r.Header)
				}
				if r.Header.Get("Authorization") != "Bearer sk-test" {
					t.Error("missing auth")
				}
				if proto == Anthropic {
					if r.URL.Path != "/v1/messages" || r.Header.Get("anthropic-version") != "2023-06-01" || !strings.Contains(string(b), `"web_search_20250305"`) {
						t.Errorf("not an Anthropic search: %s %s", r.URL.Path, b)
					}
					if body["stream"] != true || body["relay_field"] != "kept" || body["session"] != session {
						t.Errorf("Anthropic body did not use the draft and session: %s", b)
					}
					io.WriteString(w, searchMessage)
				} else {
					if r.URL.Path != "/v1/alpha/search" || r.Header.Get("anthropic-version") != "" || gjson.GetBytes(b, "commands.search_query.0.q").String() != "official Go programming language website" || gjson.GetBytes(b, "id").String() == "" {
						t.Errorf("not a Codex web.run search: %s %s", r.URL.Path, b)
					}
					if body["stream"] != nil || body["tools"] != nil || body["relay_field"] != nil || body["session"] != nil {
						t.Errorf("model body fields went to the standalone endpoint: %s", b)
					}
					io.WriteString(w, codexSearchResponse)
				}
			}))
			defer srv.Close()
			p := Provider{ID: "relay", Key: "sk-test", Models: []string{"claude-old"},
				Headers:   map[string]string{"X-Relay": "typed", "X-Session": "${sessionId}", "X-Thread": "${threadId}"},
				ExtraBody: ExtraBody{"relay_field": json.RawMessage(`"kept"`), "session": json.RawMessage(`"${sessionId}"`)}}
			if proto == Anthropic {
				p.Anthropic = srv.URL
			} else {
				p.Responses = srv.URL + "/v1/"
				p.ExtraBody["!commands"] = json.RawMessage(`{"open":[{"ref_id":"https://go.dev"}]}`)
			}
			got, err := p.TestSearch(context.Background(), []string{"claude-test"})
			if err != nil || len(got) != 1 || !got[0].OK || got[0].Model != "claude-test" || posts != 1 {
				t.Fatalf("got %+v, %v; posts %d", got, err, posts)
			}
		})
	}
	t.Run("HTTP failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/responses" {
				io.WriteString(w, oldSearchResponse)
				return
			}
			http.Error(w, `{"error":{"message":"search endpoint unsupported"}}`, http.StatusNotFound)
		}))
		defer srv.Close()
		got, err := (Provider{Responses: srv.URL + "/v1", Key: "sk-test"}).TestSearch(context.Background(), []string{"gpt-test"})
		if err != nil || len(got) != 1 || got[0].OK || got[0].Status != 404 || got[0].Error != "search endpoint unsupported" {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("no native API", func(t *testing.T) {
		if _, err := (Provider{Chat: "http://127.0.0.1"}).TestSearch(context.Background(), nil); err == nil {
			t.Fatal("a Chat-only endpoint cannot prove native search")
		}
	})
}

func TestNativeProbeModelDiscoveryUsesProtocolKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		proto Protocol
		probe func(Provider, context.Context, []string) ([]Result, error)
	}{
		{"search responses", Responses, Provider.TestSearch},
		{"search anthropic", Anthropic, Provider.TestSearch},
		{"compaction", Responses, Provider.TestCompaction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detectHome(t)
			dialed := dialsOut(t)
			var lists, codexLists, posts atomic.Int32
			wantCodexLists := int32(1)
			host, model, body := "responses.invalid", "gpt-discovered", codexSearchResponse
			if tc.proto == Anthropic {
				host, model, body = "anthropic.invalid", "claude-discovered", searchMessage
				wantCodexLists = 0
			} else if tc.name == "compaction" {
				body = compactionResponse
			}
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host != host || r.Header.Get("Authorization") != "Bearer sk-probe" {
					t.Errorf("wrong endpoint or key: %s %s", r.URL, r.Header.Get("Authorization"))
					http.Error(w, "wrong key", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
					if r.URL.Query().Get("client_version") != "" {
						codexLists.Add(1)
					} else {
						lists.Add(1)
					}
					io.WriteString(w, `{"data":[{"id":"`+model+`"}]}`)
					return
				}
				if r.Method != http.MethodPost {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				posts.Add(1)
				var got struct{ Model string }
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got.Model != model {
					t.Errorf("discovered model: %+v, %v", got, err)
				}
				io.WriteString(w, body)
			}))
			defer proxy.Close()
			p := Provider{
				ID: "relay", Key: "sk-other", KeyProtocol: Chat,
				Responses: "http://responses.invalid/v1", Anthropic: "http://anthropic.invalid",
				Keys:  []KeyAccount{{Key: "sk-probe", Protocol: tc.proto}},
				Proxy: "http://127.0.0.1:1", AccountProxies: map[string]string{KeyID("sk-probe"): proxy.URL},
			}
			if tc.proto == Anthropic {
				p.Responses = ""
			} else {
				p.Anthropic = ""
			}
			got, err := tc.probe(p, context.Background(), nil)
			if err != nil || len(got) != 1 || !got[0].OK || got[0].Model != model || lists.Load() != 1 || codexLists.Load() != wantCodexLists || posts.Load() != 1 {
				t.Fatalf("got %+v, %v; lists %d, Codex lists %d (want %d), posts %d", got, err, lists.Load(), codexLists.Load(), wantCodexLists, posts.Load())
			}
			if out := dialed(); len(out) != 0 {
				t.Fatalf("probe bypassed the key's proxy: %v", out)
			}
			if _, err := os.Stat(Path()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("probe wrote providers.json: %v", err)
			}
		})
	}
}
