package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

var ErrApplyRejected = errors.New("collection application rejected")

type Item struct {
	ID               int64    `json:"id"`
	Position         int      `json:"position"`
	StartMS          int64    `json:"start_ms"`
	EndMS            int64    `json:"end_ms"`
	Filename         string   `json:"filename"`
	Raw              string   `json:"raw"`
	Corrected        *string  `json:"corrected"`
	Formatted        *string  `json:"formatted"`
	ProposedFilename *string  `json:"proposed_filename"`
	Entities         []string `json:"entities"`
}

type Destination struct {
	ID   int64  `json:"id"`
	Path string `json:"path"`
}

type Input struct {
	Destinations []Destination `json:"destinations,omitempty"`
	Snapshot     string        `json:"snapshot,omitempty"`
	Source       string        `json:"source_filename"`
	Folder       string        `json:"folder_name"`
	Items        []Item        `json:"items"`
}

type Change struct {
	Before string `json:"before"`
	After  string `json:"after"`
	Reason string `json:"reason"`
}

type Edit struct {
	ID      int64    `json:"id"`
	Text    *string  `json:"text"`
	Title   *string  `json:"title"`
	Changes []Change `json:"changes"`
}

type Result struct {
	DestinationID *int64        `json:"destination_id,omitempty"`
	Folder        *string       `json:"folder_title"`
	Items         []Edit        `json:"items"`
	Context       *GroupContext `json:"context,omitempty"`
}

type GroupContext struct {
	Theme        *string        `json:"theme"`
	Observations []ContextPoint `json:"observations"`
	Hypotheses   []ContextPoint `json:"hypotheses"`
}

type ContextPoint struct {
	Description string  `json:"description"`
	ItemIDs     []int64 `json:"item_ids"`
}

type Job struct {
	ID    int64
	Token string
	Input json.RawMessage
	Plan  json.RawMessage
}

type Store interface {
	Claim(context.Context) (*Job, error)
	Checkpoint(context.Context, Job, Input, Result) error
	Finish(context.Context, Job, string) error
}

type Files interface {
	CollectionInput(context.Context, Job) (Input, error)
	ApplyCollection(context.Context, Job) error
}

type Provider interface {
	ReviewCollection(context.Context, Input) (Result, error)
}

type Worker struct {
	Store Store
	Files Files
	AI    Provider
}

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	job, err := w.Store.Claim(ctx)
	if err != nil || job == nil {
		return false, err
	}
	fail := func(code string, cause error) (bool, error) {
		return true, errors.Join(cause, w.Store.Finish(ctx, *job, code))
	}
	var input Input
	var result Result
	if len(job.Plan) > 0 {
		if err := errors.Join(json.Unmarshal(job.Input, &input), json.Unmarshal(job.Plan, &result)); err != nil {
			return fail("review_invalid", err)
		}
		if err := Validate(input, result); err != nil {
			return fail("review_invalid", err)
		}
	} else {
		input, err = w.Files.CollectionInput(ctx, *job)
		if err != nil {
			return fail("review_source_unavailable", err)
		}
		result, err = w.AI.ReviewCollection(ctx, input)
		if err != nil {
			return fail("review_provider_failed", err)
		}
		if err := Validate(input, result); err != nil {
			return fail("review_invalid", err)
		}
		if err := w.Store.Checkpoint(ctx, *job, input, result); err != nil {
			return true, err
		}
	}
	if err := w.Files.ApplyCollection(ctx, *job); err != nil {
		if errors.Is(err, ErrApplyRejected) {
			return fail("review_apply_rejected", err)
		}
		return fail("review_apply_failed", err)
	}
	return true, w.Store.Finish(ctx, *job, "")
}

func Validate(input Input, result Result) error {
	if len(input.Items) == 0 || len(input.Items) != len(result.Items) || !validName(result.Folder) {
		return errors.New("invalid collection result")
	}
	if result.DestinationID != nil {
		allowed := false
		for _, destination := range input.Destinations {
			if destination.ID == *result.DestinationID {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("collection references an unlisted destination")
		}
	}
	expected := make(map[int64]string, len(input.Items))
	for _, item := range input.Items {
		provenance := item.Raw
		if item.Corrected != nil {
			provenance += "\n" + *item.Corrected
		}
		if item.Formatted != nil {
			provenance += "\n" + *item.Formatted
		}
		expected[item.ID] = provenance
	}
	if result.Context != nil {
		for _, points := range [][]ContextPoint{result.Context.Observations, result.Context.Hypotheses} {
			if len(points) > 20 {
				return errors.New("too many context points")
			}
			for _, point := range points {
				if strings.TrimSpace(point.Description) == "" || len(point.ItemIDs) == 0 {
					return errors.New("context point has no evidence")
				}
				for _, id := range point.ItemIDs {
					if _, ok := expected[id]; !ok {
						return errors.New("context references an unrelated item")
					}
				}
			}
		}
	}
	for _, edit := range result.Items {
		provenance, exists := expected[edit.ID]
		if !exists || !validName(edit.Title) || len(edit.Changes) > 50 ||
			(edit.Text != nil && (strings.TrimSpace(*edit.Text) == "" || utf8.RuneCountInString(*edit.Text) > 18_000 || strings.TrimSpace(provenance) == "")) {
			return errors.New("invalid collection edit")
		}
		for _, change := range edit.Changes {
			if change.Before == "" || change.After == "" || change.After == change.Before ||
				strings.TrimSpace(change.Reason) == "" || !strings.Contains(provenance, change.Before) ||
				edit.Text == nil || !strings.Contains(*edit.Text, change.After) ||
				utf8.RuneCountInString(change.Reason) > 300 {
				return errors.New("invalid collection correction")
			}
		}
		delete(expected, edit.ID)
	}
	return nil
}

func validName(name *string) bool {
	if name == nil {
		return true
	}
	return *name == strings.TrimSpace(*name) && *name != "." && *name != ".." &&
		len(*name) > 0 && len(*name) <= 180 &&
		strings.IndexFunc(*name, func(value rune) bool {
			return unicode.IsControl(value) || unicode.Is(unicode.Cf, value) || strings.ContainsRune(`<>:"/\|?*`, value)
		}) < 0
}
