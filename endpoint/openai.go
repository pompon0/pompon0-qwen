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

// ParseOpenAIBaseURL validates an OpenAI API base URL.
func ParseOpenAIBaseURL(raw string) (url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return url.URL{}, errors.New("model endpoint must be an absolute HTTP or HTTPS URL")
	}
	return *base, nil
}

// OpenAIModelsURL is the base URL for OpenAI's model catalog.
type OpenAIModelsURL string

// ListModels returns model IDs in the order returned by the catalog.
func (e OpenAIModelsURL) ListModels(ctx context.Context, key APIKey) ([]string, error) {
	base, err := ParseOpenAIBaseURL(string(e))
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

	target := base.JoinPath("models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("NewRequestWithContext(models): %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+string(key))
	}
	resp, err := client.Do(req)
	if err != nil {
		// http.Client wraps transport errors with the full URL, which may contain a query token.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("GET models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET models returned HTTP %d", resp.StatusCode)
	}

	var page struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	if page.Data == nil {
		return nil, errors.New("model list response is missing its data array")
	}
	var models []string
	for i, model := range page.Data {
		if strings.TrimSpace(model.ID) == "" || strings.ContainsRune(model.ID, 0) {
			return nil, fmt.Errorf("model list entry %d has a blank ID or contains a NUL byte", i)
		}
		models = append(models, model.ID)
	}
	return models, nil
}
