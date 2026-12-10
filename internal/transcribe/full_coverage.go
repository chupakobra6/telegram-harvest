package transcribe

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	fullSpeechCoveragePolicy = "bidirectional-silero-local-redecode-v3"
	// Allow imperfect alignment of model timestamps, not missing utterances.
	// All gaps in a detected speech interval share this single budget.
	fullSpeechCoverageToleranceSeconds = 0.75
	minDetectedSpeechCoveredFraction   = 0.5
	// Native segments can include ordinary pauses, but cannot use brief VAD
	// overlap to support text across a long silent interval.
	maxTranscriptSilenceSeconds          = 1.5
	minTranscriptSpeechSupportedFraction = 0.6
	// FFmpeg range arguments are rounded to milliseconds; Silero prints
	// centiseconds. This is separate from the speech coverage tolerance.
	speechScanDurationToleranceSeconds = 0.02
	// whisper.cpp v1.9.1 pads the final Silero frame (512 samples at 16 kHz),
	// then rounds its end to centiseconds. Allow one frame, half a centisecond,
	// and one millisecond of WAV range rounding, only on the last segment.
	speechScanFinalFrameToleranceSeconds = 0.038
)

// Exact boilerplate observed from Whisper. The normalizer removes punctuation
// and casing distinctions, not any words or names.
const subtitleCredit = `(?:редактор субтитров а семкин|корректор а (?:егорова|кулакова)|(?:субтитры (?:сделал|делал|создавал)|добавил субтитры) dimatorzok)`

var (
	containsSubtitleCredit = regexp.MustCompile(`(?:^| )` + subtitleCredit + `(?: |$)`)
	wholeSubtitleCredits   = regexp.MustCompile(`^` + subtitleCredit + `(?: ` + subtitleCredit + `)*$`)
)

// Scan every window of the source, not just the first and last with speech.
// Adjacent probes overlap so an utterance at a window edge is not lost.
func scanAllSpeech(ctx context.Context, opts Options, wavPath, tempDir string, duration float64) ([]vadSpeechSegment, error) {
	settings := opts.WhisperAdaptive.normalized()
	window := float64(settings.ScanWindowSeconds)
	step := float64(settings.ScanWindowSeconds - settings.ScanOverlapSeconds)
	var detected []vadSpeechSegment
	for offset := 0.0; offset < duration; offset += step {
		windowDuration := math.Min(window, duration-offset)
		var segments []vadSpeechSegment
		var err error
		if windowDuration == duration {
			segments, err = runSpeechProbe(ctx, opts, wavPath)
		} else {
			segments, err = probeSpeechWindow(ctx, opts, wavPath, tempDir, offset, windowDuration, ".asr-coverage-window-*.wav")
		}
		if err != nil {
			return nil, fmt.Errorf("scan speech at %.3f..%.3fs: %w", offset, offset+windowDuration, err)
		}
		for i, segment := range segments {
			limit := windowDuration
			if i == len(segments)-1 {
				limit += speechScanFinalFrameToleranceSeconds
			}
			if segment.start >= windowDuration || segment.end <= segment.start || segment.end > limit {
				return nil, fmt.Errorf("invalid detected speech %.3f..%.3fs in %.3fs window at %.3fs", segment.start, segment.end, windowDuration, offset)
			}
			detected = append(detected, vadSpeechSegment{
				start: offset + segment.start,
				end:   offset + math.Min(segment.end, windowDuration),
			})
		}
		if offset+windowDuration >= duration {
			break
		}
	}
	slices.SortFunc(detected, func(a, b vadSpeechSegment) int { return cmp.Compare(a.start, b.start) })
	merged := detected[:0]
	for _, current := range detected {
		if last := len(merged) - 1; last >= 0 && current.start <= merged[last].end {
			merged[last].end = math.Max(merged[last].end, current.end)
		} else {
			merged = append(merged, current)
		}
	}
	return merged, nil
}

func validateFullSpeechCoverage(sourceSpeech, timed []vadSpeechSegment) error {
	if len(sourceSpeech) == 0 {
		return fmt.Errorf("no speech detected")
	}
	for i := 1; i < len(timed); i++ {
		if timed[i].start < timed[i-1].start || timed[i].end < timed[i-1].end {
			return fmt.Errorf("verified transcript timestamps are not in source order")
		}
	}
	first := 0
	for _, speech := range sourceSpeech {
		for first < len(timed) && timed[first].end <= speech.start {
			first++
		}
		coveredDuration, _ := speechOverlap(speech, timed[first:])
		if err := detectedSpeechCoverageError(speech, coveredDuration); err != nil {
			return err
		}
	}
	return nil
}

func detectedSpeechCoverageError(speech vadSpeechSegment, coveredDuration float64) error {
	if coveredDuration == 0 {
		return fmt.Errorf("detected speech at %.3f..%.3fs has no corresponding transcript segment", speech.start, speech.end)
	}
	if uncovered := speech.end - speech.start - coveredDuration; uncovered > fullSpeechCoverageToleranceSeconds {
		return fmt.Errorf("detected speech at %.3f..%.3fs has %.3fs total uncovered (tolerance %.3fs)", speech.start, speech.end, uncovered, fullSpeechCoverageToleranceSeconds)
	}
	if coveredDuration < (speech.end-speech.start)*minDetectedSpeechCoveredFraction {
		return fmt.Errorf("detected speech at %.3f..%.3fs has only %.3fs covered", speech.start, speech.end, coveredDuration)
	}
	return nil
}

// Evidence is sorted and may overlap. Only count the union within the span.
func speechOverlap(span vadSpeechSegment, evidence []vadSpeechSegment) (coveredDuration, largestGap float64) {
	coveredUntil := span.start
	for _, interval := range evidence {
		if interval.start >= span.end {
			break
		}
		start := math.Max(coveredUntil, interval.start)
		end := math.Min(span.end, interval.end)
		if end > start {
			largestGap = math.Max(largestGap, start-coveredUntil)
			coveredDuration += end - start
			coveredUntil = end
		}
	}
	return coveredDuration, math.Max(largestGap, span.end-coveredUntil)
}

// Match the post-recovery text to whole timestamped segments. Only known
// boilerplate wholly outside detected speech can be removed. Unclear timing
// or mixed content must leave the original available, not drop spoken words.
func verifyTimedTranscript(decoded whisperResponse, text string, sourceSpeech []vadSpeechSegment, offset, duration float64) (string, []vadSpeechSegment, []string, error) {
	return verifyTimedTranscriptWithLocalization(decoded, text, sourceSpeech, offset, duration, false, nil)
}

func verifyTimedTranscriptWithLocalization(decoded whisperResponse, text string, sourceSpeech []vadSpeechSegment, offset, duration float64, checkLexicalDensity bool, localize func(span, available vadSpeechSegment, text string) []vadSpeechSegment) (string, []vadSpeechSegment, []string, error) {
	remaining := strings.Join(strings.Fields(text), " ")
	timed := make([]vadSpeechSegment, 0, len(decoded.Segments))
	kept := make([]string, 0, len(decoded.Segments))
	var removed []string
	terminal := terminalBoilerplateStart(decoded.Segments)
	firstSpeech := 0
	for index, segment := range decoded.Segments {
		line := strings.TrimSpace(segment.Text)
		flattened := strings.Join(strings.Fields(line), " ")
		if flattened == "" {
			continue
		}
		rest, found := strings.CutPrefix(remaining, flattened)
		if !found || (rest != "" && rest[0] != ' ') {
			return "", nil, nil, fmt.Errorf("published transcript does not match meaningful timestamped segments")
		}
		remaining = strings.TrimPrefix(rest, " ")
		if segment.Start == nil || segment.End == nil {
			return "", nil, nil, fmt.Errorf("published transcript segment has no timestamps")
		}
		start := *segment.Start
		end := math.Min(*segment.End, math.Min(decoded.Duration, duration))
		span := vadSpeechSegment{start: offset + start, end: offset + end}
		for firstSpeech < len(sourceSpeech) && sourceSpeech[firstSpeech].end <= span.start {
			firstSpeech++
		}
		supported, largestGap := speechOverlap(span, sourceSpeech[firstSpeech:])
		normalized := normalizeWhisperHallucination(line)
		knownCredit := containsSubtitleCredit.MatchString(normalized)
		if index == terminal-1 {
			if _, partial := stripWhisperTerminalHallucinations(line); len(partial) != 0 {
				return "", nil, nil, fmt.Errorf("ambiguous transcript boilerplate at %.3f..%.3fs", span.start, span.end)
			}
		}
		if index >= terminal || knownCredit {
			if supported > 0 || end <= start || (knownCredit && !wholeSubtitleCredits.MatchString(normalized)) {
				return "", nil, nil, fmt.Errorf("ambiguous transcript boilerplate at %.3f..%.3fs", span.start, span.end)
			}
			removed = append(removed, line)
			continue
		}
		kept = append(kept, line)
		// Only punctuation and recognized sound annotations are non-text.
		// Ordinary words still need evidence even when put in brackets.
		if !isMeaningfulTranscript(line, normalized) {
			continue
		}
		if supported == 0 {
			return "", nil, nil, fmt.Errorf("timestamped transcript segment at %.3f..%.3fs has no corresponding detected speech", span.start, span.end)
		}
		if checkLexicalDensity && sparseReportSpeech(line, supported) {
			return "", nil, nil, fmt.Errorf("too little text for detected speech at %.3f..%.3fs", span.start, span.end)
		}
		unsupported := span.end - span.start - supported
		if hasUnsupportedTranscriptPause(span.end-span.start, supported, largestGap) {
			if localize != nil {
				available := localCoverageBounds(decoded.Segments, index, span, offset, math.Min(decoded.Duration, duration))
				if localized := localize(span, available, line); len(localized) > 0 {
					timed = append(timed, localized...)
					continue
				}
			}
			return "", nil, nil, fmt.Errorf("timestamped transcript segment at %.3f..%.3fs has %.3fs without detected speech (longest pause %.3fs)", span.start, span.end, unsupported, largestGap)
		}
		timed = append(timed, span)
	}
	if remaining != "" || len(timed) == 0 {
		return "", nil, nil, fmt.Errorf("published transcript does not match meaningful timestamped segments")
	}
	if len(removed) != 0 {
		text = strings.Join(kept, "\n")
	}
	return text, timed, removed, nil
}

func terminalBoilerplateStart(segments []whisperSegment) int {
	terminal := len(segments)
	for terminal > 0 {
		line := strings.TrimSpace(segments[terminal-1].Text)
		if _, known := whisperTerminalHallucinations[normalizeWhisperHallucination(line)]; line != "" && !known {
			break
		}
		terminal--
	}
	return terminal
}

func hasUnsupportedTranscriptPause(duration, supported, largestGap float64) bool {
	return largestGap > maxTranscriptSilenceSeconds ||
		(duration-supported > maxTranscriptSilenceSeconds && supported < duration*minTranscriptSpeechSupportedFraction)
}

func isSoundAnnotation(line, normalized string) bool {
	if !(strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") ||
		strings.HasPrefix(line, "(") && strings.HasSuffix(line, ")")) {
		return false
	}
	switch normalized {
	case "music", "applause", "laughter", "silence", "noise", "blank audio", "inaudible",
		"музыка", "аплодисменты", "смех", "тишина", "шум", "неразборчиво":
		return true
	default:
		return false
	}
}

func isMeaningfulTranscript(line, normalized string) bool {
	return strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) >= 0 &&
		!isSoundAnnotation(line, normalized)
}
