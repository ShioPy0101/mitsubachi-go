package main

import (
	"math"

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
	for _, gain := range []float64{-30.5, 30.5, math.NaN()} {
		bad := manifest
		bad.GainDB = gain
		if _, _, err := validate(bad, meta); err == nil {
			t.Fatalf("accepted gain %v", gain)
		}
	}
	for _, channels := range [][2]string{{"source", "left"}, {"quad", "both"}, {"mono", "center"}} {
		bad := manifest
		bad.ChannelOutput, bad.ChannelUse = channels[0], channels[1]
		if _, _, err := validate(bad, meta); err == nil {
			t.Fatalf("accepted channels %v", channels)
		}
	}
	mono := manifest
	mono.ChannelOutput, mono.ChannelUse = "mono", "left"
	if _, _, err := validate(mono, meta); err != nil {
		t.Fatalf("rejected the left channel as mono: %v", err)
	}
	many := manifest
	many.SourceDurationMS, many.SelectedCount, many.Ranges = 10000, maxRanges, nil
	for i := int64(0); i < maxRanges; i++ {
		many.Ranges = append(many.Ranges, [2]int64{i * 2, i*2 + 1})
	}
	many.GainDB = 12.5
	if ranges, _, err := validate(many, meta); err != nil || len(ranges) != maxRanges {
		t.Fatalf("every material interval of a long recording: %d %v", len(ranges), err)
	}
	// 最大振幅が目標より大きい録音では小さくする（負の倍率）。
	many.GainDB = -0.97
	if _, _, err := validate(many, meta); err != nil {
		t.Fatalf("rejected a negative gain: %v", err)
	}
	many.Ranges = append(many.Ranges, [2]int64{9998, 9999})
	if _, _, err := validate(many, meta); err == nil {
		t.Fatal("accepted more ranges than Ruby allows")
	}
	for _, bad := range [][][2]int64{{{-1, 10}}, {{10, 5}}, {{0, 100}, {50, 200}}, {{0, 10001}}} {
		manifest.Ranges = bad
		if _, _, err := validate(manifest, meta); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
