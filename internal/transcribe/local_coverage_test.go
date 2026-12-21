package transcribe

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFullSpeechLocalizationUsesExactReplayWithoutChangingPublishedText(t *testing.T) {
	const (
		left           = "Первая фраза."
		right          = "Вторая фраза."
		expectedReplay = left + " " + right
	)
	for _, row := range []struct {
		name        string
		coarse      string
		single      bool
		badDuration bool
	}{
		{name: "both sides of a real pause", coarse: expectedReplay},
		{name: "one speech cluster with long leading pause", coarse: right, single: true},
		{name: "same timings but an inserted phrase", coarse: left + " Лишние слова. " + right},
		{name: "same words but invalid clip duration", coarse: expectedReplay, badDuration: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ffmpeg := filepath.Join(dir, "ffmpeg")
			writeCoverageFixtureCommand(t, ffmpeg, `
duration=20
while [ "$#" -gt 1 ]; do
	if [ "$1" = -t ]; then
		shift
		duration="$1"
	fi
	shift
done
head -c "$(awk -v d="$duration" 'BEGIN { printf "%d", int(d*32000+0.5)+44 }')" /dev/zero > "$1"
`)
			gate := filepath.Join(dir, "whisper-vad-speech-segments")
			vad := "Detected 4 speech segments:\nSpeech segment 0: start = 40, end = 100\nSpeech segment 1: start = 300, end = 525\nSpeech segment 2: start = 964, end = 1400\nSpeech segment 3: start = 1600, end = 1700"
			if row.single {
				vad = "Detected 3 speech segments:\nSpeech segment 0: start = 40, end = 100\nSpeech segment 1: start = 964, end = 1400\nSpeech segment 2: start = 1600, end = 1700"
			}
			writeCoverageFixtureCommand(t, gate, fmt.Sprintf("printf '%%s\\n' '%s'\n", vad))
			originalText := "Начало.\n" + row.coarse + "\nКонец."
			replayCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := req.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("parse ASR request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer req.MultipartForm.RemoveAll()
				if req.FormValue("detect_language") == "true" {
					_ = json.NewEncoder(w).Encode(whisperResponse{Language: "ru"})
					return
				}
				duration := wavPCM16MonoDuration(req.MultipartForm.File["file"][0].Size)
				if duration == 20 {
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: originalText, Segments: []whisperSegment{
						coverageFixtureSegment(0.4, 1, "Начало."),
						coverageFixtureSegment(2, 15, row.coarse),
						coverageFixtureSegment(16, 17, "Конец."),
					}})
					return
				}
				replayCalls++
				if req.FormValue("no_timestamps") != "false" || req.FormValue("token_timestamps") != "false" ||
					req.FormValue("language") != "ru" || req.FormValue("prompt") != "" || req.FormValue("carry_initial_prompt") != "" {
					t.Errorf("local replay did not use unprompted timestamped decode: %v", req.MultipartForm.Value)
				}
				clippedText := strings.ToUpper(left)
				expectedDuration := 2.75
				if row.single || replayCalls == 2 {
					clippedText = strings.ToLower(right)
					expectedDuration = 4.86
				}
				if math.Abs(duration-expectedDuration) > 0.002 {
					t.Errorf("replay %d read %.3fs, want %.3fs", replayCalls, duration, expectedDuration)
				}
				declaredDuration := duration
				if row.badDuration {
					declaredDuration -= 0.1
				}
				_ = json.NewEncoder(w).Encode(whisperResponse{Duration: declaredDuration, Text: clippedText,
					Segments: []whisperSegment{coverageFixtureSegment(0.25, duration-0.25, clippedText)}})
			}))
			defer server.Close()
			opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
			opts.RequireFullSpeechCoverage = true
			runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
			output := filepath.Join(dir, "output.txt")
			result, err := runner.RunDetailed(t.Context(), filepath.Join(dir, "input.mp4"), output)
			wantCalls := 2
			if row.single || row.badDuration {
				wantCalls = 1
			}
			if replayCalls != wantCalls {
				t.Fatalf("replayed %d clips, want %d", replayCalls, wantCalls)
			}
			if (row.coarse != expectedReplay && !row.single) || row.badDuration {
				if err == nil || !strings.Contains(err.Error(), "longest pause") {
					t.Fatalf("missing original failed timing evidence: %v", err)
				}
				if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("local replay published unproven text: %v", err)
				}
			} else {
				if err != nil || result.Text != originalText || result.Diagnostics == nil ||
					!result.Diagnostics.FullSpeechCoverageValidated || result.Diagnostics.LocalizedSpeechVerificationClips != wantCalls {
					t.Fatalf("verified local replay = %+v, %v", result, err)
				}
				if text, err := os.ReadFile(output); err != nil || string(text) != originalText {
					t.Fatalf("publish original text: %q, %v", text, err)
				}
			}
			if clips, _ := filepath.Glob(filepath.Join(dir, ".asr-coverage-retry-*.wav")); len(clips) != 0 {
				t.Fatalf("local verification left %d temporary clips", len(clips))
			}
		})
	}
}

func TestFullSpeechLocalizationPreservesMeaningfulSymbols(t *testing.T) {
	for _, row := range []struct {
		original, replay string
	}{
		{"Осталось -10", "Осталось 10"},
		{"Пишем C++", "Пишем C"},
		{"Делим x/y", "Делим x y"},
		{"Значение 3.14", "Значение 314"},
	} {
		if normalizeLocalCoverageText(row.original) == normalizeLocalCoverageText(row.replay) {
			t.Errorf("%q agreed with %q", row.original, row.replay)
		}
	}
	if normalizeLocalCoverageText("ПИШЕМ\n C++\t") != normalizeLocalCoverageText("пишем C++") {
		t.Fatal("casing and whitespace should not affect agreement")
	}
}

func TestFullSpeechLocalizationRejectsUnsafeBoundariesAndBudget(t *testing.T) {
	speech := []vadSpeechSegment{{1, 2}, {7, 8}}
	for _, span := range []vadSpeechSegment{{1.1, 9}, {0, 7.9}} {
		if crops := planLocalCoverageCrops(span, span, speech); len(crops) != 0 {
			t.Fatalf("speech crossing %.2f..%.2f was clipped: %+v", span.start, span.end, crops)
		}
	}
	long := vadSpeechSegment{0, 60}
	if crops := planLocalCoverageCrops(long, long, []vadSpeechSegment{{1, 40}}); len(crops) != 0 {
		t.Fatalf("long replay clip: %+v", crops)
	}
	for _, budget := range []localCoverageBudget{{clips: localCoverageMaxClipCount}, {seconds: localCoverageMaxTotalSeconds}} {
		runner := &WhisperServerRunner{}
		span := vadSpeechSegment{0, 9}
		if timed := runner.localizeSpeechLocked(t.Context(), "not opened", "ru", speech, 0,
			span, span, "Две реплики.", &budget); len(timed) != 0 {
			t.Fatalf("replayed after exhausting budget: %+v", budget)
		}
	}
}

func TestFullSpeechLocalizationUsesOnlyFreePaddingAtNativeBoundary(t *testing.T) {
	disputed := vadSpeechSegment{90.990, 97.990}
	for _, row := range []struct {
		name        string
		nextSegment float64
		nextSpeech  float64
		wantEnd     float64
	}{
		{"120ms drift into unused time", 140, 140, 98.24},
		{"neighboring segment limits the margin", 98.02, 140, 0},
		{"overlapping neighboring segment forbids extension", 97.98, 140, 0},
		{"adjacent detected speech limits the margin", 140, 98.18, 98.18},
	} {
		t.Run(row.name, func(t *testing.T) {
			segments := []whisperSegment{
				coverageFixtureSegment(80, 91.010, "Предыдущие слова."),
				coverageFixtureSegment(disputed.start, disputed.end, "Проверяемая фраза."),
				coverageFixtureSegment(row.nextSegment, 145, "Следующие слова."),
			}
			speech := []vadSpeechSegment{{89, 90.9}, {95.11, 98.11}, {row.nextSpeech, 141}}
			available := localCoverageBounds(segments, 1, disputed, 0, 200)
			if available.start != disputed.start {
				t.Fatalf("start expanded into previous native segment: %+v", available)
			}
			crops := planLocalCoverageCrops(disputed, available, speech)
			if row.wantEnd == 0 {
				if len(crops) != 0 {
					t.Fatalf("unsafe cut across adjacent boundary: %+v", crops)
				}
				return
			}
			if len(crops) != 1 || math.Abs(crops[0].start-94.86) > 0.001 ||
				math.Abs(crops[0].end-row.wantEnd) > 0.001 || len(crops[0].speech) != 1 || crops[0].speech[0] != speech[1] {
				t.Fatalf("crop = %+v, want 94.86..%.3fs with only intersecting speech", crops, row.wantEnd)
			}
		})
	}
}
