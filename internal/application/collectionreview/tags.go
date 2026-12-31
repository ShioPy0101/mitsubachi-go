package collectionreview

import (
	"context"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// Tag is a tag the organization already has. Aliases are earlier names of a
// renamed tag, by which the Gateway recognizes it.
type Tag struct {
	ID      int64    `json:"id"`
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

// Tagging asks the Gateway to select tags in the request that decides the
// station names, or in one of their own when no name needs a decision. The worker knows nothing of what the tags mean.
type Tagging struct {
	Tags []Tag `json:"tags"`
	// Items are the materials without station names. They stay apart from the
	// question's own items, so that the station decision is asked as before.
	Items []TagItem `json:"items"`
}

// TagItem is a material as the text model left it.
type TagItem struct {
	ID    int64   `json:"id"`
	Title *string `json:"title"`
	Text  string  `json:"text"`
	// Summary and Keywords only help the Gateway to tell which tags and folders something points to.
	Summary  *string  `json:"summary,omitempty"`
	Keywords []string `json:"keywords,omitempty"`
}

// SelectedTag is a tag selected for one material. ID is nil for a tag the
// organization does not have yet.
type SelectedTag struct {
	ItemID int64  `json:"item_id"`
	ID     *int64 `json:"tag_id"`
	Name   string `json:"name"`
}

// offersTags reports that a recording without station names still has
// something to select: the tags of the organization. New candidates come only
// from station names.
func (m *member) offersTags() bool { return m.input.Tags != nil && len(*m.input.Tags) > 0 }

// tagsAlone reports that a failed request was only about tags, so the
// recording is finished without them: its text and names are complete. The
// Gateway does the same for a recording whose names need no decision. Here it
// matters when the Gateway itself cannot answer. A quota wait is still waited
// for, and a review that was interrupted is taken up again.
//
// Folders are not left out like this: the member chose to have the files placed.
func (m *member) tagsAlone(ctx context.Context, err error) bool {
	_, wait := audioanalysis.QuotaWait(err, time.Now())
	return len(m.progress.Text.Mentions) == 0 && !m.offersFolders() && !wait && ctx.Err() == nil
}

// tagging returns what the Gateway needs to select tags, or nil where Rails
// sent no tags because the organization's policy leaves them out.
func (m *member) tagging(mentioned map[int64]bool) *Tagging {
	if m.input.Tags == nil {
		return nil
	}
	return &Tagging{Tags: *m.input.Tags, Items: m.unmentioned(mentioned)}
}

// unmentioned are the materials without station names, which the question's own items lack.
func (m *member) unmentioned(mentioned map[int64]bool) []TagItem {
	items := []TagItem{}
	edits := editsByID(m.progress.Text.Items)
	for _, item := range m.input.Items {
		if !mentioned[item.ID] {
			edit := edits[item.ID]
			items = append(items, TagItem{ID: item.ID, Title: edit.Title, Text: correctedText(item, edit), Summary: edit.Summary, Keywords: edit.Keywords})
		}
	}
	return items
}

// selectedTags are the tags of the plan: those the Gateway selected among what
// it was sent. An id that was not sent, or an unknown material, is left out.
// Nil means that no selection was made, which is not the same as none selected.
func (m *member) selectedTags() *[]SelectedTag {
	if m.input.Tags == nil || m.progress.Stations == nil || m.progress.Stations.Tags == nil {
		return nil
	}
	sent := make(map[int64]bool, len(*m.input.Tags))
	for _, tag := range *m.input.Tags {
		sent[tag.ID] = true
	}
	items := make(map[int64]bool, len(m.input.Items))
	for _, item := range m.input.Items {
		items[item.ID] = true
	}
	selected := []SelectedTag{}
	for _, tag := range *m.progress.Stations.Tags {
		if !items[tag.ItemID] || (tag.ID != nil && !sent[*tag.ID]) || (tag.ID == nil && tag.Name == "") {
			m.left.add("tag_not_offered", 1)
			continue
		}
		selected = append(selected, tag)
	}
	return &selected
}
