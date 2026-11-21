package sub2api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestReadKeyIdentityMatchesOnlyFinalExactRequests(t *testing.T) {
	for _, prefix := range []string{"", "client:", "local:"} {
		t.Run(prefix, func(t *testing.T) {
			requestID := "request+/?&=exact"
			body := fmt.Sprintf(`{"code":0,"data":{"items":[
				{"request_id":"client:request+/?&=exact","api_key_id":999,"inflight":true},
				{"request_id":"%srequest+/?&=exact","api_key_id":9007199254740993},
				{"request_id":"other","upstream_request_id":"request+/?&=exact","api_key_id":999},
				{"request_id":"client:local:request+/?&=exact","api_key_id":999},
				{"request_id":" client:request+/?&=exact","api_key_id":999}
			],"total":4,"page":1,"page_size":100,"pages":1}}`, prefix)
			id, err := ReadKeyIdentity(t.Context(), func(_ context.Context, path string) ([]byte, error) {
				parsed, err := url.Parse(path)
				if err != nil || parsed.Path != "/api/v1/usage" || parsed.Query().Get("request_id") != "="+requestID ||
					parsed.Query().Get("page") != "1" || parsed.Query().Get("page_size") != "100" {
					t.Fatalf("unexpected query: %s", path)
				}
				return []byte(body), nil
			}, requestID)
			if err != nil || id != "9007199254740993" {
				t.Fatalf("identity=%q err=%v", id, err)
			}
		})
	}
}

func TestReadKeyIdentityWaitsForCompletedRequest(t *testing.T) {
	for _, body := range []string{
		`{"code":0,"data":{"items":[],"total":0,"page":1,"page_size":100,"pages":0}}`,
		`{"code":0,"data":{"items":[{"request_id":"expected","api_key_id":42,"inflight":true}],"total":0,"page":1,"page_size":100,"pages":0}}`,
		`{"code":0,"data":{"items":[{"request_id":"another","api_key_id":42,"upstream_request_id":"expected"}],"total":1,"page":1,"page_size":100,"pages":1}}`,
	} {
		id, err := ReadKeyIdentity(t.Context(), func(context.Context, string) ([]byte, error) { return []byte(body), nil }, "expected")
		if err != nil || id != "" {
			t.Fatalf("identity=%q err=%v", id, err)
		}
	}
}

func TestReadKeyIdentityReadsEveryPageBeforeAccepting(t *testing.T) {
	for _, scenario := range []string{"same", "ambiguous", "incomplete", "changed-total", "read-failed"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			id, err := ReadKeyIdentity(t.Context(), func(_ context.Context, path string) ([]byte, error) {
				calls++
				if calls > 2 {
					t.Fatalf("unexpected extra page: %s", path)
				}
				size := 100
				if calls == 2 {
					size = 1
				}
				if path != fmt.Sprintf("/api/v1/usage?page=%d&page_size=%d&request_id=%%3Dexpected", calls, size) {
					t.Fatalf("unexpected query: %s", path)
				}
				keyID, total := 42, 2
				items := []any{map[string]any{"request_id": "client:expected", "api_key_id": keyID}}
				if calls == 2 {
					switch scenario {
					case "ambiguous":
						items[0].(map[string]any)["api_key_id"] = 43
					case "incomplete":
						items = []any{}
					case "changed-total":
						total = 3
					case "read-failed":
						return nil, errors.New("later page unavailable")
					}
				}
				return json.Marshal(map[string]any{"code": 0, "data": map[string]any{
					"items": items, "total": total, "page": calls, "page_size": 1,
				}})
			}, "expected")
			if calls != 2 || scenario == "same" && (err != nil || id != "42") ||
				scenario != "same" && (err == nil || id != "") {
				t.Fatalf("identity=%q calls=%d err=%v", id, calls, err)
			}
		})
	}
}

func TestReadKeyIdentityRejectsInvalidEvidence(t *testing.T) {
	for _, row := range []string{
		`{"request_id":"expected","api_key_id":0}`,
		`{"request_id":"expected","api_key_id":-1}`,
		`{"request_id":"expected","api_key_id":1.5}`,
		`{"request_id":"expected","api_key_id":9223372036854775808}`,
		`{"request_id":"expected","api_key_id":"01"}`,
		`{"request_id":"expected","api_key_id":true}`,
		`{"request_id":"expected"}`,
		`{"request_id":42,"api_key_id":42}`,
		`{"request_id":"expected","api_key_id":42,"inflight":"false"}`,
		`null`,
	} {
		body := `{"code":0,"data":{"items":[` + row + `],"total":1,"page":1,"page_size":100}}`
		id, err := ReadKeyIdentity(t.Context(), func(context.Context, string) ([]byte, error) { return []byte(body), nil }, "expected")
		if id != "" || err == nil {
			t.Fatalf("invalid evidence accepted: identity=%q err=%v", id, err)
		}
	}
	for _, body := range []string{
		`{"code":1,"data":{"items":[],"total":0,"page":1,"page_size":100}}`,
		`{"success":false,"data":{"items":[],"total":0,"page":1,"page_size":100}}`,
		`[{"request_id":"expected","api_key_id":42}]`,
		`{"data":{"items":[]}}`,
	} {
		id, err := ReadKeyIdentity(t.Context(), func(context.Context, string) ([]byte, error) { return []byte(body), nil }, "expected")
		if id != "" || err == nil {
			t.Fatalf("incomplete response accepted: identity=%q err=%v", id, err)
		}
	}
}

func TestReadKeyIdentityCancellationAndEmptyRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadKeyIdentity(ctx, func(context.Context, string) ([]byte, error) {
		t.Fatal("canceled query was sent")
		return nil, nil
	}, "expected"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v", err)
	}
	if _, err := ReadKeyIdentity(t.Context(), func(context.Context, string) ([]byte, error) {
		t.Fatal("empty query was sent")
		return nil, nil
	}, ""); err == nil {
		t.Fatal("empty request identity accepted")
	}
	ctx, cancel = context.WithCancel(t.Context())
	id, err := ReadKeyIdentity(ctx, func(context.Context, string) ([]byte, error) {
		cancel()
		return []byte(`{"data":{"items":[{"request_id":"expected","api_key_id":42}],"total":1,"page":1,"page_size":100}}`), nil
	}, "expected")
	if id != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled result accepted: identity=%q err=%v", id, err)
	}
}

func TestReadKeyGroupByIDKeepsCurrentRoutingGroups(t *testing.T) {
	for _, routes := range []string{"[43]", "[43,44]"} {
		group, err := ReadKeyGroupByID(t.Context(), func(_ context.Context, path string) ([]byte, error) {
			if path != "/api/v1/keys/28596" {
				t.Fatalf("unexpected query: %s", path)
			}
			return []byte(`{"code":0,"data":{"id":28596,"key_masked":"sk-test****","group_id":43,"group_ids":` + routes + `,"group":{"id":43,"name":"GPT 不降智"}}}`), nil
		}, "28596")
		if err != nil || group.ID != "43" || group.Name != "GPT 不降智" || (routes == "[43,44]") != (group.Error != "") {
			t.Fatalf("routing groups lost: group=%+v err=%v", group, err)
		}
	}
}

func TestReadKeyGroupByIDRejectsOtherKeysAndFailedEnvelopes(t *testing.T) {
	for _, body := range []string{
		`{"code":0,"data":{"id":28597,"group_id":43}}`,
		`{"code":0,"data":{"group_id":43}}`,
		`{"code":0,"data":{"id":0,"group_id":43}}`,
		`{"code":0,"data":{"id":28596.1,"group_id":43}}`,
		`{"code":1,"data":{"id":28596,"group_id":43}}`,
		`{"success":false,"data":{"id":28596,"group_id":43}}`,
		`{"data":null}`,
		`{"code":0,"data":{"id":28596,"group_id":43,"group_ids":[44]}}`,
	} {
		group, err := ReadKeyGroupByID(t.Context(), func(context.Context, string) ([]byte, error) { return []byte(body), nil }, "28596")
		if err == nil || group.ID != "" {
			t.Fatalf("invalid detail accepted: group=%+v err=%v", group, err)
		}
	}
	for _, id := range []string{"", "0", "-1", "028596", "../keys", "9223372036854775808"} {
		_, err := ReadKeyGroupByID(t.Context(), func(context.Context, string) ([]byte, error) {
			t.Fatal("invalid key identity sent")
			return nil, nil
		}, id)
		if err == nil || strings.Contains(err.Error(), id) && id == "../keys" {
			t.Fatalf("invalid key identity accepted or exposed: %v", err)
		}
	}
}
