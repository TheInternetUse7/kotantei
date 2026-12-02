package mangabaka

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"kotantei/internal/store"
	"kotantei/internal/tracking"
	"kotantei/internal/update"
)

var ErrCollectionBudget = tracking.ErrCollectionBudget

type ProviderOptions struct {
	PageSize     int
	MaxPages     int
	MaxRecords   int
	MaxBytes     int
	CheckTimeout time.Duration
	Now          func() time.Time
}

type Provider struct {
	queue   *store.Outbox
	client  *Client
	options ProviderOptions
}

type CheckResult struct {
	store.PollResult
}

func NewProvider(queue *store.Outbox, client *Client, options ProviderOptions) (*Provider, error) {
	if queue == nil || client == nil {
		return nil, errors.New("MangaBaka provider requires an outbox and client")
	}
	if options.PageSize == 0 {
		options.PageSize = 30
	}
	if options.MaxPages == 0 {
		options.MaxPages = 64
	}
	if options.MaxRecords == 0 {
		options.MaxRecords = 512
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = 4 << 20
	}
	if options.CheckTimeout == 0 {
		options.CheckTimeout = 3 * time.Minute
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.PageSize < 1 || options.PageSize > 30 || options.MaxPages < 1 || options.MaxRecords < 1 || options.MaxBytes < 1 || options.CheckTimeout <= 0 {
		return nil, errors.New("invalid MangaBaka collection limits")
	}
	limits := queue.Limits()
	options.MaxRecords = min(options.MaxRecords, limits.MaxRecords)
	options.MaxBytes = min(options.MaxBytes, limits.MaxBatchBytes)
	return &Provider{queue: queue, client: client, options: options}, nil
}

// Link quietly baselines a public MangaBaka profile. Existing accounts only
// gain the shared guild membership without refetching or resetting baselines.
func (p *Provider) Link(parent context.Context, userID, guildID, username string) (store.LinkResult, error) {
	ctx, cancel := context.WithTimeout(parent, p.options.CheckTimeout)
	defer cancel()
	if !discordID(userID) || !discordID(guildID) {
		return store.LinkResult{}, store.ErrInvalidPoll
	}
	state, err := p.queue.ForUser(ctx, userID, "mangabaka")
	if err == nil {
		return p.queue.Connect(ctx, store.AccountLink{Provider: "mangabaka", ExternalID: state.ExternalID, UserID: userID, GuildID: guildID, Username: state.Username})
	}
	if !errors.Is(err, store.ErrAccountNotFound) {
		return store.LinkResult{}, err
	}
	username = strings.TrimSpace(username)
	if !validUsername(username) {
		return store.LinkResult{}, ErrMalformed
	}
	fence, err := p.fence()
	if err != nil {
		return store.LinkResult{}, err
	}
	budget := collectionBudget{options: p.options}
	if err := budget.request(); err != nil {
		return store.LinkResult{}, err
	}
	user, err := p.client.profile(ctx, username)
	if err != nil {
		return store.LinkResult{}, err
	}
	if err := budget.retain(user); err != nil {
		return store.LinkResult{}, err
	}
	cards, err := p.activities(ctx, user.Username, update.Cursor{Value: fence}, fence, false, &budget)
	if err != nil {
		return store.LinkResult{}, err
	}
	sourceIDs := []string{}
	for _, card := range cards {
		if card.EndedAt != nil && card.EndedAt.Unix() == fence {
			sourceIDs = append(sourceIDs, cardSourceID(card))
		}
	}
	return p.queue.Connect(ctx, store.AccountLink{
		Provider:   "mangabaka",
		ExternalID: strings.ToLower(user.Username),
		UserID:     userID,
		GuildID:    guildID,
		Username:   user.Username,
		Cursors: map[update.Stream]update.Cursor{
			update.Activity: {Value: fence, SourceIDs: sourceIDs},
		},
	})
}

// Check stages MangaBaka reading activity before committing to the outbox.
func (p *Provider) Check(parent context.Context, accountID int64) (CheckResult, error) {
	ctx, cancel := context.WithTimeout(parent, p.options.CheckTimeout)
	defer cancel()
	state, err := p.queue.Snapshot(ctx, accountID)
	if err != nil {
		return CheckResult{}, err
	}
	if state.Provider != "mangabaka" || !validUsername(state.ExternalID) {
		return CheckResult{}, store.ErrInvalidPoll
	}
	fence, err := p.fence()
	if err != nil {
		return CheckResult{}, err
	}
	flags := Features(state.Features)
	budget := collectionBudget{options: p.options}
	if err := budget.request(); err != nil {
		return CheckResult{}, err
	}
	lookupName := state.Username
	if !validUsername(lookupName) {
		lookupName = state.ExternalID
	}
	user, err := p.client.profile(ctx, lookupName)
	if err != nil {
		return CheckResult{}, err
	}
	if strings.ToLower(user.Username) != state.ExternalID {
		return CheckResult{}, ErrMalformed
	}
	if err := budget.retain(user); err != nil {
		return CheckResult{}, err
	}
	var cards []ActivityCard
	if flags&MangaList != 0 {
		full := flags&(Genres|Tags) != 0
		cards, err = p.activities(ctx, user.Username, state.Cursors[update.Activity], fence, full, &budget)
		if err != nil {
			return CheckResult{}, err
		}
	}
	input := store.Poll{
		AccountID:        accountID,
		ExpectedRevision: state.Revision,
		Now:              time.Unix(fence, 0).UTC(),
		Username:         &user.Username,
	}
	cursor := state.Cursors[update.Activity]
	latest := map[int64]ActivityCard{}
	for _, card := range cards {
		observation := cardObservation(card)
		if cursor.Contains(observation) {
			continue
		}
		if card.Kind != "series" || card.IsPrivate || card.Series == nil || card.Series.ID <= 0 || card.Series.State == "deleted" || (card.State != nil && card.State.To == nil && card.State.From != nil) {
			input.Observations = append(input.Observations, observation)
			continue
		}
		if previous, ok := latest[card.Series.ID]; ok {
			if newerCard(card, previous) {
				input.Observations = append(input.Observations, cardObservation(previous))
				latest[card.Series.ID] = card
			} else {
				input.Observations = append(input.Observations, observation)
			}
		} else {
			latest[card.Series.ID] = card
		}
	}
	ids := make([]int64, 0, len(latest))
	for id := range latest {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		card := latest[id]
		payload, err := activityPayload(card, user, state)
		if err != nil {
			return CheckResult{}, err
		}
		if len(payload) > p.queue.Limits().MaxPayloadBytes {
			return CheckResult{}, ErrCollectionBudget
		}
		if err := budget.retainPayload(payload); err != nil {
			return CheckResult{}, err
		}
		input.Events = append(input.Events, update.Event{
			Stream:     update.Activity,
			Kind:       update.List,
			SourceID:   cardSourceID(card),
			Subject:    update.Subject{Kind: update.MangaSubject, ID: strconv.FormatInt(card.Series.ID, 10)},
			OccurredAt: card.EndedAt.UTC(),
			Payload:    payload,
		})
	}
	recorded, err := p.queue.Record(ctx, input)
	if err != nil {
		return CheckResult{}, err
	}
	return CheckResult{PollResult: recorded}, nil
}

func (p *Provider) activities(ctx context.Context, username string, cursor update.Cursor, fence int64, full bool, budget *collectionBudget) ([]ActivityCard, error) {
	if cursor.Value < 0 || cursor.Value >= math.MaxInt32 {
		return nil, ErrMalformed
	}
	result := []ActivityCard{}
	seen := map[string]bool{}
	seenCursors := map[string]bool{"": true}
	nextCursor := ""
	previousTime := int64(math.MaxInt64)
	for {
		if err := budget.request(); err != nil {
			return nil, err
		}
		page, err := p.client.activityPage(ctx, username, nextCursor, p.options.PageSize, full)
		if err != nil {
			return nil, err
		}
		older := false
		unseen := 0
		for _, card := range page.Data {
			if strings.TrimSpace(card.ID) == "" || card.EndedAt == nil || card.UpdateCount < 1 {
				return nil, ErrMalformed
			}
			endedUnix := card.EndedAt.Unix()
			if endedUnix < 0 || endedUnix >= math.MaxInt32 || endedUnix > previousTime {
				return nil, ErrMalformed
			}
			previousTime = endedUnix
			if card.Kind == "series" && card.Series != nil && card.Series.ID <= 0 {
				return nil, ErrMalformed
			}
			if endedUnix < cursor.Value {
				older = true
				continue
			}
			if endedUnix > fence {
				continue
			}
			if err := budget.record(card); err != nil {
				return nil, err
			}
			sourceID := cardSourceID(card)
			if seen[sourceID] {
				continue
			}
			seen[sourceID] = true
			unseen++
			result = append(result, card)
		}
		if older || !page.Pagination.More || page.Pagination.Cursor == nil || *page.Pagination.Cursor == "" {
			return result, nil
		}
		token := *page.Pagination.Cursor
		if len(token) > 1024 {
			return nil, ErrCollectionBudget
		}
		if seenCursors[token] || (unseen == 0 && len(page.Data) > 0 && previousTime <= fence) {
			return nil, tracking.ErrPaginationCycle
		}
		seenCursors[token] = true
		nextCursor = token
	}
}

type collectionBudget struct {
	options                  ProviderOptions
	requests, records, bytes int
}

func (b *collectionBudget) request() error {
	if b.requests >= b.options.MaxPages {
		return ErrCollectionBudget
	}
	b.requests++
	return nil
}

func (b *collectionBudget) retain(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ErrMalformed
	}
	return b.retainPayload(encoded)
}

func (b *collectionBudget) retainPayload(value []byte) error { return b.reserve(len(value)) }

func (b *collectionBudget) reserve(size int) error {
	if size > b.options.MaxBytes-b.bytes {
		return ErrCollectionBudget
	}
	b.bytes += size
	return nil
}

func (b *collectionBudget) record(value any) error {
	if b.records >= b.options.MaxRecords {
		return ErrCollectionBudget
	}
	if err := b.retain(value); err != nil {
		return err
	}
	b.records++
	return nil
}

func (p *Provider) fence() (int64, error) {
	at := p.options.Now()
	seconds := at.Unix()
	if at.IsZero() || seconds < 0 || seconds >= math.MaxInt32 {
		return 0, ErrMalformed
	}
	return seconds, nil
}

func discordID(id string) bool {
	number, err := strconv.ParseUint(id, 10, 64)
	return err == nil && number > 0 && strconv.FormatUint(number, 10) == id
}

func cardSourceID(card ActivityCard) string {
	return card.ID + ":" + strconv.Itoa(card.UpdateCount)
}

func cardObservation(card ActivityCard) update.Observation {
	return update.Observation{
		Stream:   update.Activity,
		Value:    card.EndedAt.Unix(),
		SourceID: cardSourceID(card),
	}
}

func newerCard(a, b ActivityCard) bool {
	if !a.EndedAt.Equal(*b.EndedAt) {
		return a.EndedAt.After(*b.EndedAt)
	}
	if a.UpdateCount != b.UpdateCount {
		return a.UpdateCount > b.UpdateCount
	}
	return a.ID > b.ID
}
