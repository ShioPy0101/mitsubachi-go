package audiosplit

import (
	"context"
	"errors"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/featureflags"
)

func TestSplitStopsBeforeUsingMediaWhenFlagsDenyIt(t *testing.T) {
	unavailable := errors.New("Ruby unavailable")
	for _, tt := range []struct {
		name  string
		flags testFlags
		want  error
	}{
		{"missing parent feature", testFlags{values: map[string]bool{featureflags.AudioAutoSplit: true}}, featureflags.ErrDisabled},
		{"auto split disabled", testFlags{values: map[string]bool{featureflags.AIMaterialManagement: true}}, featureflags.ErrDisabled},
		{"flag service unavailable", testFlags{err: unavailable}, unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// No Media adapter is configured: a denied operation must never invoke it.
			splitter := Splitter{Flags: tt.flags}
			if _, err := splitter.Split(t.Context(), 17, "source", "staging", Settings{}, nil); !errors.Is(err, tt.want) {
				t.Fatalf("Split error = %v; want %v", err, tt.want)
			}
		})
	}
}

type testFlags struct {
	values map[string]bool
	err    error
}

func (f testFlags) Snapshot(context.Context, int64) (map[string]bool, error) {
	return f.values, f.err
}
