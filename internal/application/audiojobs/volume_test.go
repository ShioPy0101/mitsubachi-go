package audiojobs

import (
	"context"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// gainMedia records the gain each stage read the source with.
type gainMedia struct {
	speechMedia
	detected, encoded *[]float64
}

func (m gainMedia) DetectSilence(ctx context.Context, source string, duration time.Duration, noise float64, minimum time.Duration, gain float64) ([]audio.Interval, error) {
	*m.detected = append(*m.detected, gain)
	return m.speechMedia.DetectSilence(ctx, source, duration, noise, minimum, gain)
}

func (m gainMedia) EncodeMP3(ctx context.Context, source, destination string, interval audio.Interval, bitrate int, gain float64) error {
	*m.encoded = append(*m.encoded, gain)
	return m.speechMedia.EncodeMP3(ctx, source, destination, interval, bitrate, gain)
}

type countedLoudness struct {
	loudness audio.Loudness
	calls    *int
}

func (r countedLoudness) MeasureLoudness(context.Context, string) (audio.Loudness, error) {
	*r.calls++
	return r.loudness, nil
}

func normalizingWorker(t *testing.T, queue *recordingQueue, detected, encoded *[]float64, calls *int) Worker {
	worker := newWorker(t, queue, 60)
	worker.Splitter = audiosplit.Splitter{Media: gainMedia{speechMedia{count: 60}, detected, encoded},
		Loudness: countedLoudness{audio.Loudness{Measured: true, IntegratedLUFS: -32.04, PeakDBFS: -15, FloorDBFS: -70.04}, calls}}
	return worker
}

func TestTheWholeRecordingIsMeasuredOnceAndEveryStageUsesItsGain(t *testing.T) {
	queue := &recordingQueue{}
	var detected, encoded []float64
	var calls int
	worker := normalizingWorker(t, queue, &detected, &encoded, &calls)
	split := options()
	split.NormalizeVolume = true
	if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: split, Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(detected) != 1 || detected[0] != 12 || len(encoded) != 60 {
		t.Fatalf("measured %d times, detected with %v, encoded %d", calls, detected, len(encoded))
	}
	for _, gain := range encoded {
		if gain != 12 {
			t.Fatalf("a material was encoded with %v dB", gain)
		}
	}
	// Every part carries the gain, so Ruby keeps it even if the split stops.
	if len(queue.gains) != 2 || queue.gains[0] == nil || *queue.gains[0] != 12 || queue.gains[1] == nil || *queue.gains[1] != 12 {
		t.Fatalf("gains sent %v", queue.gains)
	}
	volume := queue.metrics.Volume
	if volume == nil || volume.GainDB != 12 || !volume.Measured || *volume.IntegratedLUFS != -32 || *volume.PeakDBFS != -15 || *volume.FloorDBFS != -70 {
		t.Fatalf("volume metrics %+v", volume)
	}
}

func TestAGivenGainIsUsedWithoutMeasuring(t *testing.T) {
	queue := &recordingQueue{}
	var detected, encoded []float64
	var calls int
	worker := normalizingWorker(t, queue, &detected, &encoded, &calls)
	split := options()
	split.NormalizeVolume = true
	given := -4.5
	split.VolumeGainDB = &given
	// A split that goes on after 30 published segments.
	job := Job{SourcePath: "/source.mp3", SplitOptions: split, Published: &Published{Segments: 30, UntilMS: 88_000}}
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || detected[0] != -4.5 || len(encoded) != 30 || encoded[0] != -4.5 {
		t.Fatalf("measured %d times, detected with %v, encoded with %v", calls, detected, encoded)
	}
	if volume := queue.metrics.Volume; volume == nil || volume.GainDB != -4.5 || volume.Measured || volume.IntegratedLUFS != nil {
		t.Fatalf("volume metrics %+v", volume)
	}
}

func TestWithoutNormalizationNothingIsMeasuredOrChanged(t *testing.T) {
	queue := &recordingQueue{}
	var detected, encoded []float64
	var calls int
	worker := normalizingWorker(t, queue, &detected, &encoded, &calls)
	if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: options(), Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || detected[0] != 0 || encoded[0] != 0 || queue.gains[0] != nil || queue.metrics.Volume != nil {
		t.Fatalf("measured %d, detected with %v, encoded with %v, sent %v, metrics %+v", calls, detected, encoded[0], queue.gains, queue.metrics.Volume)
	}
}

func TestAnInvalidGivenGainFailsTheSplit(t *testing.T) {
	queue := &recordingQueue{}
	var detected, encoded []float64
	var calls int
	worker := normalizingWorker(t, queue, &detected, &encoded, &calls)
	split := options()
	split.NormalizeVolume = true
	wrong := 35.0
	split.VolumeGainDB = &wrong
	if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: split, Published: &Published{}}); err == nil || len(detected) != 0 {
		t.Fatalf("a gain of 35 dB was used: %v %v", err, detected)
	}
}
