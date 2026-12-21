package transcribe

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReportFullSpeechCoverageRecoversAPathologicalNativeLoop(t *testing.T) {
	first := coverageFixtureSegment(1, 3, "Начало полноценного разговора.")
	const loop = "Неверная машинная фраза повторяется."
	const good = "Подтверждаю текущий пункт повестки."
	segments := []whisperSegment{first}
	for start := 11.0; start <= 51; start += 10 {
		segments = append(segments, coverageFixtureSegment(start, start+2, loop))
	}
	native := first.Text + strings.Repeat("\n"+loop, 5)
	for _, row := range []struct {
		name        string
		wantError   string
		wantMissing bool
		attempts    int32
		wantLines   int
		wantNote    string
		fixed       bool
	}{
		{name: "independent equal phrases are not one loop", attempts: 6, wantLines: 6},
		{name: "terminal credits do not hide an earlier pathological loop", attempts: 7, wantLines: 7},
		{name: "one unrecovered window is annotated", attempts: 6, wantLines: 5, wantMissing: true},
		{name: "one looping window recovered", attempts: 8, wantLines: 7},
		{name: "both halves loop", attempts: 8, wantLines: 5, wantMissing: true},
		{name: "sparse window recovered in its original language", attempts: 7, wantLines: 5, fixed: true, wantNote: "[00:00:20.750–00:00:23.250] Первый повтор не покрыл обнаруженную речь. Фрагмент распознан с автоопределением исходного языка, без перевода (английский)."},
		{name: "sparse window recovered in separate parts", attempts: 9, wantLines: 7, fixed: true, wantNote: "Фрагмент повторно распознан двумя частями."},
		{name: "translated window cannot be published", attempts: 4, fixed: true, wantError: "did not confirm transcription"},
		{name: "only early useful text", attempts: 6, wantError: "text does not support at least half"},
		{name: "replay has no detected speech support", attempts: 6, wantError: "no usable text supported"},
		{name: "all windows and halves loop", attempts: 18, wantError: "speech window retry did not return usable text"},
		{name: "replay has malformed mapping", attempts: 1, wantError: "speech window text does not match"},
		{name: "half has malformed mapping", attempts: 4, wantError: "speech window text does not match"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ffmpeg := filepath.Join(dir, "ffmpeg")
			writeCoverageFixtureCommand(t, ffmpeg, `
duration=60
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
			gateOutput := `Detected 6 speech segments:
Speech segment 0: start = 100, end = 300
Speech segment 1: start = 1100, end = 1300
Speech segment 2: start = 2100, end = 2300
Speech segment 3: start = 3100, end = 3300
Speech segment 4: start = 4100, end = 4300
Speech segment 5: start = 5100, end = 5300`
			nativeText, nativeSegments := native, segments
			if row.name == "terminal credits do not hide an earlier pathological loop" {
				gateOutput = strings.Replace(gateOutput, "Detected 6", "Detected 7", 1) + "\nSpeech segment 6: start = 5700, end = 5900"
				const credit = "Добавил субтитры DimaTorzok"
				nativeText += "\n" + credit + "\n" + credit
				nativeSegments = append(append([]whisperSegment(nil), segments...),
					coverageFixtureSegment(54, 56, credit), coverageFixtureSegment(56, 60, credit))
			}
			writeCoverageFixtureCommand(t, gate, "printf '%s\\n' '"+gateOutput+"'\n")
			var fullDecodes, replays atomic.Int32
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
				file := req.MultipartForm.File["file"][0]
				duration := wavPCM16MonoDuration(file.Size)
				if strings.HasPrefix(file.Filename, ".asr-speech-gap-") {
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Task: "transcribe", Language: "russian"})
					return
				}
				if !strings.HasPrefix(file.Filename, ".asr-report-window-") {
					fullDecodes.Add(1)
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: nativeText, Segments: nativeSegments, Task: "transcribe", Language: "russian"})
					return
				}
				index := replays.Add(1)
				wantDuration := 2.5
				wantLanguage := "ru"
				switch row.name {
				case "one looping window recovered", "both halves loop", "half has malformed mapping":
					if index == 4 || index == 5 {
						wantDuration = 1.25
					}
				case "all windows and halves loop":
					if index%3 != 1 {
						wantDuration = 1.25
					}
				case "sparse window recovered in its original language", "sparse window recovered in separate parts", "translated window cannot be published":
					if index == 4 {
						wantLanguage = "auto"
					}
					if row.name == "sparse window recovered in separate parts" && (index == 5 || index == 6) {
						wantDuration = 1.25
					}
				}
				if duration != wantDuration || req.FormValue("language") != wantLanguage || req.FormValue("no_timestamps") != "false" ||
					req.FormValue("prompt") != "" || req.FormValue("translate") != "false" {
					t.Errorf("invalid independent window: duration=%.3f, settings=%v", duration, req.MultipartForm.Value)
				}
				reply := whisperResponse{Duration: duration, Task: "transcribe"}
				if row.fixed {
					reply.Language = "russian"
				}
				switch {
				case row.name == "only early useful text" && index > 1, row.name == "one unrecovered window is annotated" && index == 3:
					// A structurally valid but empty recognition remains a gap.
				case row.name == "replay has no detected speech support":
					reply.Text = good
					reply.Segments = []whisperSegment{coverageFixtureSegment(0, 0.1, good)}
				case row.name == "all windows and halves loop",
					row.name == "both halves loop" && index >= 3 && index <= 5,
					(row.name == "one looping window recovered" || row.name == "half has malformed mapping") && index == 3:
					reply.Text = strings.TrimSpace(strings.Repeat(loop+" ", 5))
					reply.Segments = []whisperSegment{coverageFixtureSegment(.25, duration-.25, reply.Text)}
				case row.name == "replay has malformed mapping", row.name == "half has malformed mapping" && index == 4:
					reply.Text = good + " Нет метки."
					reply.Segments = []whisperSegment{coverageFixtureSegment(.25, duration-.25, good)}
				case row.fixed && index == 3,
					row.name == "sparse window recovered in separate parts" && index == 4:
					reply.Language = "russian"
					reply.Text = "Корректор А.Кулакова."
					reply.Segments = []whisperSegment{coverageFixtureSegment(.25, duration-.25, reply.Text)}
				case (row.name == "sparse window recovered in its original language" || row.name == "translated window cannot be published") && index == 4:
					reply.Language = "english"
					if row.name == "translated window cannot be published" {
						reply.Task = "translate"
					}
					reply.Text = "This is the original English."
					reply.Segments = []whisperSegment{coverageFixtureSegment(.25, duration-.25, reply.Text)}
				default:
					reply.Text = good
					reply.Segments = []whisperSegment{coverageFixtureSegment(.25, duration-.25, good)}
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()
			opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
			opts.ReportFullSpeechCoverage = true
			if row.fixed {
				opts.Language = "ru"
			}
			runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
			output := filepath.Join(dir, "output.txt")
			result, err := runner.RunDetailed(t.Context(), filepath.Join(dir, "input.mp4"), output)
			if fullDecodes.Load() != 1 {
				t.Fatalf("full decodes = %d, want one", fullDecodes.Load())
			}
			if replays.Load() != row.attempts {
				t.Fatalf("speech window attempts = %d, want %d", replays.Load(), row.attempts)
			}
			if row.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), row.wantError) {
					t.Fatalf("failed recovery = %v, want %q", err, row.wantError)
				}
				if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed recovery published output: %v", err)
				}
				return
			}
			if err != nil || result.Diagnostics == nil || !result.Diagnostics.SpeechCoverageUnconfirmed ||
				result.Diagnostics.FullSpeechCoverageValidated || result.Diagnostics.SubtitleTailRecoveryApplied ||
				result.Diagnostics.SpeechWindowRecoveryClips != int(row.attempts) {
				t.Fatalf("window recovery = %+v, %v", result, err)
			}
			if strings.Contains(result.Text, loop) || strings.Count(result.Text, good) != row.wantLines ||
				!strings.Contains(result.Text, "[00:00:11.000–00:00:53.000] Первичное распознавание зациклилось") ||
				!strings.Contains(result.Text, row.wantNote) ||
				(strings.Contains(result.Text, "[00:00:21.000–00:00:23.000] Обнаружена речь") != row.wantMissing) {
				t.Fatalf("unexpected recovered text:\n%s", result.Text)
			}
			if row.name == "sparse window recovered in its original language" &&
				(!strings.Contains(result.Text, "This is the original English.") || strings.Contains(result.Text, "Корректор А.Кулакова.")) {
				t.Fatalf("language fallback replaced neither the source words nor the boilerplate:\n%s", result.Text)
			}
		})
	}
}

func TestReportSubtitleTailRunIsBoundedAndNeedsDetectedSpeech(t *testing.T) {
	const credit = "Добавил субтитры DimaTorzok"
	segments := []whisperSegment{
		coverageFixtureSegment(10, 30, "Предшествующий текст."),
		coverageFixtureSegment(30, 60, credit),
		coverageFixtureSegment(60, 100, credit),
		coverageFixtureSegment(100, 200, credit),
	}
	decoded := whisperResponse{Duration: 200, Segments: segments}
	first, span, found := reportSubtitleTailRun(decoded, []vadSpeechSegment{{111, 130}}, 12.5, 200)
	if !found || first != 2 || span != (vadSpeechSegment{72.5, 212.5}) {
		t.Fatalf("subtitle recovery did not retain complete segments in source time: first=%d span=%+v found=%t", first, span, found)
	}
	if _, _, found := reportSubtitleTailRun(decoded, []vadSpeechSegment{{13, 30}}, 12.5, 200); found {
		t.Fatal("credits outside detected speech must not trigger tail recovery")
	}
	decoded.Segments = []whisperSegment{segments[0], segments[3]}
	if _, _, found := reportSubtitleTailRun(decoded, []vadSpeechSegment{{111, 130}}, 12.5, 200); found {
		t.Fatal("a single credit is not a repeated terminal run")
	}
}

func TestReportLeadingBoilerplateRunNeedsAWholeAnomalousPrefix(t *testing.T) {
	const phrase = "Продолжение следует."
	for _, row := range []struct {
		name   string
		prefix []whisperSegment
		speech []vadSpeechSegment
		want   bool
	}{
		{name: "anomalous known prefix",
			prefix: []whisperSegment{coverageFixtureSegment(1, 7, phrase), coverageFixtureSegment(7, 9, phrase+phrase), coverageFixtureSegment(9, 10, phrase)},
			speech: []vadSpeechSegment{{2, 4}}, want: true},
		{name: "ordinary speech with a short repeated phrase",
			prefix: []whisperSegment{coverageFixtureSegment(0, 1, phrase), coverageFixtureSegment(1, 2, phrase), coverageFixtureSegment(2, 3, phrase)},
			speech: []vadSpeechSegment{{0, 3}}},
		{name: "unrelated real words stop the prefix",
			prefix: []whisperSegment{coverageFixtureSegment(0, 7, phrase+" Но завтра."), coverageFixtureSegment(7, 9, phrase), coverageFixtureSegment(9, 10, phrase)},
			speech: []vadSpeechSegment{{2, 4}}},
		{name: "known prefix with no speech is not a recovery trigger",
			prefix: []whisperSegment{coverageFixtureSegment(0, 7, phrase), coverageFixtureSegment(7, 9, phrase), coverageFixtureSegment(9, 10, phrase)},
			speech: []vadSpeechSegment{{12, 14}}},
		{name: "single known phrase does not launch a full retry",
			prefix: []whisperSegment{coverageFixtureSegment(0, 10, phrase)},
			speech: []vadSpeechSegment{{2, 4}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			decoded := whisperResponse{Duration: 20, Segments: append(row.prefix, coverageFixtureSegment(12, 14, "Другие слова."))}
			span, found := reportLeadingBoilerplateRun(decoded, row.speech, 0, decoded.Duration)
			if found != row.want || (found && span != (vadSpeechSegment{0, 10})) {
				t.Fatalf("leading run = %+v, found=%t, want=%t", span, found, row.want)
			}
		})
	}
}

func TestLeadingBoilerplateIsNotAReplacementLanguageVote(t *testing.T) {
	window := vadSpeechSegment{0, 10}
	speech := []vadSpeechSegment{{.25, 4}}
	regions := []speechReplayRegion{{window, speechReplayLeadingBoilerplate}}
	var langs []string
	restored := "Вопрос о содержании первой части встречи."
	decode := func(_ vadSpeechSegment, language string) (decodedReportWindow, error) {
		langs = append(langs, language)
		reply := whisperResponse{Language: "ru", Task: "transcribe", Duration: 10}
		if language == "auto" {
			reply.Text = restored
			reply.Segments = []whisperSegment{coverageFixtureSegment(.25, 4, restored)}
		} else {
			first := coverageFixtureSegment(.25, 3, "Продолжение следует.")
			second := coverageFixtureSegment(3, 4, "Добрый день.")
			reply.Text = first.Text + "\n" + second.Text
			reply.Segments = []whisperSegment{first, second}
		}
		return decodedReportWindow{response: reply}, nil
	}
	var budget localCoverageBudget
	chosen, note, err := chooseReportSpeechWindow(window, speech, 0, "ru", ProductionWhisperAdaptive().normalized(), regions, &budget, decode)
	if err != nil || len(chosen) != 1 || chosen[0].response.Text != restored || note == "" || strings.Join(langs, ",") != "ru,auto" {
		t.Fatalf("repeated boilerplate prevented source-language recovery: languages=%v chosen=%+v note=%q err=%v", langs, chosen, note, err)
	}
}

func TestReportSpeechWindowsAreShortDisjointAndRetainDetectedSpeech(t *testing.T) {
	speech := []vadSpeechSegment{{1, 2}, {4, 6}, {9.25, 70}, {82, 83}}
	windows := planReportSpeechWindows(speech, 0, 85)
	if len(windows) != 5 || windows[0] != (vadSpeechSegment{.75, 6.25}) {
		t.Fatalf("unexpected grouped windows: %+v", windows)
	}
	for i, window := range windows {
		if window.end-window.start > reportSpeechWindowSeconds || (i > 0 && window.start < windows[i-1].end) {
			t.Fatalf("window is too long or overlaps its predecessor: %+v", windows)
		}
	}
	for _, interval := range speech {
		covered, _ := speechOverlap(interval, windows)
		if covered != interval.end-interval.start {
			t.Fatalf("window plan lost detected speech: %+v with %.3fs covered", interval, covered)
		}
	}
}

func TestReportSparseWindowRespectsLocalRetryBudgetAndLoopBounds(t *testing.T) {
	window := vadSpeechSegment{1, 21}
	speech := []vadSpeechSegment{window}
	settings := ProductionWhisperAdaptive().normalized()
	for _, row := range []struct {
		name   string
		loop   vadSpeechSegment
		budget localCoverageBudget
	}{
		{"attempt limit", window, localCoverageBudget{clips: localCoverageMaxClipCount}},
		{"audio limit", window, localCoverageBudget{seconds: 2 * localCoverageMaxTotalSeconds}},
		{"crosses original loop boundary", vadSpeechSegment{2, 21}, localCoverageBudget{}},
	} {
		t.Run(row.name, func(t *testing.T) {
			attempts := 0
			reply := whisperResponse{Duration: 20, Language: "russian", Task: "transcribe", Text: "Алло.",
				Segments: []whisperSegment{coverageFixtureSegment(0, 20, "Алло.")}}
			decode := func(span vadSpeechSegment, language string) (decodedReportWindow, error) {
				attempts++
				return decodedReportWindow{response: reply, start: span.start}, nil
			}
			got, note, err := chooseReportSpeechWindow(window, speech, 0, "ru", settings, []speechReplayRegion{{span: row.loop}}, &row.budget, decode)
			if err != nil || len(got) != 1 || attempts != 1 || note != "" {
				t.Fatalf("local retries must not escape limits: got=%v attempts=%d note=%q error=%v", got, attempts, note, err)
			}
		})
	}
}

func TestReportExactLoopWithoutDetectedSpeechDoesNotInvalidateSupportedSpeech(t *testing.T) {
	const phrase = "Заканчиваем разговор на сегодня."
	decoded := whisperResponse{Duration: 60, Text: phrase, Segments: []whisperSegment{coverageFixtureSegment(1, 3, phrase)}}
	sourceSpeech := []vadSpeechSegment{{1, 3}}
	replay := &speechReportReplay{regions: []speechReplayRegion{{span: vadSpeechSegment{20, 40}}}}
	report, err := annotateUnconfirmedSpeech(decoded, sourceSpeech, 0, 60, ProductionWhisperAdaptive().normalized(), replay, nil)
	if err != nil || !strings.Contains(report.text, phrase) || !strings.Contains(report.text, "в интервале без обнаруженной речи") {
		t.Fatalf("loop outside detected speech must not invalidate the grounded report: %v\n%s", err, report.text)
	}
}

func TestReportSpeechWindowRecoveryDoesNotCountOneWordOverLongSpeech(t *testing.T) {
	const oneWord = "Согласен."
	const good = "Подробная расшифровка предложения сообщает достаточно слов и подтверждает всю реплику."
	first := vadSpeechSegment{1, 29}
	second := vadSpeechSegment{40, 50}
	speech := []vadSpeechSegment{first, second}
	settings := ProductionWhisperAdaptive().normalized()
	for _, row := range []struct {
		name       string
		text       string
		wantErr    string
		wantSparse bool
	}{
		{"two sparse windows fail", oneWord, "no usable text supported", false},
		{"normal short window doesn't rescue sparse loop", good, "text does not support at least half", false},
		{"sparse text may be marked with sufficient other support", good, "", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			intervals := speech
			end := 60.0
			if row.wantSparse {
				intervals = append(append([]vadSpeechSegment(nil), speech...), vadSpeechSegment{60, 80})
				end = 85
			}
			decoded := whisperResponse{Duration: end, Text: oneWord + "\n" + row.text, Segments: []whisperSegment{
				coverageFixtureSegment(first.start, first.end, oneWord),
				coverageFixtureSegment(second.start, second.end, row.text),
			}}
			if row.wantSparse {
				decoded.Text += "\n" + good
				decoded.Segments = append(decoded.Segments, coverageFixtureSegment(60, 80, good))
			}
			loop := vadSpeechSegment{first.start, end}
			generated, err := annotateUnconfirmedSpeech(decoded, intervals, 0, end, settings, &speechReportReplay{regions: []speechReplayRegion{{span: loop}}}, nil)
			report := generated.text
			if row.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), row.wantErr) || report != "" {
					t.Fatalf("sparse recovery error = %v, want %q; report = %q", err, row.wantErr, report)
				}
			} else if err != nil || !strings.Contains(report, "распознано слишком мало слов") || !strings.Contains(report, oneWord) {
				t.Fatalf("report must mark the sparse region while preserving text: %v\n%s", err, report)
			}
		})
	}
}
