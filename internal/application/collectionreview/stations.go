package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// StationMention is a station name the text model listed for the station
// search. It is kept apart from the entities shown to people.
type StationMention struct {
	ID     int64 `json:"id,omitempty"`
	ItemID int64 `json:"item_id"`
	// Text is how the corrected transcript writes it, Original how the
	// transcription did when that was corrected.
	Text     string  `json:"text"`
	Original *string `json:"original"`
	Reading  *string `json:"reading"`
	Role     string  `json:"role"`
	// Route numbers the names thought to lie on one route, across all the
	// parts a long recording is sent in.
	Route *int `json:"route"`
}

// Coreference are two spellings of a recording that the text model suspects to
// be one station, heard differently in two announcements. The decision model
// is told of it; nothing is joined or corrected because of it.
type Coreference struct {
	A string `json:"a"`
	B string `json:"b"`
}

// Route tells a later part of a long recording the routes found so far.
type Route struct {
	Route    int      `json:"route"`
	Stations []string `json:"stations"`
}

// StationQuestion is what the station search and the decision are made from:
// one recording's result of the text model, whole.
type StationQuestion struct {
	ID              int64            `json:"document_id"`
	Folder          *string          `json:"folder_title"`
	DocumentSummary *string          `json:"document_summary"`
	Items           []StationItem    `json:"items"`
	Mentions        []StationMention `json:"mentions"`
	Coreferences    []Coreference    `json:"coreference_candidates,omitempty"`
	Tagging         *Tagging         `json:"tagging,omitempty"`
	Placement       *Placement       `json:"placement,omitempty"`
	Joined          []JoinedNames    `json:"joined,omitempty"`
}

// JoinedNames are the names for the whole of the items ItemIDs, given with
// the last of them. They can hold a station spoken in any of those items.
type JoinedNames struct {
	ItemID  int64   `json:"item_id"`
	ItemIDs []int64 `json:"item_ids"`
	Title   *string `json:"title"`
	Summary *string `json:"summary"`
}

type StationItem struct {
	ID        int64    `json:"id"`
	Text      string   `json:"text"`
	Title     *string  `json:"title"`
	Summary   *string  `json:"summary"`
	Formatted *string  `json:"formatted"`
	Entities  []string `json:"entities"`
	Keywords  []string `json:"keywords"`
}

// Patch replaces one occurrence of a name in the text model's result. ItemID
// is nil for the recording's own folder name and summary.
type Patch struct {
	ItemID *int64 `json:"item_id"`
	Field  string `json:"field"`
	Index  *int   `json:"index,omitempty"`
	Before string `json:"before"`
	// Occurrence counts Before in the value, from 1, without overlaps. It
	// refers to the value as the text model left it, whatever other patches do.
	Occurrence int    `json:"occurrence"`
	After      string `json:"after"`
	MentionID  int64  `json:"mention_id"`
	StationID  *int64 `json:"station_id"`
}

// StationDecision is what was decided for one name.
type StationDecision struct {
	MentionIDs  []int64  `json:"mention_ids"`
	Text        string   `json:"text"`
	Outcome     string   `json:"outcome"`
	StationID   *int64   `json:"station_id"`
	StationName *string  `json:"station_name"`
	Probability *float64 `json:"probability"`
}

// StationAnswer is the Gateway's answer to a StationQuestion.
type StationAnswer struct {
	ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	RequestID     string                       `json:"request_id,omitempty"`
	Model         string                       `json:"model,omitempty"`
	Usage         *Usage                       `json:"usage,omitempty"`
	StationProgress
}

// StationProgress is the finished second stage. Skipped says why nothing was
// asked, or why the answer could not be used; the text model's result then
// stands as it is.
type StationProgress struct {
	Skipped   string            `json:"skipped,omitempty"`
	Decisions []StationDecision `json:"decisions,omitempty"`
	Patches   []Patch           `json:"patches,omitempty"`
	// Tags is nil when the Gateway asked the model about no tag.
	Tags *[]SelectedTag `json:"tags,omitempty"`
	// Placements is nil when the Gateway was asked about no folder.
	Placements *[]SelectedFolder `json:"placements,omitempty"`
}

const (
	skippedDisabled = "disabled"
	skippedNoNames  = "no_station_names"
	skippedUnusable = "answer_unusable"
	skippedRefused  = "request_refused"
)

// Bounds of the Gateway's request.
const (
	maximumMentions     = 5000
	maximumMentionRunes = 100
)

// noteMentions keeps the names of the items just accepted. A name must be in
// the text it was listed for: when its correction was not applied, that is the
// spelling before it.
func (m *member) noteMentions(accepted []Edit, sent []Item, mentions []StationMention) {
	texts := make(map[int64]string, len(accepted))
	edits := editsByID(accepted)
	for _, item := range sent {
		if edit, ok := edits[item.ID]; ok {
			texts[item.ID] = correctedText(item, edit)
		}
	}
	for _, mention := range mentions {
		text, ok := texts[mention.ItemID]
		if !ok || mention.Text == "" || utf8.RuneCountInString(mention.Text) > maximumMentionRunes ||
			len(m.progress.Text.Mentions) >= maximumMentions {
			m.left.add("station_mention_not_usable", 1)
			continue
		}
		for _, value := range []**string{&mention.Original, &mention.Reading} {
			if *value != nil && (**value == "" || utf8.RuneCountInString(**value) > maximumMentionRunes) {
				*value = nil
			}
		}
		if !strings.Contains(text, mention.Text) {
			if mention.Original == nil || !strings.Contains(text, *mention.Original) {
				m.left.add("station_mention_not_in_text", 1)
				continue
			}
			mention.Text, mention.Original = *mention.Original, nil
		}
		if mention.Role == "" {
			mention.Role = "unknown"
		}
		if mention.Route != nil && *mention.Route < 1 {
			mention.Route = nil
		}
		mention.ID = int64(len(m.progress.Text.Mentions) + 1)
		m.progress.Text.Mentions = append(m.progress.Text.Mentions, mention)
	}
}

// noteCoreferences keeps the pairs of every part. They name stations by their
// spelling, so those of several parts need nothing to tell them apart.
func (m *member) noteCoreferences(pairs []Coreference) {
	for _, pair := range pairs {
		if pair.A == "" || pair.B == "" || pair.A == pair.B || max(utf8.RuneCountInString(pair.A), utf8.RuneCountInString(pair.B)) > maximumMentionRunes ||
			len(m.progress.Text.Coreferences) >= maximumMentions {
			m.left.add("coreference_not_usable", 1)
		} else if !slices.Contains(m.progress.Text.Coreferences, pair) {
			m.progress.Text.Coreferences = append(m.progress.Text.Coreferences, pair)
		}
	}
}

// Most stations of a route told to a later part, the last ones first to stay:
// the recording continues from there. The destination stays however long ago it
// was named, because it is reached last.
const maximumRouteStations = 30

// routes lists the routes found in the parts already answered.
func (m *member) routes() []Route {
	stations, destinations := map[int][]string{}, map[int][]string{}
	for _, mention := range m.progress.Text.Mentions {
		if mention.Route == nil {
			continue
		}
		if !slices.Contains(stations[*mention.Route], mention.Text) {
			stations[*mention.Route] = append(stations[*mention.Route], mention.Text)
		}
		if mention.Role == "destination" && !slices.Contains(destinations[*mention.Route], mention.Text) {
			destinations[*mention.Route] = append(destinations[*mention.Route], mention.Text)
		}
	}
	routes := make([]Route, 0, len(stations))
	for route, names := range stations {
		last := names[max(0, len(names)-maximumRouteStations):]
		var first []string
		for _, destination := range destinations[route] {
			if len(first) < maximumRouteStations && !slices.Contains(last, destination) {
				first = append(first, destination)
			}
		}
		routes = append(routes, Route{Route: route, Stations: slices.Concat(first, last[min(len(first), len(last)):])})
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Route < routes[j].Route })
	return routes[max(0, len(routes)-200):]
}

// skipStations finishes the second stage where there is nothing to decide:
// the policy of the job leaves it out, or the recording names no station and
// the organization has no tag or folder to select. Whether names that were found need
// the decision model, only the Gateway can tell.
func (m *member) skipStations() {
	switch {
	case !m.job.ProperNouns:
		m.progress.Stations = &StationProgress{Skipped: skippedDisabled}
	case len(m.progress.Text.Mentions) == 0 && !m.offersTags() && !m.offersFolders():
		m.progress.Stations = &StationProgress{Skipped: skippedNoNames}
	}
}

// decided reports that the decision model answered about the station names,
// whatever it chose. An answer about the tags alone does not count.
func (s *StationProgress) decided() bool { return s != nil && s.Skipped == "" }

func (m *member) stationQuestion() StationQuestion {
	text := m.progress.Text
	// A recording without station names has neither: the Gateway wants empty lists, not null.
	question := StationQuestion{ID: m.job.ID, Folder: text.Folder, DocumentSummary: text.DocumentSummary,
		Items: []StationItem{}, Mentions: append([]StationMention{}, text.Mentions...), Coreferences: text.Coreferences}
	mentioned := map[int64]bool{}
	for _, mention := range text.Mentions {
		mentioned[mention.ItemID] = true
	}
	edits := editsByID(text.Items)
	for _, item := range m.input.Items {
		if !mentioned[item.ID] {
			continue
		}
		edit := edits[item.ID]
		question.Items = append(question.Items, StationItem{ID: item.ID, Text: correctedText(item, edit), Title: edit.Title,
			Summary: edit.Summary, Formatted: edit.Formatted,
			Entities: append([]string{}, edit.Entities...), Keywords: append([]string{}, edit.Keywords...)})
	}
	question.Tagging = m.tagging(mentioned)
	question.Placement = m.placement(mentioned)
	question.Joined = m.joinedNames(edits, mentioned)
	return question
}

// joinedNames lists the joined names that can hold a station name.
func (m *member) joinedNames(edits map[int64]Edit, mentioned map[int64]bool) []JoinedNames {
	var joined []JoinedNames
	var members []int64
	names := false
	for _, item := range m.input.Items {
		edit := edits[item.ID]
		if !edit.continues() {
			members, names = nil, false
		}
		members, names = append(members, item.ID), names || mentioned[item.ID]
		if names && (edit.JoinedTitle != nil || edit.JoinedSummary != nil) {
			joined = append(joined, JoinedNames{ItemID: item.ID, ItemIDs: slices.Clone(members), Title: edit.JoinedTitle, Summary: edit.JoinedSummary})
		}
	}
	return joined
}

// decideStations finishes the second stage of a review whose text is
// complete: it is asked once, about the whole recording, however many
// requests the text took. An error leaves the text checkpoint in place, so
// the next attempt starts here again and not at the text model.
func (w Worker) decideStations(ctx context.Context, m *member) error {
	if m.progress.Stations != nil {
		return nil
	}
	m.progress.Text.Complete = true
	if m.skipStations(); m.progress.Stations != nil {
		return nil
	}
	if err := w.Store.RenewLease(ctx, *m.job); err != nil {
		return err
	}
	started := time.Now()
	answer, err := w.AI.(DocumentProvider).DecideStations(ctx, m.stationQuestion())
	var denial *audioanalysis.GatewayError
	posts := answer.ProviderPosts
	if errors.As(err, &denial) {
		posts = denial.Failure.ProviderPosts
	}
	if len(posts) > 0 {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = w.Store.RecordProviderPosts(audit, *m.job, stationStage, posts)
		cancel()
	}
	record := StageRecord{Stage: stationStage, RequestID: answer.RequestID, Model: answer.Model, Usage: answer.Usage,
		Primary: answer.Model != ""}
	progress := answer.StationProgress
	if err != nil {
		slog.Info("station decision failed", "collection_review_id", m.job.ID, "failure_class", failureClassOf(err),
			"elapsed_ms", time.Since(started).Milliseconds())
		reason := stationsGivenUp(denial)
		if reason == "" && m.tagsAlone(ctx, err) {
			reason = skippedNoNames
		}
		if reason == "" {
			return err
		}
		if reason == skippedUnusable {
			audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = w.Store.RecordProviderResponse(audit, *m.job, stationStage, denial.Failure)
			cancel()
		}
		progress = StationProgress{Skipped: reason}
		record = StageRecord{Stage: stationStage}
		if denial != nil {
			record.RequestID, record.Model = denial.Failure.RequestID, denial.Failure.Model
		}
	}
	for _, decision := range progress.Decisions {
		if decision.Outcome == "replaced" {
			record.Saved++
		}
	}
	m.progress.Stations = &progress
	if err := w.Store.SaveProgress(ctx, *m.job, m.input, m.progress, record); err != nil {
		return err
	}
	m.job.Progress, _ = json.Marshal(m.progress)
	return nil
}

// stationsGivenUp says why asking again cannot help, or nothing when it can
// (a quota, an outage) or when an operator has to act (settings,
// authentication). A recording is not left without its text and names because
// its station names could not be checked.
func stationsGivenUp(denial *audioanalysis.GatewayError) string {
	switch {
	case denial == nil:
		return ""
	case audioanalysis.ProviderAnswered(denial.Failure):
		return skippedUnusable
	case denial.Failure.Code == "provider_invalid_request" || denial.Failure.Code == "quota_request_too_large":
		return skippedRefused
	}
	return ""
}

// span replaces the bytes from:to of a text.
type span struct {
	from, to int
	after    string
}

// patchSpans finds the patches of one value, in order. One that does not fit
// the value, or overlaps another, is left out.
func patchSpans(value string, patches []Patch, left Left) []span {
	var spans []span
	for _, patch := range patches {
		at, found := 0, patch.Before != "" && patch.Occurrence > 0
		for n := 0; found && n < patch.Occurrence; n++ {
			if n > 0 {
				at += len(patch.Before)
			}
			next := strings.Index(value[at:], patch.Before)
			found = next >= 0
			at += max(next, 0)
		}
		if !found {
			left.add("station_patch_not_applicable", 1)
			continue
		}
		spans = append(spans, span{at, at + len(patch.Before), patch.After})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	kept := spans[:0]
	for _, s := range spans {
		if len(kept) > 0 && s.from < kept[len(kept)-1].to {
			left.add("station_patch_not_applicable", 1)
			continue
		}
		kept = append(kept, s)
	}
	return kept
}

func replaceSpans(value string, spans []span) string {
	var text strings.Builder
	at := 0
	for _, s := range spans {
		text.WriteString(value[at:s.from])
		text.WriteString(s.after)
		at = s.to
	}
	text.WriteString(value[at:])
	return text.String()
}

// changeSpans locates changes that applyChanges applied.
func changeSpans(base string, changes []Change) []span {
	spans := make([]span, 0, len(changes))
	at := 0
	for _, change := range changes {
		from := at + max(strings.Index(base[at:], change.Before), 0)
		at = from + len(change.Before)
		spans = append(spans, span{from, at, change.After})
	}
	return spans
}

// composeSpans turns two corrections made one after the other into one of the
// base: first replaces parts of the base, second parts of what first left. A
// station name the text model already changed is replaced as a whole, so the
// base still sees one change there.
func composeSpans(base string, first, second []span) []span {
	revised := replaceSpans(base, first)
	// region is a stretch of the revised text that differs from the base, and
	// the stretch of the base it stands for.
	type region struct{ from, to, baseFrom, baseTo int }
	regions := make([]region, 0, len(first)+len(second))
	shift := 0
	for _, s := range first {
		from := s.from + shift
		regions = append(regions, region{from, from + len(s.after), s.from, s.to})
		shift += len(s.after) - (s.to - s.from)
	}
	corrected := slices.Clone(regions)
	for _, s := range second {
		r := region{s.from, s.to, math.MaxInt, -1}
		// Ends outside a corrected stretch lie on unchanged text, which only
		// moved; the others are given by that stretch.
		shift, startInside, endInside := 0, false, false
		endShift := 0
		for _, c := range corrected {
			startInside = startInside || (c.from <= s.from && s.from < c.to)
			endInside = endInside || (c.from < s.to && s.to <= c.to)
			if c.to <= s.from {
				shift = c.baseTo - c.to
			}
			if c.to < s.to {
				endShift = c.baseTo - c.to
			}
		}
		if !startInside {
			r.baseFrom = s.from + shift
		}
		if !endInside {
			r.baseTo = s.to + endShift
		}
		regions = append(regions, r)
	}
	sort.SliceStable(regions, func(i, j int) bool { return regions[i].from < regions[j].from })
	var merged []region
	for _, r := range regions {
		if n := len(merged) - 1; n >= 0 && r.from < merged[n].to {
			merged[n].to = max(merged[n].to, r.to)
			merged[n].baseFrom, merged[n].baseTo = min(merged[n].baseFrom, r.baseFrom), max(merged[n].baseTo, r.baseTo)
			continue
		}
		merged = append(merged, r)
	}
	spans := make([]span, 0, len(merged))
	for _, r := range merged {
		var inside []span
		for _, s := range second {
			if s.from >= r.from && s.to <= r.to {
				inside = append(inside, span{s.from - r.from, s.to - r.from, s.after})
			}
		}
		spans = append(spans, span{r.baseFrom, r.baseTo, replaceSpans(revised[r.from:r.to], inside)})
	}
	return spans
}

// spanChanges writes spans of the base as changes that say, on their own,
// where they belong: each Before is found once in the base after the change
// before it. Rails lays them over the timed words by that rule. Text around a
// name is added until it is so.
func spanChanges(base string, spans []span, reason func(span) string) []Change {
	var changes []Change
	cursor := 0
	for i := 0; i < len(spans); i++ {
		s := spans[i]
		if base[s.from:s.to] == s.after {
			continue
		}
		note := reason(s)
		for {
			before := base[s.from:s.to]
			if strings.Index(base[cursor:], before) == s.from-cursor && !strings.Contains(base[s.to:], before) {
				break
			}
			limit := len(base)
			if i+1 < len(spans) {
				limit = spans[i+1].from
			}
			grown := false
			if s.from > cursor {
				_, size := utf8.DecodeLastRuneInString(base[cursor:s.from])
				s.from, s.after, grown = s.from-size, base[s.from-size:s.from]+s.after, true
			}
			if s.to < limit {
				_, size := utf8.DecodeRuneInString(base[s.to:limit])
				s.after, s.to, grown = s.after+base[s.to:s.to+size], s.to+size, true
			}
			if !grown && i+1 < len(spans) {
				i++
				s.to, s.after, grown = spans[i].to, s.after+spans[i].after, true
			}
			if !grown {
				break
			}
		}
		if base[s.from:s.to] == s.after {
			// Joined changes can cancel each other out.
			continue
		}
		changes = append(changes, Change{Before: base[s.from:s.to], After: s.after, Reason: note})
		cursor = s.to
	}
	return changes
}

// stationReason is the reason recorded with a change that names a station.
const stationReason = "駅名データベースの候補から、発音・経路・文脈をもとに選択"

// patched applies the decided patches to the text model's result. The
// result's texts, names and terms were all written from the same transcript,
// so each is patched on its own; nothing is generated again.
func (s *StationProgress) patched(input Input, result Result, left Left) Result {
	if s == nil || len(s.Patches) == 0 {
		return result
	}
	type target struct {
		item  int64
		field string
		index int
	}
	byTarget := map[target][]Patch{}
	for _, patch := range s.Patches {
		key := target{field: patch.Field, index: -1}
		if patch.ItemID != nil {
			key.item = *patch.ItemID
		}
		if patch.Index != nil {
			key.index = *patch.Index
		}
		byTarget[key] = append(byTarget[key], patch)
	}
	revise := func(value *string, item int64, field string, index int) *string {
		patches := byTarget[target{item, field, index}]
		if value == nil || len(patches) == 0 {
			return value
		}
		revised := replaceSpans(*value, patchSpans(*value, patches, left))
		return &revised
	}
	name := func(value *string, item int64, field string) *string {
		revised := revise(value, item, field, -1)
		if revised == value {
			return value
		}
		cleaned, _ := cleanName(revised)
		return cleaned
	}
	terms := func(values []string, item int64, field string) []string {
		var revised []string
		for i, value := range values {
			// Two spellings of one station become one term.
			if term := *revise(&value, item, field, i); !slices.Contains(revised, term) {
				revised = append(revised, term)
			}
		}
		return revised
	}
	result.Folder = name(result.Folder, 0, "folder_title")
	result.DocumentSummary = revise(result.DocumentSummary, 0, "document_summary", -1)
	items := make(map[int64]Item, len(input.Items))
	for _, item := range input.Items {
		items[item.ID] = item
	}
	edits := make([]Edit, len(result.Items))
	for i, edit := range result.Items {
		edit.Title = name(edit.Title, edit.ID, "title")
		edit.Summary = revise(edit.Summary, edit.ID, "summary", -1)
		edit.JoinedTitle = name(edit.JoinedTitle, edit.ID, "joined_title")
		edit.JoinedSummary = revise(edit.JoinedSummary, edit.ID, "joined_summary", -1)
		edit.Formatted = revise(edit.Formatted, edit.ID, "formatted", -1)
		edit.Entities, edit.Keywords = terms(edit.Entities, edit.ID, "entities"), terms(edit.Keywords, edit.ID, "keywords")
		if patches := byTarget[target{edit.ID, "text", -1}]; len(patches) > 0 {
			base := baseText(items[edit.ID])
			first := changeSpans(base, edit.Changes)
			second := patchSpans(replaceSpans(base, first), patches, left)
			spans := composeSpans(base, first, second)
			changes := spanChanges(base, spans, func(s span) string {
				for n, original := range first {
					if original == s {
						return edit.Changes[n].Reason
					}
				}
				return stationReason
			})
			edit.Changes, edit.Text = changes, nil
			if len(changes) > 0 {
				text := replaceSpans(base, spans)
				edit.Text = &text
			}
		}
		edits[i] = edit
	}
	result.Items = edits
	return result
}
