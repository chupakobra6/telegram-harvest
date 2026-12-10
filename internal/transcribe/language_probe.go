package transcribe

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
)

const distributedLanguageProbePolicy = "local-long-speech-quantile-majority-v1"

func (o Options) usesDistributedLanguageProbe(duration float64) bool {
	return o.DistributedLanguageProbe && normalizedLanguage(o.Language) == "auto" &&
		duration >= o.WhisperAdaptive.normalized().LongMediaSeconds
}

// Select separate windows from the distribution of detected speech, not from
// elapsed time. A long pause can neither provide a vote nor push all the probes
// away from the useful audio. The bounds are relative to the trimmed WAV.
func distributedLanguageWindows(sourceSpeech []vadSpeechSegment, leadingOffset, duration, probeSeconds float64) []vadSpeechSegment {
	var speechSeconds float64
	for _, segment := range sourceSpeech {
		speechSeconds += segment.end - segment.start
	}
	if speechSeconds <= 0 || duration <= 0 || probeSeconds <= 0 {
		return nil
	}
	probeSeconds = math.Min(probeSeconds, duration)
	windows := make([]vadSpeechSegment, 0, 3)
	for _, share := range []float64{0.15, 0.50, 0.85} {
		remaining := share * speechSeconds
		for _, segment := range sourceSpeech {
			segmentSeconds := segment.end - segment.start
			if remaining > segmentSeconds {
				remaining -= segmentSeconds
				continue
			}
			start := max(0, min(segment.start+remaining-leadingOffset-probeSeconds/2, duration-probeSeconds))
			if len(windows) > 0 {
				start = max(start, windows[len(windows)-1].end)
			}
			if start > duration-probeSeconds {
				return windows
			}
			window := vadSpeechSegment{start, start + probeSeconds}
			coverage, _ := speechOverlap(vadSpeechSegment{window.start + leadingOffset, window.end + leadingOffset}, sourceSpeech)
			// Whisper can produce a high-confidence vote on mostly silent audio.
			// Do not accept sparse windows, even after shifting a probe.
			if coverage >= probeSeconds/3 {
				windows = append(windows, window)
			}
			break
		}
	}
	return windows
}

func (r *WhisperServerRunner) detectDistributedLanguageLocked(ctx context.Context, wavPath string, sourceSpeech []vadSpeechSegment, leadingOffset, duration, readOffset float64, probeSeconds int) (string, []string, error) {
	windows := distributedLanguageWindows(sourceSpeech, leadingOffset, duration, float64(probeSeconds))
	if len(windows) < 2 {
		return "", nil, fmt.Errorf("automatic language detection needs two separate windows with enough detected speech; specify --language ru or --language en")
	}
	votes := make([]string, 0, len(windows))
	counts := make(map[string]int, len(windows))
	var agreedLanguage string
	for _, window := range windows {
		window.start += readOffset
		window.end += readOffset
		language, err := r.detectLanguageWindowLocked(ctx, wavPath, window)
		if err != nil {
			return "", nil, err
		}
		code := languageCode(language)
		if code == "" || code == "auto" {
			return "", nil, fmt.Errorf("whisper.cpp language probe returned no language")
		}
		votes = append(votes, code)
		counts[code]++
		if counts[code] >= 2 {
			agreedLanguage = language
		}
	}
	if agreedLanguage == "" {
		return "", nil, fmt.Errorf("automatic language detection disagreed across speech windows (%s); specify --language ru or --language en", strings.Join(votes, ", "))
	}
	return agreedLanguage, votes, nil
}

func (r *WhisperServerRunner) detectLanguageWindowLocked(ctx context.Context, wavPath string, window vadSpeechSegment) (string, error) {
	probePath, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-language-probe-*.wav")
	if err != nil {
		return "", err
	}
	defer cleanup()
	if err := extractASRWAVRange(ctx, r.opts, wavPath, probePath, window.start, window.end-window.start); err != nil {
		return "", fmt.Errorf("prepare automatic language probe: %w", err)
	}
	return r.detectLanguageLocked(ctx, probePath)
}

func (r *WhisperServerRunner) detectInitialLanguageLocked(ctx context.Context, wavPath string, probeSeconds int) (string, error) {
	probePath, cleanup, err := prepareLanguageProbeWAV(ctx, r.opts, wavPath, probeSeconds)
	if err != nil {
		return "", err
	}
	defer cleanup()
	return r.detectLanguageLocked(ctx, probePath)
}

func (r *WhisperServerRunner) detectLanguageLocked(ctx context.Context, probePath string) (string, error) {
	detected, err := r.inferRequestLocked(ctx, probePath, whisperRequestOptions{Language: "auto", DetectLanguage: true})
	if err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(detected.Language)), nil
}
