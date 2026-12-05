package yt

import (
	"encoding/json"
	"testing"

	"douyin/internal/media"
)

func TestWatchLoudnessFromAudioConfig(t *testing.T) {
	for _, tc := range []struct {
		name, audioConfig string
		want              media.LoudnessMeta
	}{
		// As a watch page has it: loudnessDb is relative to -14 LUFS, perceptualLoudnessDb absolute.
		{"both", `{"loudnessDb":0.98999977,"perceptualLoudnessDb":-13.01,"loudnessTargetLkfs":-14}`, media.LoudnessMeta{Valid: true, LUFS: -14 + 0.98999977}},
		{"louder than the target", `{"loudnessDb":3.5}`, media.LoudnessMeta{Valid: true, LUFS: -10.5}},
		{"quieter than the target", `{"loudnessDb":-4}`, media.LoudnessMeta{Valid: true, LUFS: -18}},
		{"perceptualLoudnessDb only", `{"perceptualLoudnessDb":-13.01}`, media.LoudnessMeta{Valid: true, LUFS: -13.01}},
		{"absent", `{"enablePerFormatLoudness":true}`, media.LoudnessMeta{}},
		{"no audioConfig", `null`, media.LoudnessMeta{}},
	} {
		var player map[string]any
		if err := json.Unmarshal([]byte(`{"playabilityStatus":{"status":"OK"},"playerConfig":{"audioConfig":`+tc.audioConfig+`}}`), &player); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		sess := &WatchSession{VideoID: "dQw4w9WgXcQ"}
		populateWatchFromPlayer(sess, player)
		if sess.Loudness != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, sess.Loudness, tc.want)
		}
	}
}
