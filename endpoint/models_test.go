package endpoint

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestListOpenAIModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/openai/v1/models" {
			t.Errorf("model request = %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("api-version") != "test" {
			t.Errorf("model request did not preserve the base URL query")
		}
		if auth := r.Header.Get("Authorization"); auth != "" && auth != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"model-a"},{"id":"model-b"}]}`)
	}))
	defer server.Close()
	catalog := OpenAIModelsURL(server.URL + "/openai/v1/?api-version=test")
	for _, key := range []APIKey{"test-key", ""} {
		got, err := catalog.ListModels(t.Context(), key)
		if err != nil || !slices.Equal(got, []string{"model-a", "model-b"}) {
			t.Errorf("ListModels() with key %q = %v, %v", key, got, err)
		}
	}
	if _, err := catalog.ListModels(t.Context(), "wrong-key"); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("ListModels() with invalid credentials = %v", err)
	}
}

func TestListAnthropicModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/gateway/v1/models" {
			t.Errorf("model request = %s %s", r.Method, r.URL.Path)
		}
		auth := r.Header.Get("Authorization")
		if (auth != "" && auth != "Bearer gateway-key") || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("x-api-key") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Query().Get("after_id") {
		case "":
			_, _ = io.WriteString(w, `{"data":[{"id":"model-a"}],"has_more":true,"last_id":"model-a"}`)
		case "model-a":
			_, _ = io.WriteString(w, `{"data":[{"id":"model-b"}],"has_more":false}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	catalog := AnthropicModelsURL(server.URL + "/gateway/v1/")
	for _, key := range []APIKey{"gateway-key", ""} {
		models, err := catalog.ListModels(t.Context(), key)
		if err != nil || !slices.Equal(models, []string{"model-a", "model-b"}) {
			t.Errorf("Anthropic model list with key %q returned %v, %v", key, models, err)
		}
	}
}

func TestModelCatalogsRejectInvalidIDs(t *testing.T) {
	for _, test := range []struct {
		name, body string
	}{
		{"missing", `{"data":[{}]}`},
		{"blank", `{"data":[{"id":" "}]}`},
		{"NUL", `{"data":[{"id":"model\u0000"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			if _, err := OpenAIModelsURL(server.URL).ListModels(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "model list entry 0") {
				t.Errorf("OpenAI ListModels() = %v, want invalid model ID error", err)
			}
			if _, err := AnthropicModelsURL(server.URL).ListModels(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "model list entry 0") {
				t.Errorf("Anthropic ListModels() = %v, want invalid model ID error", err)
			}
		})
	}
}
