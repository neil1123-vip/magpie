package sub2api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// ReadKeyIdentity resolves a completed HTTP request to one panel key without reading its secret.
func ReadKeyIdentity(ctx context.Context, read func(context.Context, string) ([]byte, error), requestID string) (string, error) {
	if requestID == "" {
		return "", fmt.Errorf("missing Sub2API request identity")
	}
	result, total, pageSize := "", -1, 100
	for page := 1; page <= 100; page++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		body, err := read(ctx, fmt.Sprintf("/api/v1/usage?page=%d&page_size=%d&request_id=%s", page, pageSize, url.QueryEscape("="+requestID)))
		if err != nil {
			return "", err
		}
		items, count, size, err := parseKeyIdentityPage(body, page, pageSize)
		if err != nil {
			return "", err
		}
		if count < 0 || page > 1 && (count != total || size != pageSize) {
			return "", fmt.Errorf("Sub2API usage pagination changed during reading")
		}
		total, pageSize = count, size
		for _, item := range items {
			row, ok := item.(map[string]any)
			if !ok {
				return "", fmt.Errorf("invalid Sub2API usage row")
			}
			id, ok := row["request_id"].(string)
			if !ok {
				return "", fmt.Errorf("invalid Sub2API usage request identity")
			}
			if strings.HasPrefix(id, "client:") {
				id = strings.TrimPrefix(id, "client:")
			} else if strings.HasPrefix(id, "local:") {
				id = strings.TrimPrefix(id, "local:")
			}
			if id != requestID {
				continue
			}
			keyID, ok := keyIdentityID(row["api_key_id"])
			if !ok {
				return "", fmt.Errorf("invalid Sub2API usage key identity")
			}
			if result != "" && result != keyID {
				return "", fmt.Errorf("ambiguous Sub2API usage key identity")
			}
			result = keyID
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if page*pageSize >= total {
			return result, nil
		}
	}
	return "", fmt.Errorf("Sub2API usage pagination exceeded its limit")
}

func parseKeyIdentityPage(body []byte, page, pageSize int) ([]any, int, int, error) {
	value, err := monitorJSON(body)
	if err != nil {
		return nil, 0, 0, err
	}
	if envelope, ok := value.(map[string]any); ok {
		object := envelope
		if data, ok := envelope["data"].(map[string]any); ok {
			object = data
		}
		if items, ok := object["items"].([]any); ok {
			final := make([]any, 0, len(items))
			for _, item := range items {
				row, ok := item.(map[string]any)
				if !ok {
					return nil, 0, 0, fmt.Errorf("invalid Sub2API usage row")
				}
				if state, exists := row["inflight"]; exists {
					inflight, ok := state.(bool)
					if !ok {
						return nil, 0, 0, fmt.Errorf("invalid Sub2API usage completion state")
					}
					if inflight {
						continue
					}
				}
				final = append(final, item)
			}
			if len(final) != len(items) {
				// Kedaya prepends live rows without counting them in the stored page total.
				object["items"] = final
				body, err = json.Marshal(value)
				if err != nil {
					return nil, 0, 0, fmt.Errorf("invalid Sub2API usage response")
				}
			}
		}
	}
	return parseKeyGroupPage(body, page, pageSize)
}

// ReadKeyGroupByID reads all current routing groups after a key's identity was verified.
func ReadKeyGroupByID(ctx context.Context, read func(context.Context, string) ([]byte, error), id string) (Group, error) {
	if parsed, ok := keyIdentityID(id); !ok || parsed != id {
		return Group{}, fmt.Errorf("invalid Sub2API key identity")
	}
	if err := ctx.Err(); err != nil {
		return Group{}, err
	}
	body, err := read(ctx, "/api/v1/keys/"+id)
	if err != nil {
		return Group{}, err
	}
	if err := ctx.Err(); err != nil {
		return Group{}, err
	}
	value, err := monitorJSON(body)
	if err != nil {
		return Group{}, err
	}
	row, ok := value.(map[string]any)
	if !ok {
		return Group{}, fmt.Errorf("invalid Sub2API key detail")
	}
	if success, exists := row["success"]; exists && success != true {
		return Group{}, fmt.Errorf("Sub2API key query was not successful")
	}
	if code, exists := row["code"]; exists && monitorID(code) != "0" {
		return Group{}, fmt.Errorf("Sub2API key query was not successful")
	}
	if data, exists := row["data"]; exists {
		row, ok = data.(map[string]any)
		if !ok {
			return Group{}, fmt.Errorf("invalid Sub2API key detail")
		}
	}
	if returned, ok := keyIdentityID(row["id"]); !ok || returned != id {
		return Group{}, fmt.Errorf("Sub2API key detail identity does not match")
	}
	_, group, err := parseKeyGroup(row)
	return group, err
}

func keyIdentityID(value any) (string, bool) {
	id := monitorID(value)
	number, err := strconv.ParseInt(id, 10, 64)
	return id, err == nil && number > 0 && strconv.FormatInt(number, 10) == id
}
