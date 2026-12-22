package audioanalysis

import (
	"reflect"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func TestRequestSourceRangesAcrossJoin(t *testing.T) {
	pieces := []audio.Interval{{Start: 10 * time.Second, End: 11 * time.Second}, {Start: 40 * time.Second, End: 41 * time.Second}}
	got := requestSourceRanges(pieces, 0, 500, 1500)
	want := [][2]int64{{10500, 11000}, {40000, 40500}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
