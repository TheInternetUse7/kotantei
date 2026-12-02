package mangabaka

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"kotantei/internal/buildinfo"
)

var (
	ErrRateLimited    = errors.New("MangaBaka request budget exhausted; retry after the cooldown")
	ErrUnavailable    = errors.New("MangaBaka is unavailable")
	ErrNotFound       = errors.New("MangaBaka account or item was not found")
	ErrNotPublic      = errors.New("MangaBaka data is not publicly accessible")
	ErrMalformed      = errors.New("MangaBaka returned incomplete or malformed data")
	ErrResponseBudget = errors.New("MangaBaka response exceeded the size budget")
)

type APIError struct {
	Cause      error
	Status     int
	RetryAfter time.Duration
}

func (e *APIError) Error() string { return e.Cause.Error() }
func (e *APIError) Unwrap() error { return e.Cause }

type ClientOptions struct {
	Endpoint                string
	HTTPClient              *http.Client
	RequestsPerMinute       int
	SearchRequestsPerMinute int
	RequestTimeout          time.Duration
	MaxResponseBytes        int64
	Now                     func() time.Time
	Wait                    func(context.Context, time.Duration) error
}

type Client struct {
	options       ClientOptions
	base          *url.URL
	gate          chan struct{}
	spacing       time.Duration
	searchSpacing time.Duration
	next          time.Time
	nextSearch    time.Time
	blocked       time.Time
	failures      int
}

// Close releases idle connections after all tracking/search work has joined.
func (c *Client) Close() { c.options.HTTPClient.CloseIdleConnections() }

func NewClient(options ClientOptions) (*Client, error) {
	if options.Endpoint == "" {
		options.Endpoint = "https://api.mangabaka.org"
	}
	if options.RequestsPerMinute == 0 {
		options.RequestsPerMinute = 60
	}
	if options.SearchRequestsPerMinute == 0 {
		options.SearchRequestsPerMinute = min(options.RequestsPerMinute, 30)
	}
	if options.RequestTimeout == 0 {
		options.RequestTimeout = 15 * time.Second
	}
	if options.MaxResponseBytes == 0 {
		options.MaxResponseBytes = 1 << 20
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Wait == nil {
		options.Wait = waitFor
	}
	base, err := url.Parse(strings.TrimRight(options.Endpoint, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.Fragment != "" || base.RawQuery != "" {
		return nil, errors.New("invalid MangaBaka client endpoint")
	}
	if options.RequestsPerMinute < 1 || options.RequestsPerMinute > 180 || options.SearchRequestsPerMinute < 1 || options.SearchRequestsPerMinute > 30 || options.RequestTimeout <= 0 || options.MaxResponseBytes < 1 || options.MaxResponseBytes > 16<<20 {
		return nil, errors.New("invalid MangaBaka client limits")
	}
	var httpClient http.Client
	if options.HTTPClient != nil {
		httpClient = *options.HTTPClient
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConns = 2
		transport.MaxIdleConnsPerHost = 1
		transport.MaxConnsPerHost = 1
		transport.IdleConnTimeout = time.Minute
		transport.ResponseHeaderTimeout = options.RequestTimeout
		httpClient.Transport = transport
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	options.HTTPClient = &httpClient
	return &Client{
		options:       options,
		base:          base,
		gate:          make(chan struct{}, 1),
		spacing:       time.Minute / time.Duration(options.RequestsPerMinute),
		searchSpacing: time.Minute / time.Duration(options.SearchRequestsPerMinute),
	}, nil
}

func (c *Client) get(ctx context.Context, path string, query url.Values, isSearch bool, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target := c.endpointURL(path, query)
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.gate }()
	due := c.next
	if isSearch && c.nextSearch.After(due) {
		due = c.nextSearch
	}
	if c.blocked.After(due) {
		due = c.blocked
	}
	if delay := due.Sub(c.options.Now()); delay > 0 {
		if err := c.options.Wait(ctx, delay); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	requestContext, cancel := context.WithTimeout(ctx, c.options.RequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, target, nil)
	if err != nil {
		return ErrMalformed
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", buildinfo.UserAgent)
	now := c.options.Now()
	c.next = now.Add(c.spacing)
	if isSearch {
		c.nextSearch = now.Add(c.searchSpacing)
	}
	response, err := c.options.HTTPClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.serverBackoff()
		if requestContext.Err() != nil {
			return requestContext.Err()
		}
		return ErrUnavailable
	}
	defer response.Body.Close()
	c.consumeHeaders(response.Header, response.StatusCode, isSearch)
	if response.StatusCode == 429 {
		return c.rateError(response.StatusCode)
	}
	if response.StatusCode >= 500 {
		c.serverBackoff()
		return &APIError{Cause: ErrUnavailable, Status: response.StatusCode}
	}
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return &APIError{Cause: ErrNotPublic, Status: response.StatusCode}
	}
	if response.StatusCode == 404 {
		return &APIError{Cause: ErrNotFound, Status: 404}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &APIError{Cause: ErrMalformed, Status: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, c.options.MaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.serverBackoff()
		if requestContext.Err() != nil {
			return requestContext.Err()
		}
		return ErrUnavailable
	}
	if int64(len(body)) > c.options.MaxResponseBytes {
		return ErrResponseBudget
	}
	if !utf8.Valid(body) {
		return ErrMalformed
	}
	var envelope struct {
		Status int `json:"status"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Status != response.StatusCode {
		return ErrMalformed
	}
	if json.Unmarshal(body, out) != nil {
		return ErrMalformed
	}
	c.failures = 0
	return nil
}

func (c *Client) profile(ctx context.Context, username string) (User, error) {
	if !validUsername(username) {
		return User{}, ErrMalformed
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.get(ctx, "/v2/users/"+url.PathEscape(username)+"/profile", nil, false, &envelope); err != nil {
		return User{}, err
	}
	if len(envelope.Data) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Data), []byte("null")) {
		return User{}, ErrMalformed
	}
	var data ProfileData
	if json.Unmarshal(envelope.Data, &data) != nil || !validUsername(data.User.Username) {
		return User{}, ErrMalformed
	}
	return data.User, nil
}

func (c *Client) activityPage(ctx context.Context, username, cursor string, limit int, full bool) (ActivityPageResponse, error) {
	if !validUsername(username) || limit < 1 || limit > 30 {
		return ActivityPageResponse{}, ErrMalformed
	}
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if full {
		query.Set("schema", "full")
	}
	var response ActivityPageResponse
	if err := c.get(ctx, "/v2/users/"+url.PathEscape(username)+"/activity", query, false, &response); err != nil {
		return ActivityPageResponse{}, err
	}
	if response.Pagination == nil || response.Data == nil {
		return ActivityPageResponse{}, ErrMalformed
	}
	return response, nil
}

type ActivityPageResponse struct {
	Pagination *Pagination    `json:"pagination"`
	Data       []ActivityCard `json:"data"`
}

func (c *Client) endpointURL(path string, query url.Values) string {
	resolved := *c.base
	resolved.Path = strings.TrimRight(c.base.Path, "/") + path
	resolved.RawQuery = query.Encode()
	return resolved.String()
}

func (c *Client) consumeHeaders(header http.Header, status int, isSearch bool) {
	now := c.options.Now()
	c.next = now.Add(c.spacing)
	if isSearch {
		c.nextSearch = now.Add(c.searchSpacing)
	}
	pause := retryAfter(header.Get("Retry-After"), now)
	if status == 429 && pause <= 0 {
		pause = 10 * time.Second
	}
	if until := now.Add(pause); pause > 0 && until.After(c.blocked) {
		c.blocked = until
	}
}

func (c *Client) rateError(status int) error {
	now := c.options.Now()
	if !c.blocked.After(now) {
		c.blocked = now.Add(10 * time.Second)
	}
	return &APIError{Cause: ErrRateLimited, Status: status, RetryAfter: c.blocked.Sub(now)}
}

func (c *Client) serverBackoff() {
	if c.failures < 6 {
		c.failures++
	}
	delay := 5 * time.Second
	for n := 1; n < c.failures; n++ {
		delay *= 2
	}
	if delay > 90*time.Second {
		delay = 90 * time.Second
	}
	if due := c.options.Now().Add(delay); due.After(c.blocked) {
		c.blocked = due
	}
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= int64((1<<63-1)/time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

func waitFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func validUsername(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && len(name) <= 256 && utf8.ValidString(name) && !strings.ContainsAny(name, "/\\?#\r\n")
}
