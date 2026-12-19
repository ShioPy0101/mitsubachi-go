package main

import (
	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/rubyapi"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
	"testing"
	"time"
)

func TestValidateExportManifest(t *testing.T) {
	meta := audio.Metadata{Duration: 10 * time.Second}
	manifest := rubyapi.AudioExport{SourcePath: "/source.wav", SourceDurationMS: 10000, SelectedCount: 2, Ranges: [][2]int64{{0, 1000}, {9000, 10000}}}
	ranges, total, err := validate(manifest, meta)
	if err != nil || len(ranges) != 2 || total != 2*time.Second {
		t.Fatalf("unexpected result: %v %v %v", ranges, total, err)
	}
	for _, bad := range [][][2]int64{{{-1, 10}}, {{10, 5}}, {{0, 100}, {50, 200}}, {{0, 10001}}} {
		manifest.Ranges = bad
		if _, _, err := validate(manifest, meta); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
