package sticker

import (
	"bytes"
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// testVideo makes an MP4 whose sound comes from the lavfi source sound, or
// that has no audio track when sound is empty. It skips without ffmpeg.
func testVideo(t *testing.T, seconds, sound string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	path := filepath.Join(t.TempDir(), "video.mp4")
	args := []string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=64x64:rate=10"}
	if sound != "" {
		args = append(args, "-f", "lavfi", "-i", sound, "-c:a", "aac")
	}
	args = append(args, "-t", seconds, "-c:v", "mpeg4", path)
	if output, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("make video: %v: %s", err, output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAudioFromVideoNeedsSoundAboveTheThreshold(t *testing.T) {
	for name, test := range map[string]struct {
		sound string
		want  bool
	}{
		"no audio track":  {"", false},
		"digital silence": {"anullsrc=r=44100:cl=stereo", false},
		// A sine source is -21 dBFS on average before its volume filter.
		"quiet room hiss": {"sine=frequency=440,volume=-35dB", false},
		"quiet speech":    {"sine=frequency=440,volume=-15dB", true},
		"loud":            {"sine=frequency=440", true},
	} {
		t.Run(name, func(t *testing.T) {
			audio, err := AudioFromVideo(context.Background(), testVideo(t, "2", test.sound))
			if err != nil {
				t.Fatal(err)
			}
			if (audio != nil) != test.want {
				t.Fatalf("audio = %v, want sound: %v", audio != nil, test.want)
			}
			if audio != nil && (!bytes.HasPrefix(audio.Opus, []byte("OggS")) || !bytes.Contains(audio.Opus, []byte("OpusHead")) ||
				audio.Seconds != 2 || len(audio.Waveform) != waveformPoints) {
				t.Fatalf("audio = %d bytes, %d s, %d waveform points", len(audio.Opus), audio.Seconds, len(audio.Waveform))
			}
		})
	}
}

func TestAudioFromVideoIsAsLongAsTheSticker(t *testing.T) {
	audio, err := AudioFromVideo(context.Background(), testVideo(t, "9", "sine=frequency=440"))
	if err != nil || audio == nil || audio.Seconds != MaxVideoSeconds {
		t.Fatalf("audio = %+v, err = %v", audio, err)
	}
	// Sound past the part the sticker shows does not count.
	late, err := AudioFromVideo(context.Background(), testVideo(t, "9", "sine=frequency=440,volume=0:enable='lt(t,7)'"))
	if err != nil || late != nil {
		t.Fatalf("late sound = %v, err = %v", late != nil, err)
	}
}

func TestAudioFromVideoReportsUnreadableFiles(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if audio, err := AudioFromVideo(context.Background(), []byte("not a video")); err == nil || audio != nil {
		t.Fatalf("audio = %v, err = %v", audio, err)
	}
}

func TestLoudnessAndWaveform(t *testing.T) {
	half := make([]float64, 6400)
	for index := len(half) / 2; index < len(half); index++ {
		half[index] = 0.5
	}
	if got := loudness(half); math.Abs(got-(-9.03)) > 0.01 {
		t.Fatalf("loudness = %v", got)
	}
	points := waveform(half)
	if points[0] != 0 || points[31] != 0 || points[32] != 100 || points[63] != 100 {
		t.Fatalf("waveform = %v", points)
	}
	if got := loudness(nil); !math.IsInf(got, -1) {
		t.Fatalf("loudness of nothing = %v", got)
	}
	if len(waveform(nil)) != waveformPoints {
		t.Fatal("waveform of nothing is not 64 points")
	}
}
