package transcribe

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFullSpeechCoverageRejectsMissingPartsOfContinuousSpeech(t *testing.T) {
	for _, row := range []struct {
		name     string
		detected vadSpeechSegment
		timed    []vadSpeechSegment
		wantGap  string
	}{
		{"beginning", vadSpeechSegment{3, 10}, []vadSpeechSegment{{0, 3}, {7, 10}}, "4.000s total uncovered"},
		{"middle", vadSpeechSegment{0, 10}, []vadSpeechSegment{{0, 3}, {7, 10}}, "4.000s total uncovered"},
		{"end", vadSpeechSegment{0, 7}, []vadSpeechSegment{{0, 3}, {7, 10}}, "4.000s total uncovered"},
		{"old trailing tolerance per gap", vadSpeechSegment{0, 10}, []vadSpeechSegment{{0, 1}, {3, 4}, {6, 7}, {9, 10}}, "6.000s total uncovered"},
		{"several gaps below strict tolerance", vadSpeechSegment{0, 10}, []vadSpeechSegment{{0, 2}, {2.3, 4}, {4.3, 6}, {6.3, 10}}, "0.900s total uncovered"},
		{"overlap does not compensate for an uncovered gap", vadSpeechSegment{0, 10}, []vadSpeechSegment{{0, 4}, {3, 6}, {7, 10}}, "1.000s total uncovered"},
		{"small alignment differences permitted", vadSpeechSegment{0, 10}, []vadSpeechSegment{{0.15, 2}, {2.2, 4}, {4.15, 9.85}}, ""},
		{"near-zero overlap in short speech", vadSpeechSegment{1, 1.7}, []vadSpeechSegment{{1, 1.01}}, "only 0.010s covered"},
	} {
		t.Run(row.name, func(t *testing.T) {
			err := validateFullSpeechCoverage([]vadSpeechSegment{row.detected}, row.timed)
			if row.wantGap == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), row.wantGap) {
				t.Fatalf("coverage error = %v, want %q", err, row.wantGap)
			}
		})
	}
}

func TestFullSpeechScanVisitsInteriorWindowsAndMergesOverlap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ranges")
	t.Setenv("ASR_COVERAGE_RANGES", path)
	ffmpeg := filepath.Join(dir, "ffmpeg")
	writeCoverageFixtureCommand(t, ffmpeg, `
while [ "$#" -gt 1 ]; do
	case "$1" in
		-ss) shift; offset="$1" ;;
		-t) shift; duration="$1" ;;
	esac
	shift
done
printf '%s %s\n' "$offset" "$duration" >> "$ASR_COVERAGE_RANGES"
head -c "$(awk -v d="$duration" 'BEGIN { printf "%d", d*32000+44 }')" /dev/zero > "$1"
`)
	speechGate := filepath.Join(dir, "gate")
	writeCoverageFixtureCommand(t, speechGate, `
case "$(tail -n1 "$ASR_COVERAGE_RANGES")" in
	"0.000 10.000")
		printf 'Detected 1 speech segments:\nSpeech segment 0: start = 880, end = 990\n'
		;;
	"8.000 10.000")
		printf 'Detected 2 speech segments:\nSpeech segment 0: start = 100, end = 230\nSpeech segment 1: start = 370, end = 460\n'
		;;
	"16.000 8.000")
		printf 'Detected 1 speech segments:\nSpeech segment 0: start = 450, end = 670\n'
		;;
	*) exit 7 ;;
esac
`)
	opts := Options{
		FFmpegCommand:             ffmpeg,
		RequireFullSpeechCoverage: true,
		WhisperSpeechGate:         WhisperSpeechGateOptions{Command: speechGate},
		WhisperAdaptive:           WhisperAdaptiveOptions{ScanWindowSeconds: 10, ScanOverlapSeconds: 2},
	}
	speech, err := scanAllSpeech(t.Context(), opts, filepath.Join(dir, "source.wav"), dir, 24)
	want := []vadSpeechSegment{{8.8, 10.3}, {11.7, 12.6}, {20.5, 22.7}}
	if err != nil || !slices.Equal(speech, want) {
		t.Fatalf("complete source speech = %v, %v; want %v", speech, err, want)
	}
}

func TestFullSpeechScanClampsOnlyLastSileroFrame(t *testing.T) {
	dir := t.TempDir()
	const duration = 6.4098
	for _, row := range []struct {
		name, output string
		wantError    bool
	}{
		{"zero-padded final frame", "Detected 1 speech segments:\nSpeech segment 0: start = 0, end = 643", false},
		{"overrun exceeds one frame", "Detected 1 speech segments:\nSpeech segment 0: start = 0, end = 648", true},
		{"overrun is not final segment", "Detected 2 speech segments:\nSpeech segment 0: start = 0, end = 643\nSpeech segment 1: start = 600, end = 643", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			gate := filepath.Join(dir, "gate")
			writeCoverageFixtureCommand(t, gate, fmt.Sprintf("printf '%%s\\n' '%s'\n", row.output))
			opts := Options{WhisperSpeechGate: WhisperSpeechGateOptions{Command: gate}}
			speech, err := scanAllSpeech(t.Context(), opts, "fixture.wav", dir, duration)
			if row.wantError {
				if err == nil || !strings.Contains(err.Error(), "invalid detected speech") {
					t.Fatalf("out-of-range VAD = %+v, %v", speech, err)
				}
			} else if err != nil || !slices.Equal(speech, []vadSpeechSegment{{0, duration}}) {
				t.Fatalf("padded VAD bounded to audio = %+v, %v", speech, err)
			}
		})
	}
}

func TestFullSpeechRejectsMinuteSegmentSupportedByOneSecond(t *testing.T) {
	const text = "Слова и неподтверждённое продолжение."
	decoded := whisperResponse{Duration: 60, Segments: []whisperSegment{coverageFixtureSegment(1, 60, text)}}
	_, _, _, err := verifyTimedTranscript(decoded, text, []vadSpeechSegment{{1, 2}}, 0, 60)
	if err == nil || !strings.Contains(err.Error(), "58.000s without detected speech") {
		t.Fatalf("coverage error = %v; want oversized unsupported transcript rejected", err)
	}
}

func TestRunDetailedRequiresFullCoverageOnlyOnRequest(t *testing.T) {
	first := coverageFixtureSegment(0.1, 1, "Начало.")
	middle := coverageFixtureSegment(3, 3.8, "Главная мысль.")
	last := coverageFixtureSegment(8, 8.6, "Конец.")
	boilerplate := coverageFixtureSegment(8, 8.6, "Спасибо за просмотр.")
	credit := coverageFixtureSegment(2, 2.5, "Редактор субтитров А.Семкин Корректор А.Егорова")
	otherCredit := coverageFixtureSegment(5, 6, "Корректор А.Кулакова")
	const vad = "Detected 3 speech segments:\nSpeech segment 0: start = 10, end = 100\nSpeech segment 1: start = 300, end = 380\nSpeech segment 2: start = 800, end = 860\n"
	for _, row := range []struct {
		name      string
		strict    bool
		silence   bool
		segments  []whisperSegment
		removed   []string
		wantError string
	}{
		{name: "default short decode", segments: []whisperSegment{first, last}},
		{name: "default silence", silence: true},
		{name: "all detected speech", strict: true, segments: []whisperSegment{first, middle, last}},
		{name: "known credits between speech", strict: true, segments: []whisperSegment{first, credit, middle, otherCredit, last}, removed: []string{credit.Text, otherCredit.Text}},
		{name: "missing island between valid edges", strict: true, segments: []whisperSegment{first, last}, wantError: "3.000..3.800s has no corresponding transcript segment"},
		{name: "unsupported text in silence", strict: true, segments: []whisperSegment{first, middle, coverageFixtureSegment(5, 6, "Этих слов не было."), last}, wantError: "5.000..6.000s has no corresponding detected speech"},
		{name: "unsupported bracketed text", strict: true, segments: []whisperSegment{first, middle, coverageFixtureSegment(5, 6, "[Этих слов не было.]"), last}, wantError: "5.000..6.000s has no corresponding detected speech"},
		{name: "timestamp spans much more than detected speech", strict: true, segments: []whisperSegment{coverageFixtureSegment(0, 9, "Начало и другие слова.")}, wantError: "6.700s without detected speech"},
		{name: "no meaningful text", strict: true, segments: []whisperSegment{coverageFixtureSegment(0, 10, "[Music]")}, wantError: "meaningful timestamped segments"},
		{name: "terminal boilerplate over speech", strict: true, segments: []whisperSegment{first, middle, boilerplate}, wantError: "ambiguous transcript boilerplate at 8.000..8.600s"},
		{name: "credit attached to speech", strict: true, segments: []whisperSegment{first, coverageFixtureSegment(3, 3.8, middle.Text+" "+credit.Text), last}, wantError: "ambiguous transcript boilerplate at 3.000..3.800s"},
		{name: "credit alone over speech", strict: true, segments: []whisperSegment{first, coverageFixtureSegment(3, 3.8, credit.Text), last}, wantError: "ambiguous transcript boilerplate at 3.000..3.800s"},
		{name: "strict silence", strict: true, silence: true, wantError: "no speech detected"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ffmpeg := filepath.Join(dir, "ffmpeg")
			writeCoverageFixtureCommand(t, ffmpeg, "for arg do last=\"$arg\"; done\nhead -c 320044 /dev/zero > \"$last\"\n")
			speechGate := filepath.Join(dir, "whisper-vad-speech-segments")
			vadResponse := vad
			if row.silence {
				vadResponse = "Detected 0 speech segments:\n"
			}
			writeCoverageFixtureCommand(t, speechGate, fmt.Sprintf("printf '%%s' '%s'\n", vadResponse))
			lines := make([]string, 0, len(row.segments))
			for _, segment := range row.segments {
				lines = append(lines, segment.Text)
			}
			recognizedText := strings.Join(lines, "\n")
			lines = slices.DeleteFunc(lines, func(line string) bool { return slices.Contains(row.removed, line) })
			wantText := strings.Join(lines, "\n")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := req.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("parse ASR request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer req.MultipartForm.RemoveAll()
				if req.FormValue("detect_language") == "true" {
					_ = json.NewEncoder(w).Encode(whisperResponse{Language: "en"})
					return
				}
				if actual := req.FormValue("no_timestamps"); (actual == "false") != row.strict {
					t.Errorf("no_timestamps = %s for strict=%v", actual, row.strict)
				}
				_ = json.NewEncoder(w).Encode(whisperResponse{Text: recognizedText, Duration: 10, Segments: row.segments})
			}))
			defer server.Close()
			opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
			opts.RequireFullSpeechCoverage = row.strict
			runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
			output := filepath.Join(dir, "output.txt")
			result, err := runner.RunDetailed(t.Context(), filepath.Join(dir, "input.mp4"), output)
			if row.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), row.wantError) {
					t.Fatalf("error = %v, want %q", err, row.wantError)
				}
				if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed coverage published output: %v", err)
				}
				return
			}
			if err != nil || result.Text != wantText || result.SpeechDetected == row.silence || result.Diagnostics.FullSpeechCoverageValidated != row.strict {
				t.Fatalf("result = %+v, %v", result, err)
			}
			if row.strict && (result.Diagnostics.SourceAudioDurationSeconds != 10 || result.Strategy != StrategyLongForm) {
				t.Fatalf("missing strict coverage evidence: %+v", result)
			}
			if !slices.Equal(result.Diagnostics.RemovedUnsupportedHallucinations, row.removed) {
				t.Fatalf("removed unsupported text = %q, want %q", result.Diagnostics.RemovedUnsupportedHallucinations, row.removed)
			}
			if received, err := os.ReadFile(output); err != nil || string(received) != wantText {
				t.Fatalf("output = %q, %v", received, err)
			}
		})
	}
}

func coverageFixtureSegment(start, end float64, text string) whisperSegment {
	return whisperSegment{Text: text, Start: &start, End: &end}
}

func writeCoverageFixtureCommand(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
}
