package transcribe

import (
	"cmp"
	"context"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

type speechGapCrop struct {
	window vadSpeechSegment
	speech vadSpeechSegment
}

// Select whole detected utterances. A partial island may belong to a nearby
// decoded line, and cutting it mid-word can make two decodes agree on a guess.
func planSpeechGapCrops(sourceSpeech, missing, occupied []vadSpeechSegment, offset, duration float64) []speechGapCrop {
	var crops []speechGapCrop
	firstMissing := 0
	firstOccupied := 0
islands:
	for i, island := range sourceSpeech {
		for firstMissing < len(missing) && missing[firstMissing].end <= island.start {
			firstMissing++
		}
		if firstMissing == len(missing) {
			break
		}
		gap := missing[firstMissing]
		if island.end-island.start < fullSpeechCoverageToleranceSeconds || gap.start > island.start || gap.end < island.end {
			continue
		}
		lower := math.Max(offset, island.start-localCoveragePaddingSeconds)
		upper := math.Min(offset+duration, island.end+localCoveragePaddingSeconds)
		if i > 0 {
			lower = math.Max(lower, (sourceSpeech[i-1].end+island.start)/2)
		}
		if i+1 < len(sourceSpeech) {
			upper = math.Min(upper, (island.end+sourceSpeech[i+1].start)/2)
		}
		for firstOccupied < len(occupied) && occupied[firstOccupied].end <= lower {
			firstOccupied++
		}
		for _, segment := range occupied[firstOccupied:] {
			if segment.start >= upper {
				break
			}
			switch {
			case segment.end <= island.start:
				lower = math.Max(lower, segment.end)
			case segment.start >= island.end:
				upper = math.Min(upper, segment.start)
			default:
				continue islands
			}
		}
		if lower <= island.start && upper >= island.end && upper-lower <= reportSpeechWindowSeconds {
			crops = append(crops, speechGapCrop{vadSpeechSegment{lower, upper}, island})
		}
	}
	slices.SortStableFunc(crops, func(a, b speechGapCrop) int {
		return cmp.Compare(b.speech.end-b.speech.start, a.speech.end-a.speech.start)
	})
	return crops
}

// Input ranges are in source coordinates; returned segments use WAV-relative
// coordinates. This is add-only evidence; an unsuccessful attempt must not
// weaken the original report or alter any previously decoded text.
func (r *WhisperServerRunner) recoverSpeechGapsLocked(ctx context.Context, wavPath, language string, sourceSpeech, missing, occupied []vadSpeechSegment, offset, duration float64, original []whisperSegment, settings WhisperAdaptiveDescriptor) ([]whisperSegment, int, error) {
	var recovered []whisperSegment
	var budget localCoverageBudget
	for _, crop := range planSpeechGapCrops(sourceSpeech, missing, occupied, offset, duration) {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if budget.clips+2 > localCoverageMaxClipCount {
			break
		}
		// Reserve two inference requests, even if the first one fails.
		seconds := 2 * (crop.window.end - crop.window.start)
		if budget.seconds+seconds > localCoverageMaxTotalSeconds {
			continue
		}
		budget.clips += 2
		budget.seconds += seconds
		if segment, ok := r.recoverSpeechGapLocked(ctx, wavPath, language, crop, offset, settings); ok &&
			!repeatsNearbySpeech(segment, original) && !repeatsNearbySpeech(segment, recovered) {
			recovered = append(recovered, segment)
		}
	}
	slices.SortFunc(recovered, func(a, b whisperSegment) int { return cmp.Compare(*a.Start, *b.Start) })
	return recovered, budget.clips / 2, ctx.Err()
}

func repeatsNearbySpeech(candidate whisperSegment, original []whisperSegment) bool {
	// This local check also catches duplicated words when a native timestamp
	// is shifted far enough to leave the underlying audio falsely unclaimed.
	words := strings.Fields(normalizeTailLexicalText(candidate.Text))
	const matchingPhraseWords = 6
	size := min(len(words), matchingPhraseWords)
	if size == 0 {
		return true
	}
	for _, line := range original {
		if line.End == nil || line.Start == nil || *line.End+reportSpeechWindowSeconds < *candidate.Start ||
			*line.Start-reportSpeechWindowSeconds > *candidate.End {
			continue
		}
		neighbor := " " + normalizeTailLexicalText(line.Text) + " "
		for i := 0; i+size <= len(words); i++ {
			if strings.Contains(neighbor, " "+strings.Join(words[i:i+size], " ")+" ") {
				return true
			}
		}
	}
	return false
}

func (r *WhisperServerRunner) recoverSpeechGapLocked(ctx context.Context, wavPath, language string, crop speechGapCrop, offset float64, settings WhisperAdaptiveDescriptor) (whisperSegment, bool) {
	clip, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-speech-gap-*.wav")
	if err != nil {
		return whisperSegment{}, false
	}
	defer cleanup()
	start := math.Ceil((crop.window.start-offset)*1000) / 1000
	end := math.Floor((crop.window.end-offset)*1000) / 1000
	if end <= start || extractASRWAVRange(ctx, r.opts, wavPath, clip, start, end-start) != nil {
		return whisperSegment{}, false
	}
	if math.Abs(wavPCM16MonoDuration(fileSize(clip))-(end-start)) > speechScanDurationToleranceSeconds {
		return whisperSegment{}, false
	}
	island := vadSpeechSegment{crop.speech.start - offset - start, crop.speech.end - offset - start}
	segment, err := r.decodeAgreedSpeechLocked(ctx, clip, language, island.end, island, settings, true)
	if err != nil {
		return whisperSegment{}, false
	}
	normalized := normalizeWhisperHallucination(segment.Text)
	if !isMeaningfulTranscript(segment.Text, normalized) || isReportBoilerplateLine(segment.Text) ||
		containsSubtitleCredit.MatchString(normalized) || analyzeWhisperRepetition(segment.Text, settings).Extreme {
		return whisperSegment{}, false
	}
	span := vadSpeechSegment{*segment.Start, math.Min(*segment.End, end-start)}
	covered, _ := speechOverlap(island, []vadSpeechSegment{span})
	if detectedSpeechCoverageError(island, covered) != nil || sparseReportSpeech(segment.Text, covered) {
		return whisperSegment{}, false
	}
	span.start += start
	span.end += start
	segment.Start, segment.End = &span.start, &span.end
	return segment, true
}
