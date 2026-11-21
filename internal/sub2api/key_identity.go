package sub2api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/yetone/magpie/internal/edit"
)

// Key identities stay machine-local and contain no credential or group cache.
type keyIdentity struct {
	RequestID   string    `json:"requestId"`
	PanelID     string    `json:"panelId,omitempty"`
	At          time.Time `json:"at"`
	Invalidated bool      `json:"invalidated,omitempty"`
}

func keyIdentitySlot(session, site string, generation uint64, value string) string {
	return monitorIdentity(session, site, strconv.FormatUint(generation, 10), value)
}

// ObserveKeyRequest remembers a server response, without delaying it for panel I/O.
func (m *Monitor) ObserveKeyRequest(session, site string, generation uint64, value, requestID string) {
	if session == "" || site == "" || generation == 0 || value == "" || requestID == "" {
		return
	}
	slot := keyIdentitySlot(session, site, generation, value)
	m.mu.Lock()
	if m.keyIdentities == nil {
		m.keyIdentities = make(map[string]keyIdentity)
	}
	previous := m.keyIdentities[slot]
	now := m.now()
	if previous.Invalidated || previous.PanelID != "" || previous.RequestID != "" && now.Before(previous.At.Add(pollInterval)) {
		m.mu.Unlock()
		return
	}
	m.keyIdentities[slot] = keyIdentity{RequestID: requestID, At: now.UTC()}
	m.mu.Unlock()
	m.Wake(session)
}

func mergeKeyIdentities(a, b map[string]keyIdentity) map[string]keyIdentity {
	result := make(map[string]keyIdentity, len(a)+len(b))
	for slot, value := range a {
		result[slot] = value
	}
	for slot, value := range b {
		previous, exists := result[slot]
		if !exists || value.Invalidated || !previous.Invalidated &&
			previous.PanelID == "" && (value.PanelID != "" || value.At.After(previous.At)) {
			result[slot] = value
		}
	}
	return result
}

// Missing full keys need authenticated Key info or this account's exact request log.
func (m *Monitor) readIdentifiedKeyGroups(ctx context.Context, targets []Target, groups map[string]Group) map[string]Group {
	m.mu.Lock()
	keyInfo := m.keyInfo
	m.mu.Unlock()
	identified := make(map[string]Group)
	fallbacks := make(map[string]string)
	for _, target := range targets {
		read := func(ctx context.Context, path string) ([]byte, error) {
			return m.readPanel(ctx, target.SessionID, path, false)
		}
		for _, key := range target.Keys {
			if _, found := groups[key.ID]; found {
				continue
			}
			requestID := monitorIdentity(target.SessionID, target.Site, key.Value, key.Context)
			if _, found := identified[requestID]; found {
				continue
			}
			if keyInfo != nil {
				if key.Context == "" {
					continue
				}
				if group, ok := m.readSelfIdentifiedKeyGroup(ctx, target, key, keyInfo, read, requestID); ok {
					identified[requestID] = group
					continue
				}
			}
			slot := keyIdentitySlot(target.SessionID, target.Site, target.Generation, key.Value)
			m.mu.Lock()
			identity := m.keyIdentities[slot]
			m.mu.Unlock()
			if identity.RequestID == "" {
				continue
			}
			panelID := identity.PanelID
			var err error
			if panelID == "" {
				panelID, err = ReadKeyIdentity(ctx, read, identity.RequestID)
			}
			if err != nil {
				identified[requestID] = Group{Error: monitorError(err)}
				continue
			}
			if panelID == "" {
				continue // The usage worker may not have committed the call yet.
			}
			group, err := ReadKeyGroupByID(ctx, read, panelID)
			if err != nil {
				identified[requestID] = Group{Error: monitorError(err)}
				continue
			}
			if err := ctx.Err(); err != nil {
				return identified
			}
			identity.PanelID = panelID
			m.mu.Lock()
			m.keyIdentities = mergeKeyIdentities(m.keyIdentities, map[string]keyIdentity{slot: identity})
			m.mu.Unlock()
			if group.ID != "" || group.Error != "" {
				identified[requestID] = group
				fallbacks[requestID] = slot
			}
		}
	}
	m.mu.Lock()
	for requestID, slot := range fallbacks {
		if m.keyIdentities[slot].Invalidated {
			identified[requestID] = Group{Error: "Sub2API key identity changed during reading"}
		}
	}
	m.mu.Unlock()
	return identified
}

func (m *Monitor) readSelfIdentifiedKeyGroup(ctx context.Context, target Target, key Key, keyInfo KeyRead, panelRead func(context.Context, string) ([]byte, error), requestID string) (Group, bool) {
	resource := "key-info:" + requestID
	var info keySelfInfo
	_, err := m.request(ctx, target.SessionID, resource, func(ctx context.Context) ([]byte, error) {
		body, err := keyInfo(ctx, target, key)
		if err == nil {
			info, err = parseKeySelfInfo(body)
		}
		return nil, err
	})
	if err != nil {
		var detail *Error
		if errors.As(err, &detail) && !detail.Challenge &&
			(detail.Status == http.StatusNotFound || detail.Status == http.StatusMethodNotAllowed) {
			return Group{}, false
		}
		return Group{Error: monitorError(err)}, true
	}
	group, err := ReadKeyGroupByID(ctx, panelRead, info.ID)
	if ctx.Err() == nil {
		slot := keyIdentitySlot(target.SessionID, target.Site, target.Generation, key.Value)
		m.mu.Lock()
		previous := m.keyIdentities[slot]
		m.mu.Unlock()
		if previous.Invalidated || previous.RequestID != "" && (previous.PanelID != info.ID || err != nil ||
			group.Error != "" || info.GroupID == "" || group.ID != info.GroupID) {
			if saveErr := m.invalidateKeyIdentity(ctx, slot); saveErr != nil {
				return Group{Error: "Sub2API could not save the current key identity"}, true
			}
		}
	}
	if err != nil {
		return Group{Error: monitorError(err)}, true
	}
	if info.RouteMode == "smart" || group.Error != "" {
		return Group{Error: multipleKeyGroups}, true
	}
	if info.GroupID == "" {
		return Group{Error: "Sub2API key group could not be identified"}, true
	}
	if group.ID != info.GroupID {
		return Group{Error: "Sub2API key routing changed during reading"}, true
	}
	return group, true
}

func (m *Monitor) invalidateKeyIdentity(ctx context.Context, slot string) error {
	ticket, _ := ctx.Value(monitorTicketKey{}).(monitorTicket)
	return m.withTicket(ticket, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		invalidated := keyIdentity{Invalidated: true}
		m.keyIdentities[slot] = invalidated
		disk, err := m.readCommitted()
		if err != nil {
			return err
		}
		if disk.keyIdentities[slot].Invalidated {
			return nil
		}
		if disk.keyIdentities == nil {
			disk.keyIdentities = make(map[string]keyIdentity)
		}
		disk.keyIdentities[slot] = invalidated
		body, err := json.Marshal(monitorDisk{Version: 2, Snapshot: disk.snapshot, Cooldowns: disk.cool, Baselines: disk.baselines, KeyIdentities: disk.keyIdentities})
		if err != nil {
			return err
		}
		// Persist the invalidation before a provider can save the new group.
		return edit.WriteAtomic(filepath.Join(m.dir, "monitor.json"), body)
	})
}

type keySelfInfo struct {
	ID, RouteMode, GroupID string
}

func parseKeySelfInfo(body []byte) (keySelfInfo, error) {
	value, err := monitorJSON(body)
	if err != nil {
		return keySelfInfo{}, err
	}
	row, ok := value.(map[string]any)
	if !ok || row["object"] != "sub2api.key" || monitorID(row["schema_version"]) != "1" {
		return keySelfInfo{}, fmt.Errorf("unknown Sub2API key info response")
	}
	id, ok := keyIdentityID(row["id"])
	groups, hasGroups := row["groups"].([]any)
	mode, _ := row["route_mode"].(string)
	if !ok || !hasGroups {
		return keySelfInfo{}, fmt.Errorf("invalid Sub2API key info")
	}
	info := keySelfInfo{ID: id, RouteMode: mode}
	switch mode {
	case "none":
		if len(groups) == 0 {
			return info, nil
		}
	case "single":
		if len(groups) == 0 {
			return info, nil // The service may omit group details it could not load.
		}
		if len(groups) == 1 {
			group, _ := groups[0].(map[string]any)
			if groupID, ok := keyIdentityID(group["id"]); ok && group["primary"] == true {
				info.GroupID = groupID
				return info, nil
			}
		}
	case "smart":
		return info, nil // Group lookups may be partial, while the route mode still identifies a multi-group key.
	}
	return keySelfInfo{}, fmt.Errorf("invalid Sub2API key info routing")
}
