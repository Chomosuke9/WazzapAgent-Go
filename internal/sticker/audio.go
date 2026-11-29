package sticker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	// MinSoundDB is how loud, on average, the part of a video that becomes
	// the sticker must be to count as having sound. It is in dBFS: 0 is the
	// loudest a file can hold, and digital silence is minus infinity. Speech
	// and music average about -35 to -10, while the hiss of a phone recording
	// a quiet room stays around -50 or below.
	MinSoundDB = -45.0

	audioRate      = 48000
	waveformPoints = 64
)

// Audio is the sound of an audio sticker.
type Audio struct {
	// Opus is the sound as Ogg Opus.
	Opus    []byte
	Seconds uint32
	// Waveform is 64 levels from 0 to 100, as WhatsApp draws them.
	Waveform []byte
}

// AudioFromVideo returns the sound of the part of a video FromVideo uses. It
// is nil when the video has no sound, or none louder than MinSoundDB. It
// returns ErrFFmpegMissing when ffmpeg is not on PATH.
func AudioFromVideo(ctx context.Context, data []byte) (*Audio, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, ErrFFmpegMissing
	}
	input, err := videoFile(data)
	if err != nil {
		return nil, err
	}
	defer os.Remove(input)

	rate := strconv.Itoa(audioRate)
	seconds := strconv.Itoa(MaxVideoSeconds)
	// first_pts=0 keeps sound that starts late in step with the picture.
	pcm, stderr, err := runFFmpeg(ctx, ffmpeg, nil, "-t", seconds, "-i", input, "-vn", "-map", "0:a:0",
		"-af", "aresample="+rate+":async=1:first_pts=0", "-ac", "1", "-t", seconds, "-f", "s16le", "pipe:1")
	if err != nil {
		if strings.Contains(stderr, "matches no streams") {
			return nil, nil // the video has no audio track
		}
		return nil, err
	}
	samples := pcmSamples(pcm)
	if loudness(samples) <= MinSoundDB {
		return nil, nil
	}
	opus, _, err := runFFmpeg(ctx, ffmpeg, pcm, "-f", "s16le", "-ar", rate, "-ac", "1", "-i", "pipe:0",
		"-c:a", "libopus", "-b:a", "64k", "-f", "ogg", "pipe:1")
	if err != nil {
		return nil, err
	}
	if len(opus) == 0 {
		return nil, errors.New("ffmpeg produced no sound")
	}
	length := (len(samples) + audioRate/2) / audioRate
	return &Audio{Opus: opus, Seconds: uint32(max(1, length)), Waveform: waveform(samples)}, nil
}

func runFFmpeg(ctx context.Context, ffmpeg string, stdin []byte, args ...string) (output []byte, stderr string, err error) {
	cmd := exec.CommandContext(ctx, ffmpeg, append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, messages bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &messages
	if err := cmd.Run(); err != nil {
		stderr = strings.TrimSpace(messages.String())
		return nil, stderr, fmt.Errorf("ffmpeg: %w: %s", err, stderr)
	}
	return stdout.Bytes(), "", nil
}

func pcmSamples(pcm []byte) []float64 {
	samples := make([]float64, len(pcm)/2)
	for index := range samples {
		samples[index] = float64(int16(binary.LittleEndian.Uint16(pcm[index*2:]))) / 32768
	}
	return samples
}

// loudness is the average (RMS) level of samples in dBFS.
func loudness(samples []float64) float64 {
	return 20 * math.Log10(rms(samples))
}

func rms(samples []float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sum := 0.0
	for _, sample := range samples {
		sum += sample * sample
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// waveform is the level of each of waveformPoints equal slices of samples,
// scaled so the loudest slice is 100.
func waveform(samples []float64) []byte {
	levels := make([]float64, waveformPoints)
	loudest := 0.0
	for index := range levels {
		levels[index] = rms(samples[index*len(samples)/waveformPoints : (index+1)*len(samples)/waveformPoints])
		loudest = max(loudest, levels[index])
	}
	result := make([]byte, waveformPoints)
	if loudest > 0 {
		for index, level := range levels {
			result[index] = byte(math.Round(level / loudest * 100))
		}
	}
	return result
}
