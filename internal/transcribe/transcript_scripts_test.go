package transcribe

import (
	"strings"
	"testing"
)

func TestReportedTranscriptScriptsIncludePublishedWordsButNotGeneratedNotes(t *testing.T) {
	const supported = "Hello, ça va? 東京 42."
	const unsupported = "Ошибка."
	decoded := whisperResponse{
		Duration: 10,
		Text:     supported + "\n" + unsupported,
		Segments: []whisperSegment{
			coverageFixtureSegment(1, 3, supported),
			coverageFixtureSegment(5, 6, unsupported),
		},
	}
	report, err := annotateUnconfirmedSpeech(decoded, []vadSpeechSegment{{1, 3}, {8, 9}}, 0, 10,
		ProductionWhisperAdaptive().normalized(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.text, "Обнаружена речь") || !strings.Contains(report.text, unsupported) {
		t.Fatalf("report fixture must include both generated notes and uncertain words: %q", report.text)
	}
	if want := (TranscriptScriptCounts{CyrillicLetters: 6, LatinLetters: 9, OtherLetters: 2}); report.scripts != want {
		t.Fatalf("visible speech counts = %+v, want %+v", report.scripts, want)
	}
	if want := (TranscriptScriptCounts{LatinLetters: 9, OtherLetters: 2}); report.groundedScripts != want {
		t.Fatalf("grounded speech counts = %+v, want %+v", report.groundedScripts, want)
	}
}
