package mangabaka

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"kotantei/internal/notification"
	"kotantei/internal/store"
)

var htmlTags = regexp.MustCompile(`<[^>]*>`)

var statusOrder = []string{
	"reading",
	"plan_to_read",
	"completed",
	"dropped",
	"paused",
	"rereading",
	"considering",
}

var statusColors = []uint32{
	0x3db4f2, // reading
	0xf79a63, // plan_to_read
	0x7bd555, // completed
	0xe85d75, // dropped
	0xfa7a7a, // paused
	0x3db4f2, // rereading
	0x95a5a6, // considering
}

func activityPayload(card ActivityCard, user User, state store.Snapshot) (json.RawMessage, error) {
	if card.IsPrivate || card.Series == nil || card.Series.ID <= 0 || card.EndedAt == nil {
		return nil, ErrNotPublic
	}
	series := *card.Series
	if series.State == "deleted" {
		return nil, ErrNotPublic
	}
	flags := Features(state.Features)
	statusName := currentStatus(card)
	statusIndex := slices.Index(statusOrder, statusName)
	if statusIndex < 0 {
		statusIndex = 0
	}
	embed := notification.Embed{
		Title:     mediaTitle(series, flags),
		URL:       seriesURL(series),
		Author:    profileAuthor(user),
		Thumbnail: &notification.Image{URL: coverURL(series.Cover)},
		Color:     overrideColor(state, uint8(statusIndex), statusColors[statusIndex]),
	}
	at := card.EndedAt.UTC()
	embed.Timestamp = &at
	embed.Description = describeActivity(card, statusName)
	if card.Rating != nil && card.Rating.To != nil && *card.Rating.To > 0 {
		addField(&embed, "Score", formatRating(*card.Rating.To)+"/100", true)
	}
	addTotals(&embed, series)
	enrichEmbed(&embed, series, flags)
	return finishEmbed(embed, state)
}

func finishEmbed(embed notification.Embed, state store.Snapshot) (json.RawMessage, error) {
	flags := Features(state.Features)
	mention := ""
	if flags&Mention != 0 {
		mention = state.UserID
		addField(&embed, "By", "<@"+mention+">", true)
	}
	if flags&Website != 0 {
		embed.Footer = &notification.Footer{Text: "MangaBaka", IconURL: "https://mangabaka.org/images/maomao/512x512.png"}
	}
	return notification.Payload(embed, mention)
}

func profileAuthor(user User) *notification.Author {
	name := user.Username
	if user.DisplayName != nil && strings.TrimSpace(*user.DisplayName) != "" {
		name = *user.DisplayName
	}
	avatar := ""
	if user.AvatarURL != nil {
		avatar = notification.SafeURL(*user.AvatarURL)
	}
	return &notification.Author{
		Name:    plainText(name),
		URL:     "https://mangabaka.org/u/" + user.Username,
		IconURL: avatar,
	}
}

func currentStatus(card ActivityCard) string {
	if card.State != nil && card.State.To != nil && *card.State.To != "" {
		return *card.State.To
	}
	if card.State != nil && card.State.From != nil && *card.State.From != "" {
		return *card.State.From
	}
	return "reading"
}

func describeActivity(card ActivityCard, status string) string {
	progress := progressDescription(card.Progress)
	stateVerb := statusAction(card.State, status)
	switch {
	case progress != "" && card.State != nil && card.State.To != nil && (*card.State.To == "completed" || *card.State.To == "dropped" || *card.State.To == "paused"):
		return progress + " and " + strings.ToLower(statusLabel(*card.State.To)) + " it"
	case progress != "" && card.State != nil && card.State.To != nil && *card.State.To != "":
		return stateVerb + " (" + progress + ")"
	case progress != "":
		return progress
	case stateVerb != "":
		return stateVerb
	case card.Rating != nil && card.Rating.To != nil && *card.Rating.To > 0:
		return fmt.Sprintf("Rated %s/100", formatRating(*card.Rating.To))
	default:
		return statusLabel(status)
	}
}

func statusAction(change *StateChange, status string) string {
	if change == nil || change.To == nil || *change.To == "" {
		return ""
	}
	switch *change.To {
	case "reading":
		return "Started reading"
	case "rereading":
		return "Started rereading"
	case "plan_to_read":
		return "Plans to read"
	case "completed":
		return "Completed"
	case "dropped":
		return "Dropped"
	case "paused":
		return "Paused reading"
	case "considering":
		return "Considering"
	default:
		return statusLabel(status)
	}
}

func statusLabel(status string) string {
	switch status {
	case "plan_to_read":
		return "Plan to read"
	case "rereading":
		return "Rereading"
	case "completed":
		return "Completed"
	case "dropped":
		return "Dropped"
	case "paused":
		return "Paused"
	case "considering":
		return "Considering"
	default:
		return "Reading"
	}
}

func progressDescription(progress *ProgressChange) string {
	if progress == nil {
		return ""
	}
	var parts []string
	if text := unitProgress(progress.Chapter, "chapter"); text != "" {
		parts = append(parts, text)
	}
	if text := unitProgress(progress.Volume, "volume"); text != "" {
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Read " + strings.Join(parts, ", ")
}

func unitProgress(change *NumberChange, unit string) string {
	if change == nil || change.To == nil {
		return ""
	}
	to := *change.To
	if to < 0 || math.IsNaN(to) || math.IsInf(to, 0) {
		return ""
	}
	if change.From != nil && *change.From > 0 && *change.From < to {
		return fmt.Sprintf("%ss %s - %s", unit, formatNumber(*change.From), formatNumber(to))
	}
	return fmt.Sprintf("%s %s", unit, formatNumber(to))
}

func seriesTitle(series Series) string {
	for _, language := range []string{"en", "ja-Latn", "ko-Latn", "zh-Latn"} {
		for _, item := range series.Titles {
			if item.Language == language && item.IsPrimary != nil && *item.IsPrimary && strings.TrimSpace(item.Title) != "" {
				return strings.TrimSpace(item.Title)
			}
		}
		for _, item := range series.Titles {
			if item.Language == language && strings.TrimSpace(item.Title) != "" {
				return strings.TrimSpace(item.Title)
			}
		}
	}
	for _, item := range series.Titles {
		if item.IsPrimary != nil && *item.IsPrimary && strings.TrimSpace(item.Title) != "" {
			return strings.TrimSpace(item.Title)
		}
	}
	for _, item := range series.Titles {
		if strings.TrimSpace(item.Title) != "" {
			return strings.TrimSpace(item.Title)
		}
	}
	return ""
}

func SeriesTitleText(series Series) string { return plainText(seriesTitle(series)) }

func mediaTitle(series Series, flags Features) string {
	title := seriesTitle(series)
	if title == "" {
		title = fmt.Sprintf("Manga #%d", series.ID)
	}
	title = plainText(title)
	if flags&MediaFormat != 0 && series.Type != "" {
		labels := map[string]string{
			"manga":  "Manga",
			"novel":  "Novel",
			"manhwa": "Manhwa",
			"manhua": "Manhua",
			"oel":    "OEL",
			"other":  "Other",
		}
		format := series.Type
		if label, ok := labels[format]; ok {
			format = label
		}
		title += " (" + format + ")"
	}
	if flags&MediaStatus != 0 && series.Status != "" {
		title += " [" + sentence(strings.ReplaceAll(series.Status, "_", " ")) + "]"
	}
	return title
}

func seriesURL(series Series) string {
	if safe := notification.SafeURL(series.CanonicalURL); safe != "" {
		return safe
	}
	return "https://mangabaka.org/manga/" + strconv.FormatInt(series.ID, 10)
}

func coverURL(cover Cover) string {
	for _, candidate := range []*string{cover.X350, cover.Raw, cover.X250, cover.X150} {
		if candidate != nil {
			if safe := notification.SafeURL(*candidate); safe != "" {
				return safe
			}
		}
	}
	return ""
}

func CoverURL(series Series) string { return coverURL(series.Cover) }

func SeriesURL(series Series) string { return seriesURL(series) }

func SeriesGenres(series Series) []string {
	var genres []string
	for _, tag := range series.Tags {
		if tag.IsGenre && strings.TrimSpace(tag.Name) != "" {
			genres = append(genres, plainText(tag.Name))
		}
	}
	return genres
}

func addTotals(embed *notification.Embed, series Series) {
	var parts []string
	if series.TotalChapters != nil && *series.TotalChapters > 0 {
		parts = append(parts, formatNumber(float64(*series.TotalChapters))+" ch.")
	}
	if series.FinalVolume != nil && *series.FinalVolume > 0 {
		parts = append(parts, formatNumber(float64(*series.FinalVolume))+" v.")
	}
	addField(embed, "Total", strings.Join(parts, ", "), true)
}

func enrichEmbed(embed *notification.Embed, series Series, flags Features) {
	if flags&Genres != 0 {
		addField(embed, "Genres", strings.Join(SeriesGenres(series), ", "), false)
	}
	if flags&Tags != 0 {
		var names []string
		for _, tag := range series.Tags {
			if tag.IsGenre || strings.TrimSpace(tag.Name) == "" {
				continue
			}
			name := plainText(tag.Name)
			if tag.IsSpoiler != nil && *tag.IsSpoiler {
				name = "||" + strings.ReplaceAll(name, "|", "") + "||"
			}
			names = append(names, name)
			if len(names) == 7 {
				break
			}
		}
		addField(embed, "Tags", strings.Join(names, ", "), false)
	}
	if flags&Description != 0 && series.Description != nil {
		addField(embed, "Description", shortText(plainText(*series.Description), 350), false)
	}
	if flags&Mangaka != 0 {
		var credits []string
		seen := map[string]bool{}
		for _, author := range series.Authors {
			name := plainText(author)
			if name != "" && !seen[name] {
				seen[name] = true
				credits = append(credits, name)
			}
		}
		for _, artist := range series.Artists {
			name := plainText(artist)
			if name != "" && !seen[name] {
				seen[name] = true
				credits = append(credits, name)
			}
		}
		if len(credits) > 7 {
			credits = credits[:7]
		}
		addField(embed, "Made by", strings.Join(credits, ", "), false)
	}
}

func addField(embed *notification.Embed, name, value string, inline bool) {
	if strings.TrimSpace(value) != "" {
		embed.Fields = append(embed.Fields, notification.Field{Name: name, Value: value, Inline: inline})
	}
}

func overrideColor(state store.Snapshot, kind uint8, fallback uint32) uint32 {
	for _, color := range state.Colors {
		if color.UpdateType == kind {
			return color.ColorValue
		}
	}
	return fallback
}

func formatNumber(value float64) string {
	return strconv.FormatFloat(float64(float32(value)), 'f', -1, 32)
}

func formatRating(value float64) string {
	return strconv.FormatFloat(math.Round(value*100)/100, 'f', -1, 64)
}

func plainText(value string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTags.ReplaceAllString(value, "")))
}

func shortText(value string, limit int) string {
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return value
}

func sentence(value string) string {
	runes := []rune(value)
	if len(runes) > 0 {
		runes[0] = unicode.ToUpper(runes[0])
	}
	return string(runes)
}
