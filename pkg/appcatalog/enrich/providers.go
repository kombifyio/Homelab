package enrich

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"net/http"
	"strings"
)

const (
	defaultTinyFishURL = ""
	defaultExaURL      = "https://api.exa.ai/search"
	defaultParallelURL = "https://api.parallel.ai/v1beta/search"
)

type SearchResult = appcatalog.SearchResult

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// --- Tier-1 SearchProvider adapters ---

// TinyFishProvider queries Kombify's first-party TinyFish search lane.
type TinyFishProvider struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

func (p *TinyFishProvider) Name() string { return appcatalog.EnrichSourceTinyFish }

func (p *TinyFishProvider) Search(ctx context.Context, query string) ([]SearchResult, error) {
	if strings.TrimSpace(p.APIKey) == "" {
		return nil, errors.New("tinyfish api key is not configured")
	}
	endpoint := firstNonEmpty(p.BaseURL, defaultTinyFishURL)
	body, err := json.Marshal(map[string]any{
		"query":       query,
		"max_results": 5,
	})
	if err != nil {
		return nil, err
	}
	raw, err := doEnrichPOST(ctx, p.Client, endpoint, body, map[string]string{
		"Authorization": "Bearer " + p.APIKey,
		"X-API-Key":     p.APIKey,
	})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
			Text    string `json:"text"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		out = append(out, SearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Snippet: firstNonEmpty(r.Snippet, r.Text),
		})
	}
	return out, nil
}

// ExaProvider queries the Exa search API (https://api.exa.ai/search).
type ExaProvider struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

func (p *ExaProvider) Name() string { return appcatalog.EnrichSourceExa }

func (p *ExaProvider) Search(ctx context.Context, query string) ([]SearchResult, error) {
	if strings.TrimSpace(p.APIKey) == "" {
		return nil, errors.New("exa api key is not configured")
	}
	endpoint := firstNonEmpty(p.BaseURL, defaultExaURL)
	body, err := json.Marshal(map[string]any{
		"query":      query,
		"numResults": 5,
		"type":       "auto",
	})
	if err != nil {
		return nil, err
	}
	raw, err := doEnrichPOST(ctx, p.Client, endpoint, body, map[string]string{
		"x-api-key": p.APIKey,
	})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Results []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
			Text  string `json:"text"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		out = append(out, SearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Snippet: r.Text,
		})
	}
	return out, nil
}

// ParallelProvider queries the Parallel search API (https://api.parallel.ai/v1beta/search).
type ParallelProvider struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

func (p *ParallelProvider) Name() string { return appcatalog.EnrichSourceParallel }

func (p *ParallelProvider) Search(ctx context.Context, query string) ([]SearchResult, error) {
	if strings.TrimSpace(p.APIKey) == "" {
		return nil, errors.New("parallel api key is not configured")
	}
	endpoint := firstNonEmpty(p.BaseURL, defaultParallelURL)
	body, err := json.Marshal(map[string]any{
		"objective":   query,
		"max_results": 5,
	})
	if err != nil {
		return nil, err
	}
	raw, err := doEnrichPOST(ctx, p.Client, endpoint, body, map[string]string{
		"x-api-key": p.APIKey,
	})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Results []struct {
			Title    string   `json:"title"`
			URL      string   `json:"url"`
			Excerpts []string `json:"excerpts"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		snippet := ""
		if len(r.Excerpts) > 0 {
			snippet = r.Excerpts[0]
		}
		out = append(out, SearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Snippet: snippet,
		})
	}
	return out, nil
}

func doEnrichPOST(ctx context.Context, client *http.Client, endpoint string, body []byte, headers map[string]string) ([]byte, error) {
	return nil, errors.New("connected enrichment has no admitted egress boundary")
}
