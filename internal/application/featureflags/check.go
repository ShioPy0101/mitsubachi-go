package featureflags

import (
	"context"
	"errors"
	"fmt"
)

const (
	AIMaterialManagement = "ai_material_management"
	AudioMaterialUpload  = "audio_material_upload"
	AudioAutoSplit       = "audio_auto_split"
	AudioTranscription   = "audio_transcription"
	AudioSearch          = "audio_search"
	AudioBrowserVAD      = "audio_browser_vad"
)

var ErrDisabled = errors.New("required organization feature is disabled")

type Reader interface {
	Snapshot(ctx context.Context, organizationID int64) (map[string]bool, error)
}

// Require reads effective flags at the point of use. Missing keys or a failed
// lookup deny execution, including when a queued job is resumed.
func Require(ctx context.Context, reader Reader, organizationID int64, keys ...string) error {
	if organizationID <= 0 || len(keys) == 0 {
		return errors.New("organization and required feature keys must be specified")
	}
	flags, err := reader.Snapshot(ctx, organizationID)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if !flags[key] {
			return fmt.Errorf("%w: %s", ErrDisabled, key)
		}
	}
	return nil
}
