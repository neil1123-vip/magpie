package gui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// Ordinary editor fixtures take the revision when the form opens.
func currentProviderForm(t *testing.T, body string) string {
	t.Helper()
	var form map[string]any
	if err := json.Unmarshal([]byte(body), &form); err != nil {
		t.Fatal(err)
	}
	if form["new"] == true || form["saveRevision"] != nil {
		return body
	}
	id, _ := form["from"].(string)
	if id == "" {
		id, _ = form["id"].(string)
	}
	if p, err := provider.Find(id); err == nil {
		form["saveRevision"] = p.SaveRevision
	}
	b, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProviderEditorRejectsOldRateAndMissingRevision(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p := provider.Provider{ID: "relay", Name: "Relay", Key: "k", Chat: "http://127.0.0.1:1/v1", PriceRate: 1}
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
	oldForm := currentProviderForm(t, `{"id":"relay","from":"relay","name":"Old","chat":"http://127.0.0.1:1/v1","priceRate":1}`)
	p.PriceRate = 2
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	providerRoutes(mux, nil)
	for _, form := range []string{oldForm, `{"id":"relay","name":"Missing revision","chat":"http://127.0.0.1:1/v1"}`} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(form)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("old form: %d %s", rec.Code, rec.Body)
		}
	}
	got, err := provider.Find("relay")
	if err != nil || got.PriceRate != 2 || got.Name != "Relay" {
		t.Fatalf("old form changed the provider: %+v, %v", got, err)
	}
}

func TestProviderEditorReordersModelsAfterKeyRateUpdate(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"data": []map[string]string{{"id": "one"}, {"id": "two"}}})
	}))
	defer server.Close()
	key := provider.KeyID("first")
	p := provider.Provider{ID: "relay", Name: "Relay", Key: "first", Responses: server.URL + "/v1",
		Models: []string{"one", "two"}, KeyPriceRates: map[string]float64{key: 0.5}}
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
	request := `{"id":"relay","from":"relay","name":"Relay","key":"","responses":"` + p.Responses + `","models":["two","one"]`
	reorder := currentProviderForm(t, request+`}`)
	setRate := currentProviderForm(t, request+`,"keyPriceRates":{"`+key+`":0.75}}`)
	clearRate := currentProviderForm(t, request+`,"keyPriceRates":{}}`)
	if err := provider.SetKeyPriceRate(p.ID, key, new(0.25)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	providerRoutes(mux, nil)
	for _, form := range []string{setRate, clearRate} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(form)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("explicit stale key-rate edit: %d %s", rec.Code, rec.Body)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(reorder)))
	if rec.Code != http.StatusOK {
		t.Fatalf("reordering models after a key-rate update: %d %s", rec.Code, rec.Body)
	}
	got, err := provider.Find(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Models, []string{"two", "one"}) || got.KeyPriceRates[key] != 0.25 {
		t.Fatalf("lost model order or updated key rate: models %v, key rate %v", got.Models, got.KeyPriceRates[key])
	}
}

func TestProviderEditorReordersModelsAfterDelisting(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		manual     bool
		implicit   bool
		allGone    bool
		retyped    bool
		concurrent func(*provider.Provider)
	}{
		{name: "manual refresh", manual: true},
		{name: "background refresh"},
		{name: "implicit pick also delisted", implicit: true},
		{name: "all picks delisted", allGone: true},
		{name: "delisted pick deliberately typed again", manual: true, retyped: true},
		{name: "concurrent name change", concurrent: func(p *provider.Provider) { p.Name = "Renamed" }},
		{name: "concurrent reorder", concurrent: func(p *provider.Provider) { p.Models = []string{"two", "gone", "one"} }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			var delisted, added atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					http.NotFound(w, r)
					return
				}
				models := []map[string]string{{"id": "one"}, {"id": "two"}}
				if !delisted.Load() {
					models = append(models, map[string]string{"id": "gone"})
					if added.Load() {
						models = append(models, map[string]string{"id": "automatic"})
					}
				} else if scenario.allGone {
					models = []map[string]string{{"id": "replacement"}}
				}
				writeJSON(w, map[string]any{"data": models})
			}))
			defer server.Close()
			p := provider.Provider{ID: "relay", Name: "Relay", Key: "first", Responses: server.URL + "/v1",
				Models: []string{"one", "gone", "two"}}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Fetch(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			opened, err := provider.Find(p.ID)
			if err != nil || len(opened.PickedFrom) == 0 {
				t.Fatalf("opening model baseline: %v, %v", opened != nil, err)
			}
			models := `["two","gone","one","typed"]`
			inherited := `["one","gone","two"]`
			switch {
			case scenario.implicit:
				added.Store(true)
				if _, err := p.Fetch(t.Context()); err != nil {
					t.Fatal(err)
				}
				shown, err := provider.Find(p.ID)
				if err != nil || !slices.Contains(shown.Picks(), "automatic") || slices.Contains(shown.Models, "automatic") {
					t.Fatalf("model should be picked implicitly: %v", err)
				}
				models = `["two","automatic","gone","one","typed"]`
				inherited = `["automatic","one","gone","two"]`
			case scenario.allGone:
				models = `["two","gone","one"]`
			case scenario.retyped:
				inherited = `["one","two"]`
			case scenario.manual:
				models = `["two","one","typed"]`
			}
			form := currentProviderForm(t, `{"id":"relay","from":"relay","name":"Relay","responses":"`+p.Responses+`","models":`+models+`,"inheritedModels":`+inherited+`}`)
			if scenario.concurrent != nil {
				scenario.concurrent(&p)
				if err := provider.Save(p); err != nil {
					t.Fatal(err)
				}
			}
			mux := http.NewServeMux()
			providerRoutes(mux, nil)
			post := func(path, body string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
				return rec
			}
			delisted.Store(true)
			wantDelisted := []string{"gone"}
			if scenario.allGone {
				wantDelisted = []string{"one", "gone", "two"}
			}
			if scenario.manual {
				if rec := post("/api/provider/models", `{"id":"relay"}`); rec.Code != http.StatusOK {
					t.Fatalf("refresh models: %d %s", rec.Code, rec.Body)
				}
			} else if _, dropped, _, err := p.RefetchTaking(t.Context()); err != nil || !slices.Equal(dropped, wantDelisted) {
				t.Fatalf("background refresh dropped %v: %v", dropped, err)
			}
			wantStatus := http.StatusOK
			wantModels := []string{"two", "one", "typed"}
			switch {
			case scenario.allGone:
				wantModels = nil
			case scenario.retyped:
				wantModels, wantDelisted = []string{"two", "gone", "one", "typed"}, nil
			case scenario.concurrent != nil:
				wantStatus = http.StatusConflict
				wantModels = []string{p.Models[0], p.Models[2]}
			}
			if rec := post("/api/provider/save", form); rec.Code != wantStatus {
				t.Fatalf("save after delisting: got %d, want %d: %s", rec.Code, wantStatus, rec.Body)
			}
			got, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != p.Name || !slices.Equal(got.Models, wantModels) || !slices.Equal(got.Delisted, wantDelisted) {
				t.Fatalf("saved %q with models %v and delisted %v", got.Name, got.Models, got.Delisted)
			}
			if scenario.allGone && !slices.Equal(got.PickedFrom, opened.PickedFrom) {
				t.Fatalf("lost the opening model baseline: got %v, want %v", got.PickedFrom, opened.PickedFrom)
			}
		})
	}
}

func TestProviderEditorSavesAfterAddingKeys(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"data": []map[string]string{{"id": "one"}, {"id": "two"}}})
	}))
	defer server.Close()
	for _, action := range []string{"add", "import"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			p := provider.Provider{ID: "relay", Name: "Relay", Key: "first", Chat: server.URL + "/v1", Models: []string{"one", "two"}}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			form := currentProviderForm(t, `{"id":"relay","from":"relay","name":"Unsaved name","chat":"`+p.Chat+`","models":["one"]}`)
			mux := http.NewServeMux()
			providerRoutes(mux, nil)
			rec := httptest.NewRecorder()
			keys := "second"
			if action == "import" {
				keys += "\nthird"
			}
			body, err := json.Marshal(map[string]string{"id": p.ID, "key": keys})
			if err != nil {
				t.Fatal(err)
			}
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/keys/"+action, strings.NewReader(string(body))))
			if rec.Code != http.StatusOK {
				t.Fatalf("adding keys: %d %s", rec.Code, rec.Body)
			}
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(form)))
			if rec.Code != http.StatusOK {
				t.Fatalf("saving the open form after adding keys: %d %s", rec.Code, rec.Body)
			}
			got, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != "Unsaved name" || len(got.Models) != 1 || got.Models[0] != "one" || !got.HasKey("first") || !got.HasKey("second") || action == "import" && !got.HasKey("third") {
				t.Fatalf("lost form edits or keys: %+v", got)
			}
		})
	}
}

func TestProviderEditorSavesAfterIndependentKeyActions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"data": []map[string]string{{"id": "one"}}})
	}))
	defer server.Close()
	first, second := provider.KeyID("first"), provider.KeyID("second")
	for _, tc := range []struct {
		name, path string
		body       map[string]any
		proxy      bool
	}{
		{"first-rename", "keys/rename", map[string]any{"ref": first, "name": "Personal"}, false},
		{"first-protocol", "keys/protocol", map[string]any{"ref": first, "protocol": "chat"}, false},
		{"first-weight", "keys/weight", map[string]any{"ref": first, "weight": 2}, false},
		{"make-second-first", "keys/use", map[string]any{"ref": second}, false},
		{"first-off", "keys/off", map[string]any{"ref": first}, false},
		{"first-remove", "keys/remove", map[string]any{"ref": first}, false},
		{"arrange-second-first", "provider/arrange", map[string]any{"accountOrder": []string{second, first}}, false},
		{"extra-rename", "keys/rename", map[string]any{"ref": second, "name": "Team"}, false},
		{"extra-replace", "keys/replace", map[string]any{"ref": second, "key": "third"}, false},
		{"extra-replace-own-proxy", "keys/replace", map[string]any{"ref": second, "key": "third"}, true},
		{"extra-remove-own-proxy", "keys/remove", map[string]any{"ref": second}, true},
		{"key-concurrency", "provider/accountconcurrency", map[string]any{"account": first, "limit": 3}, false},
		{"use-first", "provider/usefirst", map[string]any{"useFirst": true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			p := provider.Provider{
				ID: "relay", Name: "Relay", Key: "first",
				Keys: []provider.KeyAccount{{Key: "second"}}, Chat: server.URL + "/v1",
				AccountConcurrency: map[string]int{second: 2},
			}
			if tc.proxy {
				p.AccountProxies = map[string]string{second: "direct"}
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			form := currentProviderForm(t, `{"id":"relay","from":"relay","name":"Pending name","chat":"`+p.Chat+`"}`)
			mux := http.NewServeMux()
			providerRoutes(mux, nil)
			tc.body["id"] = p.ID
			body, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/"+tc.path, strings.NewReader(string(body))))
			if rec.Code != http.StatusOK {
				t.Fatalf("independent key action: %d %s", rec.Code, rec.Body)
			}
			latest, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(form)))
			if rec.Code != http.StatusOK {
				t.Fatalf("saving the open form after a key action: %d %s", rec.Code, rec.Body)
			}
			got, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != "Pending name" || !reflect.DeepEqual(got.KeyList(), latest.KeyList()) ||
				!reflect.DeepEqual(got.AccountProxies, latest.AccountProxies) ||
				!reflect.DeepEqual(got.AccountConcurrency, latest.AccountConcurrency) || got.UseFirst != latest.UseFirst {
				t.Fatalf("lost form edits or independently saved key state:\nlatest: %+v\nsaved: %+v", latest, got)
			}
		})
	}
}

func TestProviderEditorRejectsStaleKeyAndProxyEdits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"data": []map[string]string{{"id": "one"}}})
	}))
	defer server.Close()
	first, second := provider.KeyID("first"), provider.KeyID("second")
	for _, tc := range []struct {
		name, action string
		mutation     map[string]string
		edit         map[string]any
	}{
		{"old-key-after-use", "use", map[string]string{"ref": second}, map[string]any{"key": "first"}},
		{"old-key-after-replace", "replace", map[string]string{"ref": first, "key": "third"}, map[string]any{"key": "first"}},
		{"old-proxy-after-replace", "replace", map[string]string{"ref": second, "key": "third"}, map[string]any{"accountProxies": map[string]string{second: "direct"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			p := provider.Provider{
				ID: "relay", Name: "Relay", Key: "first",
				Keys: []provider.KeyAccount{{Key: "second"}}, Chat: server.URL + "/v1",
				AccountProxies:     map[string]string{first: "direct", second: "direct"},
				AccountConcurrency: map[string]int{first: 2, second: 3},
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			saved, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			form := map[string]any{
				"id": p.ID, "from": p.ID, "name": "Stale name", "chat": p.Chat,
				"saveRevision": saved.SaveRevision,
			}
			for name, value := range tc.edit {
				form[name] = value
			}
			body, err := json.Marshal(form)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutation["id"] = p.ID
			mutation, err := json.Marshal(tc.mutation)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			providerRoutes(mux, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/keys/"+tc.action, strings.NewReader(string(mutation))))
			if rec.Code != http.StatusOK {
				t.Fatalf("independent key action: %d %s", rec.Code, rec.Body)
			}
			latest, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(string(body))))
			if rec.Code != http.StatusConflict {
				t.Fatalf("stale key or proxy edit: %d %s", rec.Code, rec.Body)
			}
			got, err := provider.Find(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != latest.Name || !reflect.DeepEqual(got.KeyList(), latest.KeyList()) ||
				!reflect.DeepEqual(got.AccountProxies, latest.AccountProxies) ||
				!reflect.DeepEqual(got.AccountConcurrency, latest.AccountConcurrency) {
				t.Fatalf("stale form overwrote the latest key state:\nlatest: %+v\nsaved: %+v", latest, got)
			}
		})
	}
}

func TestProviderEditorClearsAccountProxies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p := provider.Provider{
		ID: "relay", Name: "Relay", Key: "first", Chat: "http://127.0.0.1:1/v1",
		AccountProxies: map[string]string{provider.KeyID("first"): "direct"},
	}
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
	form := currentProviderForm(t, `{"id":"relay","from":"relay","name":"Cleared","chat":"`+p.Chat+`","accountProxies":{}}`)
	mux := http.NewServeMux()
	providerRoutes(mux, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", strings.NewReader(form)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clearing per-key proxies: %d %s", rec.Code, rec.Body)
	}
	got, err := provider.Find(p.ID)
	if err != nil || got.Name != "Cleared" || len(got.AccountProxies) != 0 {
		t.Fatalf("per-key proxies were not cleared: %+v, %v", got, err)
	}
}
