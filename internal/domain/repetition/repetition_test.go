package repetition

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The announcements are made up; the timing follows what the provider did.
var (
	boarding = strings.Fields("Please stand behind the yellow line while the green train arrives at platform nine today.")
	doors    = strings.Fields("Mind the closing doors, and keep every bag with you.")
	before   = strings.Fields("Good morning. The museum service calls at Harbour Street, Mill Lane and Old Quay.")
	after    = strings.Fields("Tickets are sold on the lower deck until noon.")
)

// tape builds a transcript word by word on one timeline.
type tape struct {
	words []Word
	now   int64
}

func (t *tape) say(ms int64, words ...string) *tape {
	for _, word := range words {
		start, end := t.now, t.now+ms
		t.words = append(t.words, Word{Text: word, StartMS: &start, EndMS: &end})
		t.now = end
	}
	return t
}

func (t *tape) repeat(times int, ms int64, words []string) *tape {
	for range times {
		t.say(ms, words...)
	}
	return t
}

func (t *tape) untimed(times int, words []string) *tape {
	for range times {
		for _, word := range words {
			t.words = append(t.words, Word{Text: word})
		}
	}
	return t
}

func (t *tape) find() []Section { return Find(t.words, Audio{LengthMS: max(t.now, 60_000), Rate: 1}) }

// left is the text once the sections are taken out.
func (t *tape) left() []string {
	var left []string
	next := 0
	for _, section := range t.find() {
		for _, word := range t.words[next:section.First] {
			left = append(left, word.Text)
		}
		next = section.Last + 1
	}
	for _, word := range t.words[next:] {
		left = append(left, word.Text)
	}
	return left
}

func text(parts ...[]string) []string { return slices.Concat(parts...) }

func TestFindTakesOutARunawayRepetitionAndKeepsWhatIsAroundIt(t *testing.T) {
	recording := (&tape{}).say(300, before...).repeat(1020, 1, boarding).say(280, after...)
	found := recording.find()
	if len(found) != 1 {
		t.Fatalf("sections: %+v", found)
	}
	section := found[0]
	if section.First != len(before) || section.Last != len(before)+1020*len(boarding)-1 || section.Repeats != 1020 ||
		!reflect.DeepEqual(section.Pattern, boarding) || section.Words != 1020*len(boarding) || section.Short != section.Words ||
		!slices.Contains(section.Reasons, ReasonShort) || !slices.Contains(section.Reasons, ReasonDense) {
		t.Fatalf("section: %+v", section)
	}
	if !reflect.DeepEqual(recording.left(), text(before, after)) {
		t.Fatalf("left: %q", recording.left())
	}
}

// As the provider really answered: one real announcement, one spread over
// minutes, a thousand of 1 ms words (one of them slower, but still far too
// fast), and a last one spread over minutes and cut off.
func TestFindTakesOutTheStretchedEndsOfARunawayRepetition(t *testing.T) {
	recording := (&tape{}).say(300, before...).repeat(1, 250, boarding).
		repeat(1, 5_000, boarding).repeat(700, 1, boarding).repeat(1, 40, boarding).repeat(300, 1, boarding).
		repeat(1, 40, boarding).say(12_000, boarding[:9]...).say(280, after...)
	if left := recording.left(); !reflect.DeepEqual(left, text(before, boarding, after)) {
		t.Fatalf("left: %q", left)
	}
	if found := recording.find(); len(found) != 1 || found[0].Repeats != 1004 {
		t.Fatalf("sections: %+v", found)
	}
}

func TestFindKeepsAnnouncementsRepeatedAtTheSpeedOfSpeech(t *testing.T) {
	for name, recording := range map[string]*tape{
		"many times": (&tape{}).repeat(200, 260, boarding),
		// 400 words a minute.
		"fast speech": (&tape{}).repeat(20, 150, boarding),
		"single word": (&tape{}).repeat(100, 200, []string{"beep"}),
		"held words":  (&tape{}).repeat(10, 2_500, []string{"hooold", "on"}),
		// The provider gives a few real words in a row a few milliseconds.
		"few short words":  (&tape{}).say(300, before...).say(6, "no", "no", "no").say(280, after...),
		"some short words": (&tape{}).repeat(5, 260, boarding[:7]).repeat(1, 5, boarding[:3]),
		"japanese characters": (&tape{}).repeat(12, 120,
			strings.Split("ま も な く 三 番 線 に 電 車 が 参 り ま す 。", " ")),
	} {
		if found := recording.find(); len(found) != 0 {
			t.Errorf("%s: %+v", name, found)
		}
	}
}

func TestFindKeepsEveryNormalOccurrence(t *testing.T) {
	for name, c := range map[string]struct {
		recording *tape
		kept      int
	}{
		"only the first":     {(&tape{}).repeat(1, 260, boarding).repeat(50, 1, boarding), 1},
		"several":            {(&tape{}).repeat(4, 260, boarding).repeat(50, 1, boarding), 4},
		"first and last":     {(&tape{}).repeat(2, 260, boarding).repeat(50, 1, boarding).repeat(3, 260, boarding), 5},
		"between":            {(&tape{}).repeat(50, 1, boarding).repeat(1, 260, boarding).repeat(50, 1, boarding), 1},
		"none":               {(&tape{}).repeat(50, 1, boarding), 0},
		"none, three times":  {(&tape{}).repeat(3, 1, boarding), 0},
		"twice is no series": {(&tape{}).repeat(2, 1, boarding), 2},
	} {
		var want []string
		for range c.kept {
			want = append(want, boarding...)
		}
		if left := c.recording.left(); !reflect.DeepEqual(left, want) {
			t.Errorf("%s: %q", name, left)
		}
	}
}

// The repetition is entered in the middle of what is said before it: its
// limits come from the times, not from where the words begin to repeat.
func TestFindIsNotMisledByWordsTheRepetitionSharesWithItsSurroundings(t *testing.T) {
	recording := (&tape{}).say(300, "It").say(300, boarding[10:]...).repeat(40, 1, boarding).
		say(300, boarding[:4]...).say(300, "blue", "gate.")
	want := text([]string{"It"}, boarding[10:], boarding[:4], []string{"blue", "gate."})
	if left := recording.left(); !reflect.DeepEqual(left, want) {
		t.Fatalf("left: %q", left)
	}
}

func TestFindHandlesASingleWord(t *testing.T) {
	recording := (&tape{}).say(300, before...).repeat(5_000, 1, []string{"yes."}).say(280, after...)
	found := recording.find()
	if len(found) != 1 || !reflect.DeepEqual(found[0].Pattern, []string{"yes."}) || found[0].Repeats != 5_000 ||
		!reflect.DeepEqual(recording.left(), text(before, after)) {
		t.Fatalf("sections: %+v", found)
	}
}

func TestFindHandlesSeveralRepetitions(t *testing.T) {
	apart := (&tape{}).say(300, before...).repeat(80, 1, boarding).say(280, after...).repeat(60, 1, doors).say(300, before...)
	if found := apart.find(); len(found) != 2 || found[0].Repeats != 80 || found[1].Repeats != 60 ||
		!reflect.DeepEqual(apart.left(), text(before, after, before)) {
		t.Fatalf("apart: %+v", found)
	}
	adjacent := (&tape{}).say(300, before...).repeat(80, 1, boarding).repeat(60, 1, doors).say(300, after...)
	if left := adjacent.left(); !reflect.DeepEqual(left, text(before, after)) {
		t.Fatalf("adjacent: %q", left)
	}
}

func TestFindTakesOutARepetitionThatIsCutOff(t *testing.T) {
	recording := (&tape{}).say(300, before...).repeat(90, 1, boarding).say(1, boarding[:5]...)
	if left := recording.left(); !reflect.DeepEqual(left, before) {
		t.Fatalf("left: %q", left)
	}
}

func TestFindIgnoresPunctuationCaseAndWidthButReportsTheWordsAsGiven(t *testing.T) {
	recording := &tape{}
	forms := [][]string{{"Ｎｅｘｔ", "stop,", "Harbour", "."}, {"next", "stop", "HARBOUR"}, {"Next", "—", "stop", "harbour!"}}
	for i := range 60 {
		recording.say(1, forms[i%len(forms)]...)
	}
	found := recording.find()
	if len(found) != 1 || found[0].Repeats != 60 || !reflect.DeepEqual(found[0].Pattern, []string{"Ｎｅｘｔ", "stop,", "Harbour"}) {
		t.Fatalf("sections: %+v", found)
	}
}

func TestFindWithMissingTimes(t *testing.T) {
	// A third of the words lost their times: the others still tell.
	some := (&tape{}).say(300, before...).repeat(60, 1, boarding).say(280, after...)
	for i := len(before); i < len(before)+60*len(boarding); i += 3 {
		some.words[i].StartMS, some.words[i].EndMS = nil, nil
	}
	if left := some.left(); len(left) > len(before)+len(after)+1 {
		t.Fatalf("some: %q", left)
	}
	// It went on without times.
	tail := (&tape{}).say(300, before...).repeat(60, 1, boarding).untimed(40, boarding).say(280, after...)
	if left := tail.left(); !reflect.DeepEqual(left, text(before, after)) {
		t.Fatalf("tail: %q", left)
	}
	// Without any times only what cannot fit the audio is abnormal.
	tooMany := (&tape{}).say(300, before...).untimed(500, boarding).say(280, after...)
	if found := tooMany.find(); len(found) != 1 || !reflect.DeepEqual(found[0].Reasons, []string{ReasonExceedsAudio}) {
		t.Fatalf("too many: %+v", found)
	}
	fits := (&tape{}).say(300, before...).untimed(4, boarding)
	fits.now += 60_000
	fits.say(280, after...)
	if found := fits.find(); len(found) != 0 {
		t.Fatalf("fits: %+v", found)
	}
}

// The end of the word before says little: it may lie anywhere up to the next
// one. A repetition must not be taken out because of it.
func TestFindDoesNotTrustTheEndOfTheWordBeforeUntimedWords(t *testing.T) {
	recording := (&tape{}).say(300, before...).untimed(4, boarding)
	recording.now += 60_000
	end := recording.now - 100
	recording.words[len(before)-1].EndMS = &end
	recording.say(280, after...)
	if found := recording.find(); len(found) != 0 {
		t.Fatalf("sections: %+v", found)
	}
}

func TestFindNamesTheWordsBesideASectionWhoseTimesCollapsedToo(t *testing.T) {
	recording := (&tape{}).say(300, before...).repeat(60, 1, boarding).say(0, after[:4]...).say(280, after[4:]...)
	found := recording.find()
	if len(found) != 1 || found[0].DoubtfulBefore != 0 || found[0].DoubtfulAfter != 4 ||
		!reflect.DeepEqual(recording.left(), text(before, after)) {
		t.Fatalf("sections: %+v", found)
	}
}

func TestFindMeasuresSpeechOnTheOriginalAudio(t *testing.T) {
	// 60 ms a word is too fast as recorded, and was twice as long before the
	// audio was sent at double speed.
	words := (&tape{}).repeat(30, 60, []string{"one", "two", "six"}).words
	if found := Find(words, Audio{LengthMS: 60_000, Rate: 1}); len(found) != 1 {
		t.Fatalf("recorded speed: %+v", found)
	}
	if found := Find(words, Audio{LengthMS: 60_000, Rate: 2}); len(found) != 0 {
		t.Fatalf("double speed: %+v", found)
	}
}

// runs must agree with comparing every word at every distance.
func TestRunsFindsEveryRepetition(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 400 {
		var texts []string
		for len(texts) < 120 {
			pattern := make([]string, 1+random.IntN(9))
			for i := range pattern {
				pattern[i] = string(rune('a' + random.IntN(3)))
			}
			for range 1 + random.IntN(6) {
				texts = append(texts, pattern...)
			}
		}
		found := runs(texts)
		for period := 1; period <= MaximumPattern; period++ {
			for i := 0; i+period < len(texts); i++ {
				end := i + period
				for end < len(texts) && texts[end] == texts[end-period] {
					end++
				}
				if end-i < MinimumRepeats*period {
					continue
				}
				if !slices.ContainsFunc(found, func(r run) bool { return r.start <= i && r.end >= end && period%r.period == 0 }) {
					t.Fatalf("missing %d..%d period %d in %v: %+v", i, end, period, texts, found)
				}
			}
		}
	}
}

func TestFindStaysFastOnLongTranscripts(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	vocabulary := strings.Fields("a b c d e f g h")
	mixed, flat, one := &tape{}, &tape{}, &tape{}
	for len(mixed.words) < 100_000 {
		mixed.repeat(1+random.IntN(5), int64(random.IntN(300)), vocabulary[:1+random.IntN(8)])
	}
	for len(flat.words) < 100_000 {
		// Exactly at the share of abnormal words that decides.
		flat.say(1, "a", "a", "a", "a").say(200, "a")
	}
	one.repeat(100_000, 1, []string{"a"})
	for name, recording := range map[string]*tape{"mixed": mixed, "flat": flat, "one": one} {
		started := time.Now()
		recording.find()
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Errorf("%s took %v", name, elapsed)
		} else {
			t.Logf("%s took %v for %d words", name, elapsed, len(recording.words))
		}
	}
}
