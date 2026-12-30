package collectionreview

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// seam is the shape of production job 408: the times that the provider gave the
// words of one utterance go on across the silence put between two ranges, so
// that its end lies in the next material, 68 seconds on in the source.
func seam(to, from *string) (*member, Document, DocumentResult) {
	items := func() []Item {
		return []Item{
			{ID: 26, Position: 26, StartMS: 820_000, EndMS: 822_778, Raw: "次は来日、来日", Words: []string{"次は", "来", "日、", "来", "日"}},
			{ID: 27, Position: 27, StartMS: 891_072, EndMS: 893_000, Raw: "です。お客様に。", Words: []string{"で", "す。", "お", "客", "様に。"}, BoundaryUncertain: true}}
	}
	m := &member{job: &Job{ID: 408, ProperNouns: true}, input: Input{Items: items()}, left: Left{}}
	return m, m.document(items(), false), DocumentResult{ID: 408, Items: []Edit{
		{ID: 26, Title: ptr("来日"), Summary: ptr("要約"), Changes: []Change{{Before: "来日です。", After: "来日でございます。"}}, Sentences: []string{"次は来日、来日でございます。"}},
		{ID: 27, Title: ptr("お願い"), Summary: ptr("要約"), ToPrevious: to, FromPrevious: from, Sentences: []string{"お客様に。"}}},
		Mentions: []StationMention{{ItemID: 26, Text: "来日"}}}
}

func raws(items []Item) []string { return []string{items[0].Raw, items[1].Raw} }

func TestWordsAreDividedAsTheModelAnswersBeforeTheRestIsRead(t *testing.T) {
	m, sent, returned := seam(ptr("です。"), ptr(""))
	if !sent.Items[1].BoundaryUncertain || sent.Items[0].Words != nil || sent.Items[1].Words != nil {
		t.Fatalf("sent %+v", sent.Items)
	}
	m.accept(sent, returned, "model")
	first, second := m.progress.Text.Items[0], m.progress.Text.Items[1]
	if want := []string{"次は来日、来日です。", "お客様に。"}; !reflect.DeepEqual(raws(m.input.Items), want) {
		t.Fatalf("transcripts %q", raws(m.input.Items))
	}
	// The correction and the sentences lie across the old boundary.
	if first.Text == nil || *first.Text != "次は来日、来日でございます。" || len(first.Sentences) != 1 || len(second.Sentences) != 1 ||
		second.MovedWords != 2 || second.ToPrevious != nil || len(m.progress.Text.Mentions) != 1 || len(m.left) != 0 {
		t.Fatalf("first %+v second %+v left %v", first, second, m.left)
	}
	m.progress.Stations = &StationProgress{Skipped: skippedDisabled}
	if err := Validate(m.input, m.result()); err != nil {
		t.Fatal(err)
	}
	// Read again after a wait: the same transcripts, without asking.
	saved, _ := json.Marshal(m.progress)
	again, _, _ := seam(nil, nil)
	if err := json.Unmarshal(saved, &again.progress); err != nil {
		t.Fatal(err)
	}
	again.moveSavedWords()
	if !reflect.DeepEqual(raws(again.input.Items), raws(m.input.Items)) {
		t.Fatalf("again %q", raws(again.input.Items))
	}
}

func TestAnUnusableDivisionIsLeftOutAlone(t *testing.T) {
	for name, c := range map[string]struct {
		to, from *string
		moved    int
		left     int
	}{
		"to the item before":     {ptr("です"), nil, 2, 0},
		"from the item before":   {nil, ptr("来日"), -2, 0},
		"none":                   {ptr(""), ptr(""), 0, 0},
		"no answer":              {nil, nil, 0, 0},
		"inside a word":          {ptr("です。お客様"), nil, 0, 1},
		"not the start":          {ptr("お客"), nil, 0, 1},
		"another text":           {ptr("でした。"), nil, 0, 1},
		"all of the item":        {ptr("です。お客様に。"), nil, 0, 1},
		"all of the item before": {nil, ptr("次は来日、来日"), 0, 1},
		"both ways":              {ptr("です。"), ptr("来日"), 0, 1},
	} {
		m, sent, returned := seam(c.to, c.from)
		m.accept(sent, returned, "model")
		edit := m.progress.Text.Items[1]
		if edit.MovedWords != c.moved || m.left["word_division_not_usable"] != c.left {
			t.Errorf("%s: moved %d left %v", name, edit.MovedWords, m.left)
		}
		if c.moved == 0 && !reflect.DeepEqual(raws(m.input.Items), []string{"次は来日、来日", "です。お客様に。"}) {
			t.Errorf("%s: transcripts %q", name, raws(m.input.Items))
		}
		// Whatever the answer, no word is lost, repeated or reordered, and the
		// names stay.
		if words := slices.Concat(m.input.Items[0].Words, m.input.Items[1].Words); !reflect.DeepEqual(words, []string{"次は", "来", "日、", "来", "日", "で", "す。", "お", "客", "様に。"}) {
			t.Errorf("%s: words %q", name, words)
		}
		if *edit.Title != "お願い" || *edit.Summary != "要約" || *m.progress.Text.Items[0].Title != "来日" {
			t.Errorf("%s: names %+v", name, edit)
		}
	}
}

func TestADivisionIsAskedOnlyWhereBothItemsAreAnswered(t *testing.T) {
	m, sent, returned := seam(ptr("です。"), nil)
	returned.Items = returned.Items[1:]
	m.accept(sent, returned, "model")
	if m.input.Items[1].Raw != "です。お客様に。" || m.progress.Text.Items[0].MovedWords != 0 {
		t.Fatalf("%+v", m.input.Items)
	}
	// Not asked: the item before is in another request.
	m, _, _ = seam(nil, nil)
	if alone := m.document([]Item{m.input.Items[1]}, true); alone.Items[0].BoundaryUncertain || alone.Items[0].Words != nil {
		t.Fatalf("sent %+v", alone.Items[0])
	}
	// An answer nobody asked for.
	m, sent, returned = seam(ptr("です。"), nil)
	sent.Items[1].BoundaryUncertain = false
	m.accept(sent, returned, "model")
	if m.progress.Text.Items[1].MovedWords != 0 {
		t.Fatal("moved")
	}
}

func TestTwoDivisionsOfOneItem(t *testing.T) {
	items := []Item{{ID: 1, Position: 1, Raw: "次は", Words: []string{"次は"}},
		{ID: 2, Position: 2, Raw: "鶴橋。右側です。次は", Words: []string{"鶴橋。", "右側です。", "次は"}, BoundaryUncertain: true},
		{ID: 3, Position: 3, Raw: "今里。", Words: []string{"今里。"}, BoundaryUncertain: true}}
	m := &member{job: &Job{ID: 1}, input: Input{Items: slices.Clone(items)}, left: Left{}}
	m.accept(m.document(items, false), DocumentResult{ID: 1, Items: []Edit{{ID: 1}, {ID: 2, ToPrevious: ptr("鶴橋。")}, {ID: 3, FromPrevious: ptr("次は")}}}, "model")
	if got := []string{m.input.Items[0].Raw, m.input.Items[1].Raw, m.input.Items[2].Raw}; !reflect.DeepEqual(got, []string{"次は鶴橋。", "右側です。", "次は今里。"}) {
		t.Fatalf("%q %v", got, m.left)
	}
}

func TestJoinWordsAsRailsDoes(t *testing.T) {
	for want, words := range map[string][]string{
		"This is a pen. 次は東京です": {"This", "is", "a", "pen.", " 次は", "東京", "です"},
		"3.5km、JR (East)":       {"3.", "5km、", "JR", "(East)"},
		"A, B":                  {"A,", "", "B"},
		"2番線に":                  {" 2", "番線に "},
	} {
		if got := joinWords(words); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
