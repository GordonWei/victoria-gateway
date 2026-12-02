package model

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// temperatureRejectingServer mimics a newer Claude model: any request that
// carries "temperature" gets a 400, everything else succeeds. It records
// whether each request carried the field.
func temperatureRejectingServer(t *testing.T, errHeader map[string]string, errBody string) (*httptest.Server, *[]bool) {
	t.Helper()
	var sawTemperature []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		_, has := body["temperature"]
		sawTemperature = append(sawTemperature, has)
		w.Header().Set("Content-Type", "application/json")
		if has {
			for k, v := range errHeader {
				w.Header().Set(k, v)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, errBody)
			return
		}
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
	}))
	return srv, &sawTemperature
}

const anthropicTemperatureErr = `{"type":"error","error":{"type":"invalid_request_error","message":"` + "`temperature`" + ` is deprecated for this model."}}`

func TestAnthropicClient_RetriesWithoutTemperatureAndRemembers(t *testing.T) {
	srv, saw := temperatureRejectingServer(t, nil, anthropicTemperatureErr)
	defer srv.Close()
	c := NewAnthropicClient(AnthropicClientConfig{Endpoint: srv.URL, APIKey: "k", Model: "claude-haiku-5-5"})

	for i := 0; i < 2; i++ {
		reply, err := c.Chat([]Message{{Role: "user", Content: "hi"}}, &ChatOptions{Temperature: 0.2})
		if err != nil || reply != "ok" {
			t.Fatalf("call %d: reply=%q err=%v", i, reply, err)
		}
	}
	// First call: with temperature (400), retry without. Second call: straight without.
	want := []bool{true, false, false}
	if len(*saw) != len(want) {
		t.Fatalf("requests = %v, want %v", *saw, want)
	}
	for i := range want {
		if (*saw)[i] != want[i] {
			t.Fatalf("requests = %v, want %v", *saw, want)
		}
	}
}

func TestAnthropicClient_OtherBadRequestNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens too large"}}`)
	}))
	defer srv.Close()
	c := NewAnthropicClient(AnthropicClientConfig{Endpoint: srv.URL, APIKey: "k", Model: "m"})
	if _, err := c.Chat([]Message{{Role: "user", Content: "hi"}}, nil); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("want 400 error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry for unrelated 400)", calls)
	}
}

func TestBedrockClient_RetriesWithoutTemperatureAndRemembers(t *testing.T) {
	srv, saw := temperatureRejectingServer(t,
		map[string]string{"X-Amzn-Errortype": "ValidationException"},
		`{"message":"`+"`temperature`"+` is deprecated for this model."}`)
	defer srv.Close()
	c := newTestBedrockClient(srv.URL)

	for i := 0; i < 2; i++ {
		reply, err := c.Chat([]Message{{Role: "user", Content: "hi"}}, &ChatOptions{Temperature: 0.2})
		if err != nil || reply != "ok" {
			t.Fatalf("call %d: reply=%q err=%v", i, reply, err)
		}
	}
	want := []bool{true, false, false}
	if len(*saw) != len(want) {
		t.Fatalf("requests = %v, want %v", *saw, want)
	}
	for i := range want {
		if (*saw)[i] != want[i] {
			t.Fatalf("requests = %v, want %v", *saw, want)
		}
	}
}
