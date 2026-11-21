package provider

import (
	"net/http"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/sub2api"
)

// sub2apiRequest keeps a successful model request's server ID under the account
// generation it started with; identifying it happens in the existing monitor.
func (p Provider) sub2apiRequest(req *http.Request) func(*http.Response, error) {
	if p.Sub2API == nil || p.Sub2API.Session == "" || p.Account != nil || !sub2apiKeyRequest(req, p.Key) {
		return nil
	}
	panelService.Lock()
	session, monitor := panelService.session, panelService.monitor
	current := panelService.root == filepath.Join(appdir.Config(), "sub2api-local")
	panelService.Unlock()
	if !current || session == nil || monitor == nil {
		return nil
	}
	a, err := session.Info(p.Sub2API.Session)
	if err != nil || a.Generation == 0 || a.State == sub2api.StateLoggedOut || a.CleanupPending ||
		!sameSub2APIKeySite(a.Base, p) || !samePanelOrigin(a.Base, req.URL.String()) {
		return nil
	}
	path := req.URL.Path
	return func(res *http.Response, err error) {
		if err != nil || res == nil || res.StatusCode < 200 || res.StatusCode >= 300 || req.Context().Err() != nil {
			return
		}
		id := sub2apiClientRequestID(res.Header)
		if id == "" {
			return
		}
		sent := res.Request
		if sent == nil {
			sent = req
		}
		if !sub2apiKeyRequest(sent, p.Key) || sent.URL.Path != path || !samePanelOrigin(a.Base, sent.URL.String()) {
			return
		}
		// The monitor checks this generation when using the sample; a reply must not wait for control I/O.
		monitor.ObserveKeyRequest(a.ID, a.Base, a.Generation, p.Key, id)
	}
}

func sub2apiKeyRequest(req *http.Request, key string) bool {
	if req == nil || req.URL == nil || req.URL.User != nil || key == "" || req.Method != http.MethodPost || req.Context().Err() != nil {
		return false
	}
	path := strings.TrimSuffix(req.URL.Path, "/")
	if !strings.HasSuffix(path, "/chat/completions") && !strings.HasSuffix(path, "/responses") && !strings.HasSuffix(path, "/messages") {
		return false
	}
	seen := make(map[string]bool)
	for name, values := range req.Header {
		name = strings.ToLower(name)
		want := key
		switch name {
		case "authorization":
			want = "Bearer " + key
		case "x-api-key", "x-goog-api-key", "api-key":
		default:
			continue
		}
		if seen[name] || len(values) != 1 || values[0] != want {
			return false
		}
		seen[name] = true
	}
	return len(seen) > 0
}

func sub2apiClientRequestID(header http.Header) string {
	id := ""
	seen := false
	for name, values := range header {
		if !strings.EqualFold(name, "X-Client-Request-ID") {
			continue
		}
		if seen || len(values) != 1 {
			return ""
		}
		seen = true
		id = strings.TrimSpace(values[0])
	}
	parsed, err := uuid.Parse(id)
	if err != nil || len(id) != 36 || parsed == uuid.Nil || parsed.String() != id {
		return ""
	}
	return id
}
