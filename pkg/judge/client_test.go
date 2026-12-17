package judge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJudgeEscalation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing/wrong Authorization header: %q", r.Header.Get("Authorization"))
		}
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Model != DefaultModel {
			t.Errorf("model = %q, want %q", req.Model, DefaultModel)
		}
		if _, ok := req.Questions[severityQuestionID]; !ok {
			t.Errorf("request missing %q question", severityQuestionID)
		}
		if _, ok := req.Questions[escalationQuestionID]; !ok {
			t.Errorf("request missing %q question", escalationQuestionID)
		}

		resp := systemOneResponse{
			Model: DefaultModel,
			Answers: map[string]Answer{
				severityQuestionID: {
					Score:         2.3,
					Confidence:    0.81,
					Probabilities: map[string]float64{"0": 0.0, "1": 0.1, "2": 0.5, "3": 0.4},
				},
				escalationQuestionID: {
					Noul: 0.72,
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := NewClientWithEndpoint("test-key", srv.URL)
	got, err := c.JudgeEscalation(context.Background(), "InstanceDown", "主機無法連線，log 內容不足以判斷根因")
	if err != nil {
		t.Fatalf("JudgeEscalation: %v", err)
	}
	if got.Severity != 2.3 || got.SeverityConfidence != 0.81 || got.EscalateProbability != 0.72 {
		t.Errorf("got %+v", got)
	}
}

func TestJudgeEscalationMissingQuestion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(systemOneResponse{
			Answers: map[string]Answer{
				severityQuestionID: {Score: 1.0},
				// escalationQuestionID deliberately omitted
			},
		})
	}))
	defer srv.Close()

	c := NewClientWithEndpoint("test-key", srv.URL)
	_, err := c.JudgeEscalation(context.Background(), "X", "Y")
	if err == nil || !strings.Contains(err.Error(), escalationQuestionID) {
		t.Fatalf("expected error mentioning %q, got %v", escalationQuestionID, err)
	}
}

func TestAskErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer srv.Close()

	c := NewClientWithEndpoint("bad-key", srv.URL)
	_, err := c.Ask(context.Background(), "state", map[string]Question{
		"q": {Type: TypeNoul, Instructions: "test"},
	})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected error mentioning 401, got %v", err)
	}
}

func TestAskNoQuestions(t *testing.T) {
	c := NewClient("key")
	_, err := c.Ask(context.Background(), "state", nil)
	if err == nil {
		t.Fatal("expected error for empty questions map")
	}
}

func TestNewClientFor_SelfHostedNoKeyNoModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			t.Errorf("Authorization header sent without a key: %q", h)
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if _, ok := raw["model"]; ok {
			t.Errorf("model field sent to a self-hosted endpoint with no model configured")
		}
		_ = json.NewEncoder(w).Encode(systemOneResponse{Answers: map[string]Answer{
			severityQuestionID:   {Score: 1.1},
			escalationQuestionID: {Noul: 0.2},
		}})
	}))
	defer srv.Close()

	c := NewClientFor("", srv.URL, "")
	if c.Endpoint() != srv.URL || c.Model() != "" {
		t.Fatalf("endpoint/model = %q/%q", c.Endpoint(), c.Model())
	}
	got, err := c.JudgeEscalation(context.Background(), "InstanceDown", "摘要")
	if err != nil {
		t.Fatalf("JudgeEscalation: %v", err)
	}
	if got.Severity != 1.1 || got.EscalateProbability != 0.2 {
		t.Errorf("got %+v", got)
	}
}

func TestNewClientFor_Defaults(t *testing.T) {
	c := NewClientFor("k", "", "")
	if c.Endpoint() != DefaultEndpoint || c.Model() != DefaultModel {
		t.Errorf("TypeSafe defaults: got %q/%q", c.Endpoint(), c.Model())
	}
	c = NewClientFor("", "http://x:1/v1/systemone", "nemotron")
	if c.Model() != "nemotron" {
		t.Errorf("explicit model on custom endpoint: got %q", c.Model())
	}
	c = NewClientFor("k", "", "jev-preview")
	if c.Endpoint() != DefaultEndpoint || c.Model() != "jev-preview" {
		t.Errorf("explicit model on TypeSafe: got %q/%q", c.Endpoint(), c.Model())
	}
}

func TestSetTimeout(t *testing.T) {
	c := NewClient("k")
	c.SetTimeout(0)
	if c.httpClient.Timeout != 10*time.Second {
		t.Errorf("SetTimeout(0) changed default: %v", c.httpClient.Timeout)
	}
	c.SetTimeout(30 * time.Second)
	if c.httpClient.Timeout != 30*time.Second {
		t.Errorf("SetTimeout(30s) = %v", c.httpClient.Timeout)
	}
}
