package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/sub2api"
)

const sub2apiCorrelationID = "7596f783-c7b4-4dd3-8022-2b95fe712ba7"

func TestSub2APIRequestUsesTheActualCredential(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		headers            http.Header
		want               bool
	}{
		{"chat", "POST", "/v1/chat/completions", http.Header{"Authorization": {"Bearer sk-test"}}, true},
		{"responses", "POST", "/v1/responses", http.Header{"Authorization": {"Bearer sk-test"}}, true},
		{"messages", "POST", "/v1/messages", http.Header{"Authorization": {"Bearer sk-test"}, "X-Api-Key": {"sk-test"}}, true},
		{"one-auth-retry", "POST", "/v1/messages", http.Header{"X-Api-Key": {"sk-test"}}, true},
		{"user-header-case", "POST", "/v1/responses", http.Header{"authorization": {"Bearer sk-test"}}, true},
		{"models", "GET", "/v1/models", http.Header{"Authorization": {"Bearer sk-test"}}, false},
		{"count-tokens", "POST", "/v1/messages/count_tokens", http.Header{"X-Api-Key": {"sk-test"}}, false},
		{"billing", "POST", "/v1/sub2api/billing", http.Header{"Authorization": {"Bearer sk-test"}}, false},
		{"overridden-key", "POST", "/v1/responses", http.Header{"Authorization": {"Bearer sk-other"}}, false},
		{"conflicting-credentials", "POST", "/v1/messages", http.Header{"Authorization": {"Bearer sk-test"}, "X-Api-Key": {"sk-other"}}, false},
		{"duplicate-header-case", "POST", "/v1/responses", http.Header{"Authorization": {"Bearer sk-test"}, "authorization": {"Bearer sk-other"}}, false},
		{"multiple-values", "POST", "/v1/responses", http.Header{"Authorization": {"Bearer sk-test", "Bearer sk-other"}}, false},
		{"no-auth", "POST", "/v1/responses", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://panel.example"+tc.path, nil)
			req.Header = tc.headers
			if got := sub2apiKeyRequest(req, "sk-test"); got != tc.want {
				t.Fatalf("eligible = %t, want %t", got, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest("POST", "https://panel.example/v1/responses", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer sk-test")
	if sub2apiKeyRequest(req, "sk-test") {
		t.Fatal("a canceled request became identity evidence")
	}
}

func TestSub2APIClientRequestIDMustBeOneServerUUID(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    http.Header
		want string
	}{
		{"server-id", http.Header{"X-Client-Request-Id": {sub2apiCorrelationID}}, sub2apiCorrelationID},
		{"server-lowercase", http.Header{"x-client-request-id": {sub2apiCorrelationID}}, sub2apiCorrelationID},
		{"missing", nil, ""},
		{"vendor-id", http.Header{"X-Request-Id": {sub2apiCorrelationID}}, ""},
		{"not-uuid", http.Header{"X-Client-Request-Id": {"client-chosen"}}, ""},
		{"nil-uuid", http.Header{"X-Client-Request-Id": {"00000000-0000-0000-0000-000000000000"}}, ""},
		{"multiple", http.Header{"X-Client-Request-Id": {sub2apiCorrelationID, sub2apiCorrelationID}}, ""},
		{"duplicate-case", http.Header{"X-Client-Request-Id": {sub2apiCorrelationID}, "x-client-request-id": {sub2apiCorrelationID}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sub2apiClientRequestID(tc.h); got != tc.want {
				t.Fatalf("ID = %q, want %q", got, tc.want)
			}
		})
	}
}

// The real Provider.Do hook must supply the monitor's evidence, while failed,
// redirected and superseded requests cannot authorize a local group change.
func TestSub2APIRequestAutomaticallyIdentifiesMaskedKey(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Sub2API session storage requires Windows DPAPI")
	}
	for _, mode := range []string{"success", "control-lock-held", "same-path-redirect", "failed", "request-header-only", "different-path-redirect", "different-origin", "stale-generation", "canceled", "transport-error"} {
		t.Run(mode, func(t *testing.T) {
			isolate(t)
			priceHome(t)
			panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/auth/login":
					io.WriteString(w, `{"access_token":"test-panel-access","refresh_token":"test-panel-refresh"}`)
				case "/api/v1/auth/me":
					io.WriteString(w, `{"data":{"id":42}}`)
				case "/v1/responses":
					if mode == "same-path-redirect" && r.URL.RawQuery == "" {
						http.Redirect(w, r, "/v1/responses?landed=1", http.StatusTemporaryRedirect)
						return
					}
					if mode == "different-path-redirect" {
						http.Redirect(w, r, "/other/responses", http.StatusTemporaryRedirect)
						return
					}
					if mode == "failed" {
						w.Header().Set("X-Client-Request-ID", sub2apiCorrelationID)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if mode != "request-header-only" {
						w.Header().Set("X-Client-Request-ID", sub2apiCorrelationID)
					}
					io.WriteString(w, `{"id":"resp_test","output":[]}`)
				case "/other/responses":
					w.Header().Set("X-Client-Request-ID", sub2apiCorrelationID)
					io.WriteString(w, `{"id":"resp_test","output":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(panel.Close)
			session, _, err := Sub2APIServices()
			if err != nil {
				t.Fatal(err)
			}
			login := func() sub2api.AccountView {
				t.Helper()
				result, err := session.Login(t.Context(), sub2api.LoginRequest{Base: panel.URL, Proxy: "direct", Email: "test@example.test", Password: "test-password", Target: "request-test", Revision: "request-revision"})
				if err != nil {
					t.Fatal(err)
				}
				return *result.Account
			}
			a := login()
			var usageReads atomic.Int32
			monitor, err := sub2api.NewMonitor(filepath.Join(appdir.Config(), "sub2api-local"), func(_ context.Context, _, path string) ([]byte, error) {
				switch {
				case path == "/api/v1/groups/available":
					return []byte(`{"data":[{"id":43,"name":"GPT 不降智","rate_multiplier":0.09}]}`), nil
				case strings.HasPrefix(path, "/api/v1/keys?"):
					return []byte(`{"data":{"items":[{"id":28596,"key_masked":"sk-***","group_id":43}],"total":1,"page":1,"page_size":100}}`), nil
				case strings.HasPrefix(path, "/api/v1/usage?"):
					usageReads.Add(1)
					return []byte(fmt.Sprintf(`{"data":{"items":[{"id":80,"request_id":"client:%s","api_key_id":28596,"group_id":43}],"total":1,"page":1,"page_size":100}}`, sub2apiCorrelationID)), nil
				case path == "/api/v1/keys/28596":
					return []byte(`{"data":{"id":28596,"key_masked":"sk-***","group_id":43,"group_ids":[43]}}`), nil
				default:
					return nil, &sub2api.Error{Kind: sub2api.KindTemporary, Status: http.StatusNotFound, Message: "test has no observations"}
				}
			}, func(context.Context, sub2api.Target, sub2api.Key) ([]byte, error) {
				return []byte(`{"effective_rate_multiplier":0.09}`), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			target := sub2api.Target{ID: "request-test", Site: a.Base, SessionID: a.ID, Generation: a.Generation, Context: "panel-network",
				Keys: []sub2api.Key{{ID: keyID("sk-test"), Value: "sk-test", Context: "key-network"}}}
			monitor.SetTargets(func() []sub2api.Target { return []sub2api.Target{target} })
			monitor.SetGenerationGuard(session.WithGeneration)
			monitor.SetSynchronizer(func(_ context.Context, targets []sub2api.Target, _ *sub2api.MonitorAccount) ([]sub2api.Target, error) {
				return targets, nil
			})
			panelService.Lock()
			oldMonitor := panelService.monitor
			panelService.monitor = monitor
			panelService.Unlock()
			t.Cleanup(func() { panelService.Lock(); panelService.monitor = oldMonitor; panelService.Unlock() })
			p := Provider{ID: target.ID, Chat: panel.URL + "/v1", Key: "sk-test", Sub2API: &Sub2APIBinding{Session: a.ID}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, panel.URL+"/v1/responses", strings.NewReader(`{"model":"test"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer sk-test")
			req.Header.Set("X-Client-Request-ID", sub2apiCorrelationID)
			if mode == "stale-generation" || mode == "canceled" || mode == "transport-error" || mode == "different-origin" {
				observe := p.sub2apiRequest(req)
				if observe == nil {
					t.Fatal("an eligible request was not stamped")
				}
				res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Client-Request-Id": {sub2apiCorrelationID}}, Request: req}
				var sendErr error
				switch mode {
				case "stale-generation":
					a = login()
					target.Generation = a.Generation
				case "canceled":
					cancel()
				case "transport-error":
					sendErr = errors.New("test transport failed")
				case "different-origin":
					res.Request = httptest.NewRequest(http.MethodPost, "https://different.example/v1/responses", nil)
					res.Request.Header = req.Header.Clone()
				}
				observe(res, sendErr)
			} else {
				send := func() error {
					res, err := p.Do(panel.Client(), req)
					if err == nil {
						res.Body.Close()
					}
					return err
				}
				if mode == "control-lock-held" {
					finished := make(chan error, 1)
					blocked := false
					err = session.WithGeneration(a.ID, a.Generation, func() error {
						go func() { finished <- send() }()
						select {
						case err := <-finished:
							return err
						case <-time.After(5 * time.Second):
							blocked = true
							return nil
						}
					})
					if blocked {
						<-finished // Release the control lock before joining the request.
						t.Fatal("a completed model response waited for Sub2API control")
					}
				} else {
					err = send()
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			account, err := monitor.Preview(t.Context(), a.ID, a.Generation, "", []sub2api.Target{target})
			if err != nil {
				t.Fatal(err)
			}
			if len(account.Sources) != 1 || len(account.Sources[0].Keys) != 1 {
				t.Fatalf("missing sampled key: %+v", account.Sources)
			}
			key := account.Sources[0].Keys[0]
			want := mode == "success" || mode == "control-lock-held" || mode == "same-path-redirect"
			if key.GroupVerified != want || want && (key.GroupID != "43" || usageReads.Load() != 1) || !want && usageReads.Load() != 0 {
				t.Fatalf("group verified = %t, group = %q, usage reads = %d, want verified %t", key.GroupVerified, key.GroupID, usageReads.Load(), want)
			}
		})
	}
}
