package mtproto

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/harvest"
	"github.com/chupakobra6/telegram-harvest/internal/runlock"
	"github.com/gotd/td/tg"
)

func TestMediaEnabledDailyPrunesUnusedCacheAndAbandonedMedia(t *testing.T) {
	dir := t.TempDir()
	mediaDir := filepath.Join(dir, "media")
	session := &Session{raw: tg.NewClient(manyDialogsInvoker{}), dialogCache: map[string]resolvedTarget{}}
	cache := newPersistentMediaCache(mediaCacheRoot(mediaDir))
	now := time.Now()
	cache.now = func() time.Time { return now }
	source := filepath.Join(dir, "original.bin")
	published := filepath.Join(mediaDir, "published.bin")
	mustWriteMediaCacheTestFile(t, source, []byte("unchanged"))
	expired := "document\x00document:1"
	active := "document\x00document:2"
	if err := cache.Store(t.Context(), expired, source, published, 9); err != nil {
		t.Fatal(err)
	}
	now = now.Add(mediaCacheRetention + time.Second)
	if err := cache.Store(t.Context(), active, source, published, 9); err != nil {
		t.Fatal(err)
	}
	oldTemporary := filepath.Join(mediaDir, ".tmp", "telegram-media-123.oga")
	recentTemporary := filepath.Join(mediaDir, ".tmp", "telegram-media-456.mp4")
	unrelated := filepath.Join(mediaDir, ".tmp", "telegram-media-notes.txt")
	shardDir := filepath.Dir(cache.entryPaths(mediaCacheIdentityHash(expired)).data)
	abandonedPublication := filepath.Join(shardDir, ".media-789.tmp")
	unrelatedJSON := filepath.Join(shardDir, "example.json")
	for _, path := range []string{oldTemporary, recentTemporary, unrelated, abandonedPublication, unrelatedJSON} {
		mustWriteMediaCacheTestFile(t, path, []byte("unchanged"))
	}
	old := now.Add(-mediaCacheTempMaxAge - time.Second)
	for _, path := range []string{oldTemporary, unrelated, abandonedPublication, unrelatedJSON} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(recentTemporary, now, now); err != nil {
		t.Fatal(err)
	}
	// A new session starts with a fresh maintenance pass.
	cache = newPersistentMediaCache(mediaCacheRoot(mediaDir))
	cache.now = func() time.Time { return now }
	session.mediaCaches = map[string]*persistentMediaCache{cache.root: cache}
	opts := harvest.OutgoingRangeOptions{
		Start: time.Unix(2000, 0), End: time.Unix(3000, 0),
		History: harvest.HistoryOptions{MediaDir: mediaDir},
	}
	opts.History.DownloadMedia = true
	stats, err := session.DumpOutgoingRange(t.Context(), opts, nil)
	if err != nil || !stats.Complete {
		t.Fatalf("daily results: complete=%v error=%v", stats.Complete, err)
	}
	expiredPaths := cache.entryPaths(mediaCacheIdentityHash(expired))
	for _, path := range []string{oldTemporary, abandonedPublication, expiredPaths.data, expiredPaths.metadata} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expired file %s still present, stat: %v", filepath.Base(path), err)
		}
	}
	for _, path := range []string{recentTemporary, unrelated, unrelatedJSON, published, cache.entryPaths(mediaCacheIdentityHash(active)).data} {
		if got, err := os.ReadFile(path); err != nil || string(got) != "unchanged" {
			t.Errorf("expected preserved file %s: %q, %v", filepath.Base(path), got, err)
		}
	}
}

func TestStaleMediaCleanupRespectsActiveFileLeases(t *testing.T) {
	dir := t.TempDir()
	cache := newPersistentMediaCache(mediaCacheRoot(dir))
	audio, err := createTemporaryMedia(dir, "voice.oga")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audio.Close() })
	download, err := cache.newDownloadTemp("image.jpeg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = download.Close() })
	now := time.Now().Add(mediaCacheTempMaxAge + time.Hour)
	cache.now = func() time.Time { return now }
	sweep := func() {
		t.Helper()
		if err := cache.Prune(); err != nil {
			t.Fatal(err)
		}
		pruneStaleMediaTemps(filepath.Join(dir, ".tmp"), transcriptionMediaTempPrefix, now)
	}
	sweep()
	for _, file := range []*os.File{audio, download} {
		if _, err := os.Stat(file.Name()); err != nil {
			t.Fatalf("active temporary media was removed: %v", err)
		}
		// A forced exit closes the descriptor without running cleanup.
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	for _, file := range []*os.File{audio, download} {
		if _, err := os.Stat(file.Name()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("abandoned temporary media was retained: %v", err)
		}
	}
}

func TestMediaCacheRestoreWaitsForOtherOwner(t *testing.T) {
	dir := t.TempDir()
	cache := newPersistentMediaCache(mediaCacheRoot(filepath.Join(dir, "media")))
	identity := "document\x00document:1"
	source := filepath.Join(dir, "original.bin")
	target := filepath.Join(dir, "target.bin")
	mustWriteMediaCacheTestFile(t, source, []byte("unchanged"))
	if err := cache.Store(t.Context(), identity, source, target, 9); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireResources(cache.root)
	if err != nil {
		t.Fatal(err)
	}
	restored, restoreErr := cache.Restore(context.Background(), identity, filepath.Join(dir, "second.bin"), 9)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if restored || !errors.Is(restoreErr, context.DeadlineExceeded) {
		t.Fatalf("busy cache did not wait for ownership: restored=%v error=%v", restored, restoreErr)
	}
	if hit, err := cache.Restore(t.Context(), identity, filepath.Join(dir, "second.bin"), 9); !hit || err != nil {
		t.Fatalf("restoring after handoff: hit=%v error=%v", hit, err)
	}
}

func TestPersistentMediaCacheRestoresSameMediaToDifferentMessagePaths(t *testing.T) {
	dir := t.TempDir()
	cache := newPersistentMediaCache(filepath.Join(dir, ".media-cache"))
	source := filepath.Join(dir, "download.bin")
	want := []byte("shared telegram media")
	mustWriteMediaCacheTestFile(t, source, want)
	firstTarget := filepath.Join(dir, "media", "first", "original-name.pdf")
	secondTarget := filepath.Join(dir, "media", "second", "renamed-forward.pdf")
	identity := "document\x00document:42"

	if err := cache.Store(t.Context(), identity, source, firstTarget, int64(len(want))); err != nil {
		t.Fatal(err)
	}
	hit, err := cache.Restore(t.Context(), identity, secondTarget, int64(len(want)))
	if err != nil {
		t.Fatal(err)
	}
	if !hit {
		t.Fatal("expected cache hit for the same Telegram media identity")
	}
	for _, path := range []string{firstTarget, secondTarget} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	if hit, err := cache.Restore(t.Context(), "document\x00document:other", filepath.Join(dir, "other.pdf"), int64(len(want))); err != nil || hit {
		t.Fatalf("different Telegram identity hit = %v err = %v", hit, err)
	}
}

func TestPersistentMediaCacheRejectsCorruptSHAAndSize(t *testing.T) {
	dir := t.TempDir()
	cache := newPersistentMediaCache(filepath.Join(dir, ".media-cache"))
	identity := "photo\x00photo:42:x"
	source := filepath.Join(dir, "download.jpg")
	target := filepath.Join(dir, "media", "first.jpg")
	mustWriteMediaCacheTestFile(t, source, []byte("original"))
	if err := cache.Store(t.Context(), identity, source, target, 8); err != nil {
		t.Fatal(err)
	}
	paths := cache.entryPaths(mediaCacheIdentityHash(identity))
	mustWriteMediaCacheTestFile(t, paths.data, []byte("tampered"))

	hit, err := cache.Restore(t.Context(), identity, filepath.Join(dir, "media", "second.jpg"), 8)
	if err != nil {
		t.Fatal(err)
	}
	if hit {
		t.Fatal("corrupt cache entry must be a miss")
	}
	if _, err := os.Stat(paths.metadata); !os.IsNotExist(err) {
		t.Fatalf("corrupt metadata entry still exists: %v", err)
	}

	mustWriteMediaCacheTestFile(t, source, []byte("fresh-data"))
	if err := cache.Store(t.Context(), identity, source, target, 10); err != nil {
		t.Fatal(err)
	}
	if hit, err := cache.Restore(t.Context(), identity, filepath.Join(dir, "media", "wrong-size.jpg"), 11); err != nil || hit {
		t.Fatalf("size mismatch hit = %v err = %v", hit, err)
	}
}

func TestPersistentMediaCacheTTLDoesNotDeletePublishedReports(t *testing.T) {
	dir := t.TempDir()
	cache := newPersistentMediaCache(filepath.Join(dir, ".media-cache"))
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	identity := "document\x00document:7"
	source := filepath.Join(dir, "download.bin")
	target := filepath.Join(dir, "media", "report.bin")
	mustWriteMediaCacheTestFile(t, source, []byte("report survives cache expiry"))
	if err := cache.Store(t.Context(), identity, source, target, 28); err != nil {
		t.Fatal(err)
	}

	now = now.Add(mediaCacheRetention - time.Hour)
	if err := cache.Prune(); err != nil {
		t.Fatal(err)
	}
	refreshedTarget := filepath.Join(dir, "media", "refreshed.bin")
	if hit, err := cache.Restore(t.Context(), identity, refreshedTarget, 28); err != nil || !hit {
		t.Fatalf("pre-expiry restore hit = %v err = %v", hit, err)
	}
	now = now.Add(mediaCacheRetention + time.Second)
	if err := cache.Prune(); err != nil {
		t.Fatal(err)
	}
	if hit, err := cache.Restore(t.Context(), identity, filepath.Join(dir, "media", "expired.bin"), 28); err != nil || hit {
		t.Fatalf("expired restore hit = %v err = %v", hit, err)
	}
	for _, path := range []string{target, refreshedTarget} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "report survives cache expiry" {
			t.Fatalf("published report %s after cache expiry = %q err=%v", path, got, err)
		}
	}
}

func TestMediaCacheIdentityRequiresTelegramIDAndSupportedKind(t *testing.T) {
	for _, tc := range []struct {
		attachment harvest.Attachment
		want       bool
	}{
		{attachment: harvest.Attachment{Kind: "photo", MediaID: "photo:1:x"}, want: true},
		{attachment: harvest.Attachment{Kind: "image", MediaID: "document:2"}, want: true},
		{attachment: harvest.Attachment{Kind: "document", MediaID: "document:3"}, want: true},
		{attachment: harvest.Attachment{Kind: "document", FileName: "same.pdf"}, want: false},
		{attachment: harvest.Attachment{Kind: "video", MediaID: "document:4"}, want: false},
	} {
		_, got := mediaCacheIdentity(tc.attachment)
		if got != tc.want {
			t.Fatalf("mediaCacheIdentity(%+v) ok = %v, want %v", tc.attachment, got, tc.want)
		}
	}
}

func mustWriteMediaCacheTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
