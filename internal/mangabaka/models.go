// Package mangabaka tracks public MangaBaka reading activity and series search.
package mangabaka

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type Features uint64

const (
	MangaList Features = 1 << iota
	Mention
	Website
	MediaFormat
	MediaStatus
	Description
	Genres
	Tags
	Mangaka
)

const DefaultFeatures Features = MangaList | Mention | Website | MediaFormat | MediaStatus

type User struct {
	Username    string  `json:"username"`
	DisplayName *string `json:"display_name"`
	AvatarURL   *string `json:"avatar_url"`
}

type ProfileData struct {
	User User `json:"user"`
}

type Pagination struct {
	Limit  int     `json:"limit"`
	Cursor *string `json:"cursor"`
	More   bool    `json:"more"`
}

type SeriesTitle struct {
	Language  string   `json:"language"`
	Traits    []string `json:"traits"`
	Title     string   `json:"title"`
	IsPrimary *bool    `json:"is_primary"`
}

type Cover struct {
	Raw  *string `json:"raw"`
	X150 *string `json:"x150"`
	X250 *string `json:"x250"`
	X350 *string `json:"x350"`
}

type SeriesTag struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	IsGenre   bool   `json:"is_genre"`
	IsSpoiler *bool  `json:"is_spoiler"`
	Weight    string `json:"weight"`
}

// FlexNumber accepts either a JSON number or a numeric string.
type FlexNumber float64

func (n *FlexNumber) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*n = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		text = strings.TrimSpace(text)
		if text == "" {
			*n = 0
			return nil
		}
		value, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return err
		}
		*n = FlexNumber(value)
		return nil
	}
	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*n = FlexNumber(value)
	return nil
}

type Series struct {
	ID            int64         `json:"id"`
	State         string        `json:"state"`
	MergedWith    *int64        `json:"merged_with"`
	CanonicalURL  string        `json:"canonical_url"`
	Titles        []SeriesTitle `json:"titles"`
	Cover         Cover         `json:"cover"`
	Authors       []string      `json:"authors"`
	Artists       []string      `json:"artists"`
	Description   *string       `json:"description"`
	Status        string        `json:"status"`
	Type          string        `json:"type"`
	Rating        *float64      `json:"rating"`
	FinalVolume   *FlexNumber   `json:"final_volume"`
	TotalChapters *FlexNumber   `json:"total_chapters"`
	Tags          []SeriesTag   `json:"tags"`
}

type StateChange struct {
	From *string `json:"from"`
	To   *string `json:"to"`
}

type NumberChange struct {
	From *float64 `json:"from"`
	To   *float64 `json:"to"`
}

type ProgressChange struct {
	Chapter *NumberChange `json:"chapter"`
	Volume  *NumberChange `json:"volume"`
}

type ActivityCard struct {
	ID          string          `json:"id"`
	StartedAt   *time.Time      `json:"started_at"`
	EndedAt     *time.Time      `json:"ended_at"`
	UpdateCount int             `json:"update_count"`
	Kind        string          `json:"kind"`
	Series      *Series         `json:"series"`
	State       *StateChange    `json:"state"`
	Rating      *NumberChange   `json:"rating"`
	Progress    *ProgressChange `json:"progress"`
	IsPrivate   bool            `json:"is_private"`
	SeriesCount int             `json:"series_count"`
	Action      string          `json:"action"`
}
