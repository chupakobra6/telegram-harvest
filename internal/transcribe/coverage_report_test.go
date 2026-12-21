package transcribe

import (
	"context"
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
	"sync/atomic"
	"testing"
)

func TestUnconfirmedSpeechRangesExcludeCoveredWordsAndSilence(t *testing.T) {
	speech := []vadSpeechSegment{{1, 10}, {11, 12}, {13, 14}, {16, 20}}
	words := []vadSpeechSegment{{0, 3}, {2, 4}, {6, 8}, {8.5, 9}, {16.5, 21}}
	// The last span is within the existing tolerance. The separate short
	// speech islands have no text and must not pull the quiet gaps into the report.
	want := []vadSpeechSegment{{4, 6}, {8, 8.5}, {9, 10}, {11, 12}, {13, 14}}
	if got := unconfirmedSpeechRanges(speech, words); !slices.Equal(got, want) {
		t.Fatalf("unconfirmed speech = %v, want %v", got, want)
	}
}

func TestReportFullSpeechCoverageFromSingleNativeDecode(t *testing.T) {
	first := coverageFixtureSegment(0.2, 1, "Начало разговора.")
	middle := coverageFixtureSegment(2, 15, "Первая фраза. Могли быть ошибки. Вторая фраза.")
	tail := coverageFixtureSegment(16, 17, "Договорились.")
	left := coverageFixtureSegment(3, 5.25, "Первая фраза.")
	right := coverageFixtureSegment(9.64, 14, "Вторая разборчивая фраза.")
	twoPhraseRun := []whisperSegment{first, left}
	for i := 0; i < 11; i++ {
		line := "Давай, давай."
		if i%2 == 1 || i == 8 {
			line = "Всё, спасибо."
		} else if i == 0 {
			line = "Давай, давай, давай."
		}
		twoPhraseRun = append(twoPhraseRun, coverageFixtureSegment(float64(530+i*35)/100, float64(565+i*35)/100, line))
	}
	twoPhraseRun = append(twoPhraseRun, right, tail)
	boilerplateHeadAndTail := []whisperSegment{
		coverageFixtureSegment(0, 2.8, "Продолжение следует."),
		coverageFixtureSegment(2.8, 4, "Продолжение следует. Продолжение следует."),
		coverageFixtureSegment(4, 6, "Продолжение следует."),
		right,
		coverageFixtureSegment(15, 17, "Добавил субтитры DimaTorzok"),
		coverageFixtureSegment(17, 20, "Добавил субтитры DimaTorzok"),
	}
	for _, row := range []struct {
		name             string
		segments         []whisperSegment
		wantNote         string
		wantError        string
		wantCovered      bool
		wantTail         bool
		wantSubtitleTail bool
		wantLeadingRetry bool
		emptyHead        bool
		headBoilerplate  bool
	}{
		{name: "verified receipt is unchanged", segments: []whisperSegment{first, left, right, tail}, wantCovered: true},
		{name: "failed tail recovery keeps usable native draft", segments: []whisperSegment{first, left, right}, wantNote: "[00:00:16.000–00:00:17.000] Обнаружена речь"},
		{name: "one short native reply cannot cover the recording", segments: []whisperSegment{first}, wantError: "text does not support at least half"},
		{name: "one short native reply cannot claim the full timeline", segments: []whisperSegment{coverageFixtureSegment(.2, 17, "Алло.")}, wantError: "no usable text supported"},
		{name: "short call with one brief reply is accepted", segments: []whisperSegment{first}, wantCovered: true},
		{name: "unsupported repetition retries only the tail", segments: twoPhraseRun, wantTail: true, wantNote: "[00:00:05.300–00:00:18.000] В первичном ответе были неподтверждённые повторы."},
		{name: "terminal credits cannot claim the duration of real speech",
			segments: []whisperSegment{first, left,
				coverageFixtureSegment(9, 15, "Добавил субтитры DimaTorzok"),
				coverageFixtureSegment(15, 20, "Субтитры делал DimaTorzok")},
			wantSubtitleTail: true, wantNote: "[00:00:09.000–00:00:20.000] В конце первичного ответа повторялись шаблонные титры."},
		{name: "greeting with the same name stays unchanged", segments: []whisperSegment{first, left, right,
			coverageFixtureSegment(16, 17, "Привет, DimaTorzok, рад видеть.")}, wantCovered: true},
		{name: "replay restores both damaged ends", segments: boilerplateHeadAndTail, wantLeadingRetry: true, wantSubtitleTail: true,
			wantNote: "[00:00:00.000–00:00:06.000] В начале первичного ответа повторялись шаблонные фразы"},
		{name: "a damaged head recovers even with a healthy tail", wantLeadingRetry: true,
			segments: []whisperSegment{boilerplateHeadAndTail[0], boilerplateHeadAndTail[1], boilerplateHeadAndTail[2], right, tail},
			wantNote: "[00:00:00.000–00:00:06.000] В начале первичного ответа повторялись шаблонные фразы"},
		{name: "grounded tail does not compensate for an empty head", segments: boilerplateHeadAndTail, wantLeadingRetry: true, wantSubtitleTail: true,
			emptyHead: true, wantError: "speech window retry did not ground enough detected speech in the original loop at 0.000..6.000"},
		{name: "repeated boilerplate is not head coverage", segments: boilerplateHeadAndTail, wantLeadingRetry: true, wantSubtitleTail: true,
			headBoilerplate: true, wantError: "speech window retry did not ground enough detected speech in the original loop at 0.000..6.000"},
		{name: "the same phrases supported by audio remain intact", segments: twoPhraseRun, wantCovered: true},
		{name: "long native pause with inconsistent replay", segments: []whisperSegment{first, middle, tail}, wantNote: "[00:00:02.000–00:00:15.000] Текст или его границы не удалось подтвердить"},
		{name: "unsupported ordinary text stays visible", segments: []whisperSegment{first, left, coverageFixtureSegment(6, 8, "Сомнительная фраза."), right, tail}, wantNote: "[00:00:06.000–00:00:08.000] По этим меткам речь не подтверждена"},
		{name: "mixed terminal boilerplate stays visibly uncertain", segments: []whisperSegment{first, left, right, coverageFixtureSegment(16, 17, "Договорились.\nСпасибо за просмотр.")}, wantNote: "[00:00:16.000–00:00:17.000] Текст или его границы не удалось подтвердить"},
		{name: "corrupt audio never publishes", wantError: "File ended prematurely"},
		{name: "silence never publishes", wantError: "no speech detected"},
		{name: "empty ASR never publishes", wantError: "no timestamped speech"},
		{name: "malformed timing never publishes", segments: []whisperSegment{coverageFixtureSegment(-1, 17, "Ошибочная метка.")}, wantError: "invalid timestamps"},
		{name: "malformed text mapping never publishes", segments: []whisperSegment{first, tail}, wantError: "does not match timestamped segments"},
		{name: "unfounded text never publishes", segments: []whisperSegment{coverageFixtureSegment(18, 19, "Этих слов могло не быть.")}, wantError: "no usable text supported"},
		{name: "only known boilerplate never publishes", segments: []whisperSegment{coverageFixtureSegment(16, 17, "Корректор А.Кулакова")}, wantError: "no usable text supported"},
		{name: "cancellation never publishes", segments: []whisperSegment{first, tail}, wantError: "context canceled"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ffmpeg := filepath.Join(dir, "ffmpeg")
			script := `
duration=20
while [ "$#" -gt 1 ]; do
	if [ "$1" = -t ]; then
		shift
		duration="$1"
	fi
	shift
done
head -c "$(awk -v d="$duration" 'BEGIN { printf "%d", int(d*32000+0.5)+44 }')" /dev/zero > "$1"
`
			if row.name == "corrupt audio never publishes" {
				script += "printf 'File ended prematurely\\n' >&2\n"
			}
			writeCoverageFixtureCommand(t, ffmpeg, script)
			gate := filepath.Join(dir, "whisper-vad-speech-segments")
			vad := "Detected 4 speech segments:\nSpeech segment 0: start = 20, end = 100\nSpeech segment 1: start = 300, end = 525\nSpeech segment 2: start = 964, end = 1400\nSpeech segment 3: start = 1600, end = 1700"
			if row.name == "silence never publishes" {
				vad = "Detected 0 speech segments:"
			}
			if row.name == "short call with one brief reply is accepted" {
				vad = "Detected 1 speech segments:\nSpeech segment 0: start = 20, end = 100"
			}
			if row.name == "the same phrases supported by audio remain intact" {
				vad = "Detected 5 speech segments:\nSpeech segment 0: start = 20, end = 100\nSpeech segment 1: start = 300, end = 525\nSpeech segment 2: start = 530, end = 915\nSpeech segment 3: start = 964, end = 1400\nSpeech segment 4: start = 1600, end = 1700"
			}
			writeCoverageFixtureCommand(t, gate, fmt.Sprintf(`
for arg do last="$arg"; done
case "$last" in
	*.asr-tail-recovery-*) printf 'Detected 1 speech segments:\nSpeech segment 0: start = 10, end = 800\n' ;;
	*) printf '%%s\n' '%s' ;;
esac
`, vad))
			lines := make([]string, 0, len(row.segments))
			for _, segment := range row.segments {
				lines = append(lines, segment.Text)
			}
			original := strings.Join(lines, "\n")
			originalResponse := original
			if row.name == "malformed text mapping never publishes" {
				originalResponse += " Добавление без метки."
			}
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
				header := req.MultipartForm.File["file"][0]
				duration := wavPCM16MonoDuration(header.Size)
				if strings.HasPrefix(header.Filename, ".asr-speech-gap-") {
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration})
					return
				}
				if duration == 20 {
					fullDecodes.Add(1)
					if row.name == "cancellation never publishes" {
						cancel()
						return
					}
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: originalResponse, Segments: row.segments})
					return
				}
				replays.Add(1)
				if strings.HasPrefix(header.Filename, ".asr-report-window-") {
					if row.wantLeadingRetry && duration == 5.5 {
						reply := whisperResponse{Duration: duration}
						if !row.emptyHead {
							reply.Text = first.Text + "\n" + left.Text
							reply.Segments = []whisperSegment{first, left}
						}
						if row.headBoilerplate {
							repeated := coverageFixtureSegment(.2, 1, "Продолжение следует.")
							reply.Text = repeated.Text
							reply.Segments = []whisperSegment{repeated, coverageFixtureSegment(3, 5.25, repeated.Text)}
							reply.Text += "\n" + repeated.Text
						}
						_ = json.NewEncoder(w).Encode(reply)
						return
					}
					if row.wantSubtitleTail || row.wantLeadingRetry {
						if duration != 7.86 || req.FormValue("prompt") != "" {
							t.Errorf("unexpected subtitle tail retry: duration=%.3fs form=%v", duration, req.MultipartForm.Value)
						}
						segments := []whisperSegment{
							coverageFixtureSegment(.25, 4.61, right.Text),
							coverageFixtureSegment(6.61, 7.61, tail.Text),
						}
						_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: right.Text + "\n" + tail.Text, Segments: segments})
						return
					}
					if !row.wantTail || duration != 12.7 || req.FormValue("prompt") != "" {
						t.Errorf("unexpected localized retry: duration=%.3fs form=%v", duration, req.MultipartForm.Value)
					}
					segments := []whisperSegment{
						coverageFixtureSegment(4.34, 8.7, "Независимо восстановленная фраза в разговоре."),
						coverageFixtureSegment(10.7, 11.7, "Спасибо за помощь, пока."),
					}
					_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: segments[0].Text + "\n" + segments[1].Text, Segments: segments})
					return
				}
				retry := coverageFixtureSegment(0.25, duration-0.25, "Не совпадающий текст.")
				if strings.HasPrefix(header.Filename, ".asr-tail-recovery-") {
					retry = coverageFixtureSegment(0.1, 0.8, "Только начало.")
				}
				_ = json.NewEncoder(w).Encode(whisperResponse{Duration: duration, Text: retry.Text, Segments: []whisperSegment{retry}})
			}))
			defer server.Close()
			opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
			opts.ReportFullSpeechCoverage = true
			runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
			output := filepath.Join(dir, "output.txt")
			result, err := runner.RunDetailed(ctx, filepath.Join(dir, "input.mp4"), output)
			if fullDecodes.Load() > 1 {
				t.Fatalf("report reran full decode %d times", fullDecodes.Load())
			}
			if row.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), row.wantError) {
					t.Fatalf("failure = %v, want %q", err, row.wantError)
				}
				if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid result was published: %v", err)
				}
				return
			}
			if err != nil || !result.SpeechDetected || result.Diagnostics == nil ||
				result.Diagnostics.FullSpeechCoverageValidated != row.wantCovered ||
				result.Diagnostics.SubtitleTailRecoveryApplied != row.wantSubtitleTail ||
				result.Diagnostics.LeadingBoilerplateRecoveryApplied != row.wantLeadingRetry ||
				result.Diagnostics.SpeechCoverageUnconfirmed == row.wantCovered ||
				result.Diagnostics.SourceAudioDurationSeconds != 20 {
				t.Fatalf("report = %+v, %v", result, err)
			}
			if row.wantCovered && result.Text != original {
				t.Fatalf("verified transcript changed: %q", result.Text)
			}
			if !row.wantCovered {
				if !strings.HasPrefix(result.Text, "Расшифровка: покрытие речи не подтверждено.") || !strings.Contains(result.Text, row.wantNote) {
					t.Fatalf("report is missing uncertainty note %q:\n%s", row.wantNote, result.Text)
				}
				wantLines := lines
				if row.wantTail {
					wantLines = []string{first.Text, left.Text, "Независимо восстановленная фраза в разговоре.", "Спасибо за помощь, пока."}
					if replays.Load() != 1 || result.Diagnostics.SpeechWindowRecoveryClips != 1 ||
						strings.Contains(result.Text, "Давай, давай") || strings.Contains(result.Text, "Всё, спасибо.") {
						t.Fatalf("localized retry did not replace only the unconfirmed tail: replays=%d\n%s", replays.Load(), result.Text)
					}
				}
				if row.wantSubtitleTail || row.wantLeadingRetry {
					wantLines = []string{first.Text, left.Text, right.Text, tail.Text}
					wantClips := int32(1)
					if row.wantLeadingRetry {
						wantClips = 2
						if strings.Contains(result.Text, "[00:00:15.000–00:00:20.000] В конце первичного ответа повторялись шаблонные титры.") != row.wantSubtitleTail ||
							strings.Contains(result.Text, "Продолжение следует") {
							t.Fatalf("replayed report lacks tail evidence or kept the failed beginning:\n%s", result.Text)
						}
					}
					if replays.Load() != wantClips || result.Diagnostics.SpeechWindowRecoveryClips != int(wantClips) ||
						strings.Contains(result.Text, "DimaTorzok") {
						t.Fatalf("subtitle recovery did not preserve the prefix and restore speech: replays=%d\n%s", replays.Load(), result.Text)
					}
				}
				for _, line := range wantLines {
					if !strings.Contains(result.Text, line) {
						t.Fatalf("report dropped original line %q", line)
					}
				}
			}
			if row.name == "failed tail recovery keeps usable native draft" && (replays.Load() != 1 || result.Diagnostics.CoverageValidated) {
				t.Fatalf("failed tail retry incorrectly marked validated: replays=%d diagnostics=%+v", replays.Load(), result.Diagnostics)
			}
			if written, err := os.ReadFile(output); err != nil || string(written) != result.Text {
				t.Fatalf("published report differs from response: %q, %v", written, err)
			}
		})
	}
}

func TestCoverageReportKeepsRepeatsOnlyAtDistinctSpans(t *testing.T) {
	decoded := whisperResponse{
		Duration: 6,
		Text:     "На сегодня всё. всем пока всем пока пока пока пока до завтра",
		Segments: []whisperSegment{
			coverageFixtureSegment(0, 2, "На сегодня всё."),
			coverageFixtureSegment(3, 3.5, "всем пока"),
			coverageFixtureSegment(3, 3, "всем пока"),
			coverageFixtureSegment(4, 4, "пока"),
			coverageFixtureSegment(4, 4, "пока"),
			coverageFixtureSegment(5, 5, "пока"),
			coverageFixtureSegment(5, 5, "до завтра"),
		},
	}
	report, err := annotateUnconfirmedSpeech(decoded, []vadSpeechSegment{{0, 2}, {3, 3.5}}, 0, 6, ProductionWhisperAdaptive().normalized(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(report.text, "По этим меткам речь не подтверждена") != 5 {
		t.Fatal(report.text)
	}
	if strings.Count(report.text, "всем пока") != 1 || strings.Count(report.text, "\nпока\n") != 2 || !strings.Contains(report.text, "до завтра") {
		t.Fatal(report.text)
	}
}
