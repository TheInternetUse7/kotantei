package mangabaka

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

var searchFormats = []string{"manga", "novel", "manhwa", "manhua", "oel", "other"}

// Search returns at most five public series results. It shares the client's
// tracking/linking limiter with a 30-requests/minute search cap.
func (c *Client) Search(ctx context.Context, kind, query, format string) ([]Series, error) {
	query = strings.TrimSpace(query)
	format = strings.ToLower(strings.TrimSpace(format))
	if kind != "manga" || query == "" || !utf8.ValidString(query) || utf8.RuneCountInString(query) > 200 || (format != "" && !slices.Contains(searchFormats, format)) {
		return nil, ErrMalformed
	}
	params := url.Values{
		"q":      {query},
		"limit":  {"5"},
		"schema": {"full"},
	}
	if format != "" {
		params.Set("type", format)
	}
	var envelope struct {
		Pagination *struct{} `json:"pagination"`
		Data       []Series  `json:"data"`
	}
	if err := c.get(ctx, "/v2/series/search", params, true, &envelope); err != nil {
		return nil, err
	}
	if envelope.Pagination == nil || envelope.Data == nil || len(envelope.Data) > 5 {
		return nil, ErrMalformed
	}
	seen := map[int64]bool{}
	for _, series := range envelope.Data {
		if series.ID <= 0 || seen[series.ID] || seriesTitle(series) == "" || (format != "" && series.Type != format) {
			return nil, ErrMalformed
		}
		seen[series.ID] = true
	}
	return envelope.Data, nil
}
