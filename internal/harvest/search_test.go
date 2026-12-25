package harvest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSearchSelectedStreams(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "one.jsonl"), filepath.Join(dir, "two.jsonl")
	opts := SearchOptions{Paths: []string{a, b}, Query: "проект", Context: true, CacheDir: filepath.Join(dir, "cache")}
	const row = `{"source":"telegram","chat":{"id":1,"type":"user"},"message_id":1,"date":"2026-01-01T20:59:00Z","kind":"text","text":"вчера"}` + "\n"
	second := strings.NewReplacer(`"message_id":1`, `"message_id":2`, "20:59", "21:01", "вчера", strings.Repeat("я", 200)+`про\u0435кт`).Replace(row)
	third := strings.NewReplacer(`"message_id":1`, `"message_id":3`, "20:59", "21:02", "вчера", "после").Replace(row)
	writeFile(t, a, row+second)
	writeFile(t, b, third+strings.Replace(row, "user", "channel", 1))
	check := func(want int) []SearchHit {
		t.Helper()
		rows, err := Search(opts)
		if err != nil || len(rows) != want {
			t.Fatalf("expected %d, got %+v: %v", want, rows, err)
		}
		return rows
	}
	opts.Since = time.Date(2026, 1, 1, 21, 0, 0, 0, time.UTC)
	for range 2 {
		got := check(3)
		if !got[0].Neighbor || got[1].Neighbor || !got[2].Neighbor || !strings.HasPrefix(got[1].Text, "…") || !strings.Contains(got[1].Text, "проект") {
			t.Fatal(got)
		}
	}
	files, _ := filepath.Glob(filepath.Join(opts.CacheDir, "*.gob"))
	if len(files) != 2 {
		t.Fatal(files)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil || bytes.Contains(data, []byte("вчера")) || bytes.Contains(data, []byte("после")) {
			t.Fatal("cache contains text or is unreadable")
		}
	}
	replacement := strings.Replace(second, `про\u0435кт`, "перенос", 1)
	replacement = strings.Replace(replacement, `"kind":`, `"revision":true,"kind":`, 1)
	appendFile(t, b, replacement)
	check(0)
	opts.Revisions, opts.Context, opts.Full = true, false, true
	opts.Query = "перенос"
	if !check(1)[0].Revision {
		t.Fatal("missing revision")
	}
	writeFile(t, b, strings.Replace(readFile(t, b), "перенос", "отложен", 1))
	check(0)
	opts.Query = "отложен"
	check(1)
	for _, file := range files {
		writeFile(t, file, "bad cache")
	}
	check(1)
	if err := beginPublication(filepath.Join(dir, "state"), a); err != nil {
		t.Fatal(err)
	}
	if _, err := Search(opts); err == nil {
		t.Fatal("read pending stream")
	}
}

func TestSearchRejectsNonMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.jsonl")
	for _, body := range []string{"{", "{\"action\":\"cache_hit\"}\n"} {
		writeFile(t, path, body)
		if _, err := Search(SearchOptions{Paths: []string{path}, Query: "abc"}); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
}
