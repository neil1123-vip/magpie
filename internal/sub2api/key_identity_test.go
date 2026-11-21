package sub2api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMonitorMaskedKeyLearnsFromNormalRequestAndKeepsCurrentGroups(t *testing.T) {
	target := monitorTestTarget()
	target.Generation = 9
	target.GroupID, target.GroupName = "", ""
	logged, groupID, usageReads, keyInfoReads := false, 5, 0, 0
	localRate, billedRate := .09, .14
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	keyInfoStatus, keyInfoBody := http.StatusNotFound, ""
	panel := func(ctx context.Context, session, path string) ([]byte, error) {
		switch {
		case strings.HasPrefix(path, "/api/v1/keys?"):
			return []byte(`{"code":0,"data":{"items":[{"id":28596,"key_prefix":"sk-","key_masked":"sk-***","group_id":5}],"total":1,"page":1,"page_size":100}}`), nil
		case strings.HasPrefix(path, "/api/v1/usage?"):
			usageReads++
			if !strings.Contains(path, "request_id=%3Dnormal-call") {
				t.Fatalf("usage lookup is not exact: %s", path)
			}
			if !logged {
				return []byte(`{"code":0,"data":{"items":[],"total":0,"page":1,"page_size":100}}`), nil
			}
			return []byte(`{"code":0,"data":{"items":[{"request_id":"client:normal-call","api_key_id":28596,"group_id":99}],"total":1,"page":1,"page_size":100}}`), nil
		case path == "/api/v1/keys/28596":
			return fmt.Appendf(nil, `{"code":0,"data":{"id":28596,"key_masked":"sk-***","group_id":%d,"group_ids":[%d]}}`, groupID, groupID), nil
		case path == "/api/v1/keys/32000":
			return []byte(`{"code":0,"data":{"id":32000,"group_id":7,"group_ids":[7]}}`), nil
		default:
			return monitorTestPanel(ctx, session, path)
		}
	}
	dir := t.TempDir()
	setup := func() *Monitor {
		m, err := NewMonitor(dir, panel, func(context.Context, Target, Key) ([]byte, error) {
			return fmt.Appendf(nil, `{"effective_rate_multiplier":%g}`, billedRate), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		m.now = func() time.Time { return now }
		m.SetKeyInfoReader(func(context.Context, Target, Key) ([]byte, error) {
			keyInfoReads++
			if keyInfoStatus != http.StatusOK {
				return nil, &Error{Kind: KindTemporary, Status: keyInfoStatus}
			}
			return []byte(keyInfoBody), nil
		})
		monitorTestTargets(t, m, func() []Target { return []Target{target} })
		m.SetSynchronizer(func(_ context.Context, targets []Target, account *MonitorAccount) ([]Target, error) {
			key := &account.Sources[0].Keys[0]
			if key.GroupVerified && key.Error == "" {
				localRate = *key.Rate
			}
			key.LocalRate = &localRate
			return targets, nil
		})
		return m
	}
	m := setup()
	refresh := func() KeySnapshot {
		t.Helper()
		if err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return m.Snapshot().Accounts[0].Sources[0].Keys[0]
	}
	if key := refresh(); key.GroupVerified || localRate != .09 || usageReads != 0 || keyInfoReads != 1 {
		t.Fatalf("masked prefix was accepted before a real request: %+v, %g", key, localRate)
	}
	m.ObserveKeyRequest(target.SessionID, target.Site, target.Generation, target.Keys[0].Value, "normal-call")
	if key := refresh(); key.GroupVerified || localRate != .09 || usageReads != 1 {
		t.Fatalf("delayed log changed the price: %+v, %g", key, localRate)
	}
	// Even a pending correlation survives a normal monitor restart.
	m = setup()
	logged = true
	if key := refresh(); !key.GroupVerified || key.GroupID != "5" || localRate != .14 || usageReads != 2 {
		t.Fatalf("completed usage did not recover the current Key group: %+v, %g", key, localRate)
	}
	m = setup()
	groupID = 6
	if key := refresh(); !key.GroupVerified || key.GroupID != "6" || usageReads != 2 {
		t.Fatalf("cached identity failed to reread current group details: %+v", key)
	}
	billedRate = .2
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{name: "rejected Key", status: http.StatusForbidden},
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "malformed", status: http.StatusOK, body: `{"object":"sub2api.key"}`},
	} {
		now = now.Add(20 * time.Minute)
		keyInfoStatus, keyInfoBody = test.status, test.body
		if key := refresh(); key.GroupVerified || key.GroupError == "" || localRate != .14 || usageReads != 2 {
			t.Errorf("%s fell back to the cached identity: %+v, %g", test.name, key, localRate)
		}
	}
	now = now.Add(20 * time.Minute)
	keyInfoStatus, keyInfoBody = http.StatusOK, `{"object":"sub2api.key","schema_version":1,"id":32000,"route_mode":"single","groups":[{"id":7,"primary":true}]}`
	if key := refresh(); !key.GroupVerified || key.GroupID != "7" || localRate != .2 || usageReads != 2 {
		t.Fatalf("current Key identity did not supersede the cached panel ID: %+v, %g", key, localRate)
	}
	m = setup()
	keyInfoStatus, billedRate = http.StatusNotFound, .3
	if key := refresh(); key.GroupVerified || localRate != .2 || usageReads != 2 {
		t.Fatalf("missing endpoint revived a superseded panel ID after restart: %+v, %g", key, localRate)
	}
	body, err := os.ReadFile(filepath.Join(dir, "monitor.json"))
	if err != nil || strings.Contains(string(body), target.Keys[0].Value) {
		t.Fatalf("identity cache leaked the credential or was not saved: %v", err)
	}
	// A replacement secret cannot inherit the old panel identity.
	target.Keys[0].Value = "replacement-secret"
	if key := refresh(); key.GroupVerified || key.GroupError == "" || usageReads != 2 {
		t.Fatalf("replacement Key reused an old identity: %+v", key)
	}
}

func TestMonitorMaskedKeyChecksEachNetworkContextOnce(t *testing.T) {
	first := monitorTestTarget()
	first.Generation = 9
	second, third, ineligible := first, first, first
	second.ID, third.ID, ineligible.ID = "second", "third", "ineligible"
	second.Keys = append([]Key(nil), first.Keys...)
	second.Keys[0].Context = "other-network"
	ineligible.Keys = append([]Key(nil), first.Keys...)
	ineligible.Keys[0].Context = ""
	detailReads := 0
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	changed := false
	panel := func(ctx context.Context, session, path string) ([]byte, error) {
		switch {
		case strings.HasPrefix(path, "/api/v1/keys?"):
			return []byte(`{"data":{"items":[{"id":12,"key_masked":"sk-***","group_id":5}],"total":1,"page":1,"page_size":100}}`), nil
		case path == "/api/v1/keys/12":
			detailReads++
			return []byte(`{"data":{"id":12,"group_id":5,"group_ids":[5]}}`), nil
		case path == "/api/v1/keys/13":
			return []byte(`{"data":{"id":13,"group_id":6,"group_ids":[6]}}`), nil
		default:
			return monitorTestPanel(ctx, session, path)
		}
	}
	m, err := NewMonitor(t.TempDir(), panel, monitorTestBilling)
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return now }
	keyInfoReads := 0
	m.SetKeyInfoReader(func(_ context.Context, _ Target, key Key) ([]byte, error) {
		keyInfoReads++
		if key.Context == "" {
			t.Error("Key info was requested without a verified network context")
		}
		if changed {
			if key.Context == second.Keys[0].Context {
				return []byte(`{"object":"sub2api.key","schema_version":1,"id":13,"route_mode":"single","groups":[{"id":6,"primary":true}]}`), nil
			}
			return nil, &Error{Status: http.StatusNotFound}
		}
		if key.Context == second.Keys[0].Context {
			return nil, &Error{Kind: KindAuth, Status: http.StatusUnauthorized}
		}
		return []byte(`{"object":"sub2api.key","schema_version":1,"id":12,"route_mode":"single","groups":[{"id":5,"primary":true}]}`), nil
	})
	monitorTestTargets(t, m, func() []Target { return []Target{ineligible, first, second, third} })
	m.SetSynchronizer(func(_ context.Context, targets []Target, _ *MonitorAccount) ([]Target, error) {
		return targets, nil
	})
	if err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sources := m.Snapshot().Accounts[0].Sources
	if len(sources) != 4 {
		t.Fatalf("expected four sampled sources, got %d", len(sources))
	}
	for _, source := range sources {
		if key := source.Keys[0]; key.GroupVerified != (source.ID == first.ID || source.ID == third.ID) {
			t.Errorf("source %s reused a result from another network context: %+v", source.ID, key)
		}
	}
	if keyInfoReads != 2 || detailReads != 1 {
		t.Errorf("expected two network reads and one ownership check, got %d and %d", keyInfoReads, detailReads)
	}
	// A result already queued from the legacy route must expire in the same round.
	slot := keyIdentitySlot(first.SessionID, first.Site, first.Generation, first.Keys[0].Value)
	m.keyIdentities = map[string]keyIdentity{slot: {RequestID: "old-request", PanelID: "12", At: now}}
	now = now.Add(20 * time.Minute)
	changed = true
	if err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, source := range m.Snapshot().Accounts[0].Sources {
		if key := source.Keys[0]; key.GroupVerified != (source.ID == second.ID) {
			t.Errorf("source %s kept a superseded panel identity: %+v", source.ID, key)
		}
	}
}

func TestKeyIdentityScopeAndConcurrentCapture(t *testing.T) {
	m, err := NewMonitor(t.TempDir(), monitorTestPanel, monitorTestBilling)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Go(func() { m.ObserveKeyRequest("account", "https://panel.example", 3, "full-secret", "server-id") })
	}
	wg.Wait()
	slot := keyIdentitySlot("account", "https://panel.example", 3, "full-secret")
	if len(m.keyIdentities) != 1 || m.keyIdentities[slot].RequestID != "server-id" {
		t.Fatal("concurrent observations lost their correlation")
	}
	for _, changed := range []string{
		keyIdentitySlot("another-account", "https://panel.example", 3, "full-secret"),
		keyIdentitySlot("account", "https://another.example", 3, "full-secret"),
		keyIdentitySlot("account", "https://panel.example", 4, "full-secret"),
		keyIdentitySlot("account", "https://panel.example", 3, "replacement-secret"),
	} {
		if _, exists := m.keyIdentities[changed]; exists {
			t.Fatal("identity escaped its account, site, generation or full Key")
		}
	}
	m.ObserveKeyRequest("account", "https://panel.example", 3, "full-secret", "too-soon")
	if m.keyIdentities[slot].RequestID != "server-id" {
		t.Fatal("a new response discarded a still-pending usage record")
	}
	now = now.Add(pollInterval)
	m.ObserveKeyRequest("account", "https://panel.example", 3, "full-secret", "next-call")
	if m.keyIdentities[slot].RequestID != "next-call" {
		t.Fatal("a failed or non-recorded usage request permanently blocked learning")
	}
	// Loading a snapshot cannot erase a newer sample or an already proven ID.
	resolved := keyIdentity{RequestID: "server-id", PanelID: "28596", At: now.Add(-pollInterval)}
	merged := mergeKeyIdentities(m.keyIdentities, map[string]keyIdentity{slot: resolved})
	if merged[slot].PanelID != "28596" || strings.Contains(slot, "full-secret") {
		t.Fatal("persisted identity was lost or its slot exposed the secret")
	}
	invalidated := keyIdentity{Invalidated: true}
	m.keyIdentities[slot] = invalidated
	m.ObserveKeyRequest("account", "https://panel.example", 3, "full-secret", "new-request")
	merged = mergeKeyIdentities(merged, m.keyIdentities)
	if merged[slot] != invalidated || mergeKeyIdentities(merged, map[string]keyIdentity{slot: resolved})[slot] != invalidated {
		t.Fatal("an old identity or later request revived an invalidated correlation")
	}
}

func TestKeyIdentityNewSampleKeepsUsageRetryAfter(t *testing.T) {
	target := monitorTestTarget()
	target.Generation = 9
	target.GroupID, target.GroupName = "", ""
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	usageReads := 0
	panel := func(ctx context.Context, session, path string) ([]byte, error) {
		switch {
		case strings.HasPrefix(path, "/api/v1/keys?"):
			return []byte(`{"data":{"items":[{"id":12,"key_masked":"sk-***","group_id":5}],"total":1,"page":1,"page_size":100}}`), nil
		case strings.HasPrefix(path, "/api/v1/usage?"):
			usageReads++
			return nil, &Error{Status: http.StatusTooManyRequests, RetryAfter: 10 * time.Minute}
		default:
			return monitorTestPanel(ctx, session, path)
		}
	}
	m, err := NewMonitor(t.TempDir(), panel, monitorTestBilling)
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return now }
	monitorTestTargets(t, m, func() []Target { return []Target{target} })
	m.SetSynchronizer(func(_ context.Context, targets []Target, _ *MonitorAccount) ([]Target, error) {
		return targets, nil
	})
	for i := range 3 {
		m.ObserveKeyRequest(target.SessionID, target.Site, target.Generation, target.Keys[0].Value, fmt.Sprint(i))
		if err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if usageReads != 1 {
			t.Fatalf("replacing a sample bypassed usage Retry-After: %d reads", usageReads)
		}
		now = now.Add(pollInterval)
	}
	now = now.Add(10 * time.Minute)
	if err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if usageReads != 2 {
		t.Fatalf("usage did not resume after Retry-After: %d reads", usageReads)
	}
}

func TestKeyIdentityPreviewPersistsWithoutEnablingMonitoring(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprint(completed), func(t *testing.T) {
			target := monitorTestTarget()
			target.Generation = 4
			target.GroupID, target.GroupName = "", ""
			panel := func(ctx context.Context, session, path string) ([]byte, error) {
				switch {
				case strings.HasPrefix(path, "/api/v1/keys?"):
					return []byte(`{"data":{"items":[{"id":12,"key_masked":"sk-***","group_id":5}],"total":1,"page":1,"page_size":100}}`), nil
				case strings.HasPrefix(path, "/api/v1/usage?"):
					if !completed {
						return []byte(`{"data":{"items":[],"total":0,"page":1,"page_size":100}}`), nil
					}
					return []byte(`{"data":{"items":[{"request_id":"client:preview-call","api_key_id":12}],"total":1,"page":1,"page_size":100}}`), nil
				case path == "/api/v1/keys/12":
					return []byte(`{"data":{"id":12,"group_id":5,"group_ids":[5]}}`), nil
				default:
					return monitorTestPanel(ctx, session, path)
				}
			}
			dir := t.TempDir()
			m, err := NewMonitor(dir, panel, monitorTestBilling)
			if err != nil {
				t.Fatal(err)
			}
			m.SetTargets(func() []Target { return []Target{target} })
			m.SetSynchronizer(func(_ context.Context, targets []Target, _ *MonitorAccount) ([]Target, error) {
				return targets, nil
			})
			m.ObserveKeyRequest(target.SessionID, target.Site, target.Generation, target.Keys[0].Value, "preview-call")
			if _, err := m.Preview(t.Context(), target.SessionID, target.Generation, "", []Target{target}); err != nil {
				t.Fatal(err)
			}
			restarted, err := NewMonitor(dir, panel, monitorTestBilling)
			if err != nil {
				t.Fatal(err)
			}
			slot := keyIdentitySlot(target.SessionID, target.Site, target.Generation, target.Keys[0].Value)
			identity := restarted.keyIdentities[slot]
			if identity.RequestID != "preview-call" || completed && identity.PanelID != "12" || !completed && identity.PanelID != "" {
				t.Fatalf("preview lost the pending or verified identity across restart: %+v", identity)
			}
			settings, err := restarted.Settings(target.SessionID)
			if err != nil || settings.Enabled || settings.Configured || len(restarted.snapshot.Accounts) != 0 || len(restarted.baselines) != 0 {
				t.Fatalf("identity persistence committed a preview sample or enabled monitoring: %+v, %v", settings, err)
			}
		})
	}
}
