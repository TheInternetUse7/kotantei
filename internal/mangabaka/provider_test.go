package mangabaka

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"kotantei/internal/buildinfo"
	"kotantei/internal/notification"
	"kotantei/internal/store"
	"kotantei/internal/update"
)

func testOutbox(t *testing.T) (*store.Store, *store.Outbox) {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mangabaka.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.DB().Exec(`INSERT INTO guilds(id,channel_id) VALUES ('10','11')`); err != nil {
		t.Fatal(err)
	}
	q, err := store.NewOutbox(s, store.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return s, q
}

func testSeries(id int64, title string) Series {
	ch := FlexNumber(104)
	vol := FlexNumber(12)
	rating := 82.5
	desc := "<p>Test description</p>"
	cover := "https://cdn.mangabaka.dev/cover.jpg"
	spoiler := true
	notSpoiler := false
	primary := true
	return Series{
		ID:            id,
		State:         "active",
		CanonicalURL:  "https://mangabaka.org/manga/8946/Test-Series",
		Titles:        []SeriesTitle{{Language: "en", Traits: []string{"official"}, Title: title, IsPrimary: &primary}},
		Cover:         Cover{X350: &cover},
		Authors:       []string{"Author One"},
		Artists:       []string{"Artist Two"},
		Description:   &desc,
		Status:        "releasing",
		Type:          "manga",
		Rating:        &rating,
		TotalChapters: &ch,
		FinalVolume:   &vol,
		Tags: []SeriesTag{
			{ID: 1, Name: "Fantasy", IsGenre: true},
			{ID: 2, Name: "Magic", IsGenre: false, IsSpoiler: &notSpoiler},
			{ID: 3, Name: "Secret Twist", IsGenre: false, IsSpoiler: &spoiler},
		},
	}
}

func TestLinkQuietlyBaselinesAndReconnectsWithoutRefetching(t *testing.T) {
	s, q := testOutbox(t)
	now := time.Unix(200, 0).UTC()
	var profileCalls, activityCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != buildinfo.UserAgent {
			t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
		}
		switch r.URL.Path {
		case "/v2/users/Jippi/profile":
			profileCalls++
			json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"data":   map[string]any{"user": map[string]any{"username": "Jippi", "display_name": "Jippi", "avatar_url": "https://uploads.mangabaka.org/avatar/a.webp"}},
			})
		case "/v2/users/Jippi/activity":
			activityCalls++
			endedSameSec := time.Unix(200, 0).UTC()
			endedOlder := time.Unix(150, 0).UTC()
			json.NewEncoder(w).Encode(map[string]any{
				"status":     200,
				"pagination": map[string]any{"limit": 30, "cursor": nil, "more": false},
				"data": []ActivityCard{
					{ID: "3h:s:1", EndedAt: &endedSameSec, UpdateCount: 1, Kind: "series", Series: func() *Series { v := testSeries(8946, "Test"); return &v }()},
					{ID: "3h:s:2", EndedAt: &endedOlder, UpdateCount: 1, Kind: "series", Series: func() *Series { v := testSeries(8947, "Older"); return &v }()},
				},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientOptions{Endpoint: server.URL, HTTPClient: server.Client(), Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := NewProvider(q, client, ProviderOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	link, err := provider.Link(context.Background(), "1", "10", "Jippi")
	if err != nil || !link.Created {
		t.Fatalf("link failed: %+v %v", link, err)
	}
	state, err := q.ForUser(context.Background(), "1", "mangabaka")
	if err != nil {
		t.Fatal(err)
	}
	if state.ExternalID != "jippi" || state.Username != "Jippi" || state.Features != int64(DefaultFeatures) || state.Cursors[update.Activity].Value != 200 || !reflect.DeepEqual(state.Cursors[update.Activity].SourceIDs, []string{"3h:s:1:1"}) {
		t.Fatalf("unexpected linked state: %+v", state)
	}
	var events int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&events); err != nil || events != 0 {
		t.Fatalf("expected zero historical events on link, got %d %v", events, err)
	}
	if _, err := s.DB().Exec(`INSERT INTO guilds(id,channel_id) VALUES ('20','21')`); err != nil {
		t.Fatal(err)
	}
	beforeCalls := profileCalls + activityCalls
	relink, err := provider.Link(context.Background(), "1", "20", "ignored-name")
	if err != nil || relink.Created || (profileCalls+activityCalls) != beforeCalls {
		t.Fatalf("reconnect refetched or recreated account: %+v %v", relink, err)
	}
}

func TestCheckHandlesSessionGrowthBulkPrivateAndFormatting(t *testing.T) {
	s, q := testOutbox(t)
	now := time.Unix(200, 0).UTC()
	var fullRequested []string
	var page int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != buildinfo.UserAgent {
			t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
		}
		switch r.URL.Path {
		case "/v2/users/Jippi/profile":
			json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"data":   map[string]any{"user": map[string]any{"username": "Jippi", "display_name": "Jippi Display", "avatar_url": "https://uploads.mangabaka.org/avatar/a.webp"}},
			})
		case "/v2/users/Jippi/activity":
			fullRequested = append(fullRequested, r.URL.Query().Get("schema"))
			page++
			cursor := r.URL.Query().Get("cursor")
			t1 := time.Unix(220, 0).UTC()
			t2 := time.Unix(215, 0).UTC()
			t3 := time.Unix(210, 0).UTC()
			t4 := time.Unix(200, 0).UTC()
			chFrom, chTo := 1.0, 5.0
			ratingTo := 90.0
			reading := "reading"
			completed := "completed"
			series1 := testSeries(8946, "Growing Session")
			series2 := testSeries(8947, "Private Entry")
			if cursor == "" {
				next := "page2"
				json.NewEncoder(w).Encode(map[string]any{
					"status":     200,
					"pagination": map[string]any{"limit": 30, "cursor": &next, "more": true},
					"data": []ActivityCard{
						{
							ID: "3h:s:1", EndedAt: &t1, UpdateCount: 2, Kind: "series",
							Series: &series1, State: &StateChange{To: &completed},
							Rating:   &NumberChange{To: &ratingTo},
							Progress: &ProgressChange{Chapter: &NumberChange{From: &chFrom, To: &chTo}},
						},
						{ID: "3h:bulk:9", EndedAt: &t2, UpdateCount: 1, Kind: "bulk", SeriesCount: 60, Action: "added"},
					},
				})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status":     200,
				"pagination": map[string]any{"limit": 30, "cursor": nil, "more": false},
				"data": []ActivityCard{
					{ID: "3h:s:2", EndedAt: &t3, UpdateCount: 1, Kind: "series", Series: &series2, IsPrivate: true},
					{ID: "3h:s:1", EndedAt: &t4, UpdateCount: 1, Kind: "series", Series: &series1, State: &StateChange{To: &reading}},
				},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientOptions{Endpoint: server.URL, HTTPClient: server.Client(), Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := NewProvider(q, client, ProviderOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Connect(context.Background(), store.AccountLink{
		Provider: "mangabaka", ExternalID: "jippi", UserID: "1", GuildID: "10", Username: "Jippi",
		Cursors: map[update.Stream]update.Cursor{update.Activity: {Value: 200, SourceIDs: []string{"3h:s:1:1"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetFeature(context.Background(), "1", "mangabaka", uint64(Description), true); err != nil {
		t.Fatal(err)
	}
	if err := q.SetFeature(context.Background(), "1", "mangabaka", uint64(Genres), true); err != nil {
		t.Fatal(err)
	}
	if err := q.SetFeature(context.Background(), "1", "mangabaka", uint64(Tags), true); err != nil {
		t.Fatal(err)
	}
	if err := q.SetFeature(context.Background(), "1", "mangabaka", uint64(Mangaka), true); err != nil {
		t.Fatal(err)
	}
	custom := uint32(0x112233)
	if err := q.SetColor(context.Background(), "1", "mangabaka", 2, &custom); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(250, 0).UTC()
	res, err := provider.Check(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != 1 || res.Deliveries != 1 || page != 2 {
		t.Fatalf("unexpected check result: %+v pages=%d", res, page)
	}
	if len(fullRequested) != 2 || fullRequested[0] != "full" || fullRequested[1] != "full" {
		t.Fatalf("expected schema=full when genres/tags enabled, got %v", fullRequested)
	}
	var payload string
	if err := s.DB().QueryRow(`SELECT payload FROM events`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var msg notification.Message
	if err := json.Unmarshal([]byte(payload), &msg); err != nil || len(msg.Embeds) != 1 {
		t.Fatalf("invalid notification payload: %s %v", payload, err)
	}
	embed := msg.Embeds[0]
	if embed.Color != 0x112233 || !strings.Contains(embed.Title, "Growing Session (Manga) [Releasing]") || !strings.Contains(embed.Description, "Read chapters 1 - 5 and completed it") {
		t.Fatalf("unexpected embed formatting: %+v", embed)
	}
	if embed.Footer == nil || embed.Footer.Text != "MangaBaka" || embed.Author == nil || embed.Author.Name != "Jippi Display" {
		t.Fatalf("missing footer/author: %+v", embed)
	}
	fieldText := ""
	for _, f := range embed.Fields {
		fieldText += f.Name + ":" + f.Value + "\n"
	}
	for _, want := range []string{"Score:90/100", "Total:104 ch., 12 v.", "Genres:Fantasy", "Tags:Magic, ||Secret Twist||", "Description:Test description", "Made by:Author One, Artist Two", "By:<@1>"} {
		if !strings.Contains(fieldText, want) {
			t.Fatalf("missing field %q in %s", want, fieldText)
		}
	}
	state, err := q.Snapshot(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if state.Cursors[update.Activity].Value != 220 || !reflect.DeepEqual(state.Cursors[update.Activity].SourceIDs, []string{"3h:s:1:2"}) {
		t.Fatalf("cursor did not advance properly: %+v", state.Cursors[update.Activity])
	}
}

func TestSearchAndRateLimitHandling(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(429)
			json.NewEncoder(w).Encode(map[string]any{"status": 429, "message": "Too Many Requests"})
			return
		}
		if r.URL.Path != "/v2/series/search" || r.URL.Query().Get("q") != "Witch" || r.URL.Query().Get("type") != "manga" {
			t.Fatalf("unexpected search request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"status":     200,
			"pagination": map[string]any{"count": 1, "page": 1, "limit": 5},
			"data":       []Series{testSeries(10, "Witch Hat Atelier")},
		})
	}))
	t.Cleanup(server.Close)
	now := time.Unix(100, 0).UTC()
	var waited []time.Duration
	client, err := NewClient(ClientOptions{
		Endpoint:   server.URL,
		HTTPClient: server.Client(),
		Now:        func() time.Time { return now },
		Wait: func(_ context.Context, d time.Duration) error {
			waited = append(waited, d)
			now = now.Add(d)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if got := formatNumber(6.099999904632568); got != "6.1" {
		t.Fatalf("unexpected float formatting: %q", got)
	}
	if got := formatRating(66.5683333333333); got != "66.57" {
		t.Fatalf("unexpected rating formatting: %q", got)
	}
	if _, err := client.Search(context.Background(), "anime", "Witch", ""); !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected anime search rejection, got %v", err)
	}
	if _, err := client.Search(context.Background(), "manga", "Witch", "manga"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on 429, got %v", err)
	}
	items, err := client.Search(context.Background(), "manga", "Witch", "manga")
	if err != nil {
		t.Fatalf("search after rate cooldown failed: %v", err)
	}
	if len(items) != 1 || SeriesTitleText(items[0]) != "Witch Hat Atelier" || len(waited) != 1 || waited[0] != 10*time.Second {
		t.Fatalf("unexpected search/cooldown behavior: items=%+v waited=%v", items, waited)
	}
}
