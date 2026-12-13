package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	// kudagoBaseURL is the public KudaGo API root. KudaGo is a Russian
	// city-events platform. The search endpoint returns places, news, events,
	// and listings matching the query. Callers choose the location slug.
	kudagoBaseURL = "https://kudago.com/public-api/v1"
)

// kudagoSearchResponse is the JSON envelope returned by both /search/ and
// /events/ endpoints (same pagination shape, different item fields).
// metaKeySource is the metadata key naming the result source; kudagoSourceName
// is its value on every KudaGo result.
const (
	metaKeySource    = "source"
	kudagoSourceName = "kudago"
)

type kudagoSearchResponse struct {
	Count   int          `json:"count"`
	Next    string       `json:"next"`
	Prev    string       `json:"previous"`
	Results []kudagoItem `json:"results"`
}

type kudagoItem struct {
	ID             int               `json:"id"`
	Slug           string            `json:"slug"`
	Title          string            `json:"title"`
	Description    string            `json:"description"`
	BodyText       string            `json:"body_text"`
	ItemURL        string            `json:"item_url"`
	SiteURL        string            `json:"site_url"`
	Ctype          string            `json:"ctype"`
	Address        string            `json:"address"`
	Location       string            `json:"location"`
	Phone          string            `json:"phone"`
	FavoritesCount int               `json:"favorites_count"`
	CommentsCount  int               `json:"comments_count"`
	Dates          []kudagoDateRange `json:"dates"`
}

type kudagoDateRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// SearchKudago queries the KudaGo public API for places, news, and events
// matching the query in location. perSource <= 0 uses the registry default.
// No API key required.
//
// When timeRange is set (day/week/month/year), the events endpoint is used
// with actual_since/actual_until date filters — this returns only events
// whose dates overlap the requested time window. When timeRange is empty,
// the search endpoint is used (broader: places + news + events + listings).
func SearchKudago(ctx context.Context, query, timeRange, location string, perSource int) ([]engine.SearxngResult, error) {
	if location == "" {
		return nil, errors.New("kudago location is required")
	}
	if perSource <= 0 {
		perSource = registryPerSource
	}
	if since, until, ok := kudagoTimeWindow(timeRange); ok {
		return searchKudagoEvents(ctx, query, since, until, location, perSource)
	}
	return searchKudagoSearch(ctx, query, location, perSource)
}

// kudagoTimeWindow converts a time_range string (day/week/month/year) to
// Unix timestamps for the KudaGo events API. Returns ok=false when
// timeRange is empty or unrecognized (no date filtering).
func kudagoTimeWindow(timeRange string) (since, until int64, ok bool) {
	now := time.Now().UTC()
	switch strings.ToLower(timeRange) {
	case "day":
		return now.AddDate(0, 0, -1).Unix(), now.Unix(), true
	case "week":
		return now.AddDate(0, 0, -7).Unix(), now.Unix(), true
	case "month":
		return now.AddDate(0, 0, -30).Unix(), now.Unix(), true
	case "year":
		return now.AddDate(0, 0, -365).Unix(), now.Unix(), true
	}
	return 0, 0, false
}

// searchKudagoSearch queries the /search/ endpoint — returns places, news,
// events, and listings. No date filtering (KudaGo search API ignores
// actual_since/actual_until).
func searchKudagoSearch(ctx context.Context, query, location string, perSource int) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s/search/?%s", kudagoBaseURL, url.Values{
		"q":         {query},
		"page_size": {strconv.Itoa(perSource)},
		"location":  {location},
	}.Encode())
	return kudagoFetch(ctx, u, "search", location)
}

// searchKudagoEvents queries the /events/ endpoint with date filters —
// returns only events whose dates overlap the [since, until] window.
// Used when time_range is set (day/week/month/year).
func searchKudagoEvents(ctx context.Context, query string, since, until int64, location string, perSource int) ([]engine.SearxngResult, error) {
	u := fmt.Sprintf("%s/events/?%s", kudagoBaseURL, url.Values{
		"q":            {query},
		"page_size":    {strconv.Itoa(perSource)},
		"location":     {location},
		"actual_since": {strconv.FormatInt(since, 10)},
		"actual_until": {strconv.FormatInt(until, 10)},
		"fields":       {"id,title,slug,description,body_text,site_url,dates,place,price,images"},
	}.Encode())
	return kudagoFetch(ctx, u, "events", location)
}

// kudagoFetch performs the HTTP request, decodes the response, and maps
// results to engine.SearxngResult with registry score constants.
func kudagoFetch(ctx context.Context, rawURL, endpoint, location string) ([]engine.SearxngResult, error) {
	data, err := kudagoRequest(ctx, rawURL, endpoint)
	if err != nil {
		return nil, err
	}
	results := make([]engine.SearxngResult, 0, len(data.Results))
	for i, item := range data.Results {
		results = append(results, kudagoResult(item, i, endpoint, location))
	}
	return results, nil
}

// kudagoRequest performs the HTTP request and decodes the response body.
func kudagoRequest(ctx context.Context, rawURL, endpoint string) (*kudagoSearchResponse, error) {
	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", engine.UserAgentBot)
	req.Header.Set("Accept", "application/json")

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("kudago %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("kudago %s: HTTP %d: %s", endpoint, resp.StatusCode, body)
	}

	var data kudagoSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("kudago %s: decode: %w", endpoint, err)
	}
	return &data, nil
}

// kudagoResult maps one API item at rank i to a SearxngResult with registry
// score constants.
func kudagoResult(item kudagoItem, i int, endpoint, location string) engine.SearxngResult {
	// The events endpoint uses site_url instead of item_url.
	resultURL := item.ItemURL
	if resultURL == "" {
		resultURL = item.SiteURL
	}
	if resultURL == "" {
		resultURL = fmt.Sprintf("https://kudago.com/%s/event/%s/", location, item.Slug)
	}

	// Prefer description (short summary); fall back to body_text.
	content := item.Description
	if content == "" {
		content = item.BodyText
	}
	if content == "" {
		content = "KudaGo: " + item.Ctype
	}

	score := registryTopScore - float64(i)*registryScoreStep
	if score < registryMinScore {
		score = registryMinScore
	}

	return engine.SearxngResult{
		Title:    item.Title,
		URL:      resultURL,
		Content:  content,
		Score:    score,
		Metadata: kudagoMetadata(item, endpoint),
	}
}

func kudagoMetadata(item kudagoItem, endpoint string) map[string]string {
	ctype := item.Ctype
	if ctype == "" && endpoint == "events" {
		ctype = "event"
	}

	meta := map[string]string{
		metaKeySource: kudagoSourceName,
		"ctype":       ctype,
		"city":        item.Location,
	}
	if item.Address != "" {
		meta["address"] = item.Address
	}
	if len(item.Dates) > 0 {
		meta["date_start"] = strconv.FormatInt(item.Dates[0].Start, 10)
	}
	return meta
}
