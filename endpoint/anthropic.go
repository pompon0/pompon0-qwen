package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ParseAnthropicBaseURL validates an Anthropic base URL and removes a trailing /v1.
func ParseAnthropicBaseURL(raw string) (url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return url.URL{}, errors.New("model endpoint must be an absolute HTTP or HTTPS URL")
	}
	// Anthropic routes include /v1. Accept a base ending in /v1 as well.
	escaped := strings.TrimRight(base.EscapedPath(), "/")
	if strings.HasSuffix(escaped, "/v1") {
		base.RawPath = strings.TrimSuffix(escaped, "/v1")
		base.Path, err = url.PathUnescape(base.RawPath)
		if err != nil {
			return url.URL{}, err
		}
	}
	return *base, nil
}

// AnthropicUsesAPIKey reports whether to use the first-party x-api-key credential.
// Custom gateways use bearer tokens.
func AnthropicUsesAPIKey(base url.URL) bool {
	return strings.EqualFold(base.Hostname(), "api.anthropic.com")
}

// AnthropicModelsURL is the base URL for Anthropic's model catalog.
type AnthropicModelsURL string

// ListModels returns model IDs in the order returned by the catalog.
func (e AnthropicModelsURL) ListModels(ctx context.Context, key APIKey) ([]string, error) {
	base, err := ParseAnthropicBaseURL(string(e))
	if err != nil {
		return nil, err
	}
	if err := key.Verify(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	target := base.JoinPath("v1", "models")
	usesAPIKey := AnthropicUsesAPIKey(base)
	var models []string
	seenCursors := map[string]bool{}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
		if err != nil {
			return nil, fmt.Errorf("NewRequestWithContext(models): %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		if key != "" {
			if usesAPIKey {
				req.Header.Set("x-api-key", string(key))
			} else {
				req.Header.Set("Authorization", "Bearer "+string(key))
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			// http.Client wraps transport errors with the full URL, which may contain a query token.
			if urlErr, ok := errors.AsType[*url.Error](err); ok {
				err = urlErr.Err
			}
			return nil, fmt.Errorf("GET models: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("GET models returned HTTP %d", resp.StatusCode)
		}

		var page struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode model list: %w", err)
		}
		if page.Data == nil {
			return nil, errors.New("model list response is missing its data array")
		}
		for i, model := range page.Data {
			if strings.TrimSpace(model.ID) == "" || strings.ContainsRune(model.ID, 0) {
				return nil, fmt.Errorf("model list entry %d has a blank ID or contains a NUL byte", i)
			}
			models = append(models, model.ID)
		}
		if !page.HasMore {
			return models, nil
		}
		if page.LastID == "" || seenCursors[page.LastID] {
			return nil, errors.New("model list response has an invalid pagination cursor")
		}
		seenCursors[page.LastID] = true
		query := target.Query()
		query.Set("after_id", page.LastID)
		target.RawQuery = query.Encode()
	}
}
