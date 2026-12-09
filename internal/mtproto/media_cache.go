package mtproto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/harvest"
	"github.com/chupakobra6/telegram-harvest/internal/runlock"
)

const (
	mediaCacheVersion            = 1
	mediaCacheRetention          = 30 * 24 * time.Hour
	mediaCacheTempMaxAge         = 24 * time.Hour
	mediaCacheLockWait           = time.Second
	transcriptionMediaTempPrefix = "telegram-media-"
	cacheDownloadTempPrefix      = "download-"
	cacheMetadataTempPrefix      = ".metadata-"
	mediaPublicationTempPrefix   = ".media-"
)

type persistentMediaCache struct {
	root      string
	retention time.Duration
	now       func() time.Time

	mu     sync.Mutex
	pruned bool
}

type mediaCacheMetadata struct {
	Version        int       `json:"version"`
	IdentitySHA256 string    `json:"identity_sha256"`
	ContentSHA256  string    `json:"content_sha256"`
	Size           int64     `json:"size"`
	LastUsedAt     time.Time `json:"last_used_at"`
}

type mediaCacheEntryPaths struct {
	data     string
	metadata string
}

func newPersistentMediaCache(root string) *persistentMediaCache {
	return &persistentMediaCache{
		root:      filepath.Clean(root),
		retention: mediaCacheRetention,
		now:       time.Now,
	}
}

func (s *Session) persistentMediaCache(mediaDir string) *persistentMediaCache {
	root := mediaCacheRoot(mediaDir)
	s.mediaCacheMu.Lock()
	defer s.mediaCacheMu.Unlock()
	if s.mediaCaches == nil {
		s.mediaCaches = make(map[string]*persistentMediaCache)
	}
	if cache := s.mediaCaches[root]; cache != nil {
		return cache
	}
	cache := newPersistentMediaCache(root)
	s.mediaCaches[root] = cache
	return cache
}

func mediaCacheRoot(mediaDir string) string {
	clean := filepath.Clean(mediaDir)
	return filepath.Join(filepath.Dir(clean), ".media-cache")
}

func (s *Session) maintainMediaStorage(mediaDir string) {
	if strings.TrimSpace(mediaDir) == "" {
		return
	}
	cache := s.persistentMediaCache(mediaDir)
	cache.pruneOnce()
	pruneStaleMediaTemps(filepath.Join(mediaDir, ".tmp"), transcriptionMediaTempPrefix, cache.now())
}

func pruneStaleMediaTemps(dir, prefix string, now time.Time) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if mediaTempName(entry.Name(), prefix) {
			removeOldMediaFile(dir, entry, now, mediaCacheTempMaxAge)
		}
	}
}

func mediaTempName(name, prefix string) bool {
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	random, extension, _ := strings.Cut(suffix, ".")
	value, err := strconv.ParseUint(random, 10, 32)
	return err == nil && strconv.FormatUint(value, 10) == random && !strings.Contains(extension, ".")
}

func removeOldMediaFile(dir string, entry os.DirEntry, now time.Time, maxAge time.Duration) {
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= maxAge {
		return
	}
	path := filepath.Join(dir, entry.Name())
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return
	}
	opened, statErr := file.Stat()
	current, pathErr := os.Lstat(path)
	if statErr == nil && pathErr == nil && os.SameFile(info, opened) && os.SameFile(opened, current) &&
		now.Sub(opened.ModTime()) > maxAge && now.Sub(current.ModTime()) > maxAge {
		_ = os.Remove(path)
	}
}

// Keep the inode locked until the last consumer (the downloader or ASR worker)
// has removed it. A later run can recover scratch left by a dead process.
func createLeasedMediaTemp(dir, pattern string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		removeLeasedMediaTemp(file)
		return nil, err
	}
	return file, nil
}

func removeLeasedMediaTemp(file *os.File) {
	_ = os.Remove(file.Name())
	_ = file.Close()
}

func mediaCacheIdentity(attachment harvest.Attachment) (string, bool) {
	mediaID := strings.TrimSpace(attachment.MediaID)
	if mediaID == "" {
		return "", false
	}
	switch attachment.Kind {
	case "photo", "image", "document":
		return attachment.Kind + "\x00" + mediaID, true
	default:
		return "", false
	}
}

func (c *persistentMediaCache) newDownloadTemp(fileName string) (*os.File, error) {
	tempDir := filepath.Join(c.root, ".tmp")
	extension := filepath.Ext(safeFileName(fileName))
	return createLeasedMediaTemp(tempDir, cacheDownloadTempPrefix+"*"+extension)
}

func (c *persistentMediaCache) lock(ctx context.Context) (*runlock.Handle, error) {
	root, err := runlock.CanonicalPath(c.root)
	if err != nil {
		return nil, err
	}
	// The cache is optional: don't stall collection if another owner stops
	// making progress. Callers still download or publish without the cache.
	wait, cancel := context.WithTimeout(ctx, mediaCacheLockWait)
	defer cancel()
	return runlock.AcquireContext(wait, root+".harvest.lock")
}

func (c *persistentMediaCache) Restore(ctx context.Context, identity, target string, expectedSize int64) (bool, error) {
	if c == nil || strings.TrimSpace(identity) == "" {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := os.Stat(c.root); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	lock, err := c.lock(ctx)
	if err != nil {
		return false, err
	}
	defer lock.Release()
	c.ensurePrunedLocked()

	identityHash := mediaCacheIdentityHash(identity)
	paths := c.entryPaths(identityHash)
	metadata, valid, err := c.loadValidEntryLocked(paths, identityHash, expectedSize)
	if err != nil || !valid {
		return false, err
	}
	if err := publishMediaFileAtomic(paths.data, target); err != nil {
		return false, fmt.Errorf("publish cached media: %w", err)
	}
	metadata.LastUsedAt = c.now().UTC()
	_ = writeMediaCacheMetadataAtomic(paths.metadata, metadata)
	return true, nil
}

func (c *persistentMediaCache) Store(ctx context.Context, identity, source, target string, expectedSize int64) error {
	if c == nil || strings.TrimSpace(identity) == "" {
		return errors.New("media cache identity is empty")
	}
	size, contentHash, err := mediaFileIdentity(source)
	if err != nil {
		return fmt.Errorf("inspect downloaded media: %w", err)
	}
	if expectedSize > 0 && size != expectedSize {
		return fmt.Errorf("downloaded media size = %d, expected %d", size, expectedSize)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	c.ensurePrunedLocked()
	identityHash := mediaCacheIdentityHash(identity)
	paths := c.entryPaths(identityHash)
	if err := os.MkdirAll(filepath.Dir(paths.data), 0o700); err != nil {
		return fmt.Errorf("prepare media cache entry dir: %w", err)
	}
	if err := publishMediaFileAtomic(source, paths.data); err != nil {
		return fmt.Errorf("publish media cache data: %w", err)
	}
	metadata := mediaCacheMetadata{
		Version:        mediaCacheVersion,
		IdentitySHA256: identityHash,
		ContentSHA256:  contentHash,
		Size:           size,
		LastUsedAt:     c.now().UTC(),
	}
	if err := writeMediaCacheMetadataAtomic(paths.metadata, metadata); err != nil {
		_ = os.Remove(paths.data)
		return fmt.Errorf("publish media cache metadata: %w", err)
	}
	if err := publishMediaFileAtomic(paths.data, target); err != nil {
		return fmt.Errorf("publish cached media: %w", err)
	}
	return nil
}

func (c *persistentMediaCache) Prune() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := runlock.AcquireResources(c.root)
	if err != nil {
		return err
	}
	defer lock.Release()
	c.pruned = true
	return c.pruneLocked()
}

func (c *persistentMediaCache) pruneOnce() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pruned {
		return
	}
	if _, err := os.Stat(c.root); err != nil {
		return
	}
	lock, err := runlock.AcquireResources(c.root)
	if err != nil {
		return
	}
	defer lock.Release()
	c.ensurePrunedLocked()
}

func (c *persistentMediaCache) ensurePrunedLocked() {
	if c.pruned {
		return
	}
	c.pruned = true
	_ = c.pruneLocked()
}

func (c *persistentMediaCache) pruneLocked() error {
	info, err := os.Lstat(c.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	now := c.now()
	pruneStaleMediaTemps(filepath.Join(c.root, ".tmp"), cacheDownloadTempPrefix, now)
	shards, err := os.ReadDir(c.root)
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if !shard.IsDir() || !mediaCacheHashPart(shard.Name(), 2) {
			continue
		}
		if err := c.pruneShard(shard.Name(), now); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func mediaCacheHashPart(name string, length int) bool {
	if len(name) != length || strings.ToLower(name) != name {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

func (c *persistentMediaCache) pruneShard(shard string, now time.Time) error {
	dir := filepath.Join(c.root, shard)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		extension := filepath.Ext(name)
		if extension == ".tmp" && (mediaTempName(name, cacheMetadataTempPrefix) || mediaTempName(name, mediaPublicationTempPrefix)) {
			removeOldMediaFile(dir, entry, now, mediaCacheTempMaxAge)
			continue
		}
		hash := strings.TrimSuffix(name, extension)
		if !strings.HasPrefix(hash, shard) || !mediaCacheHashPart(hash, sha256.Size*2) {
			continue
		}
		paths := c.entryPaths(hash)
		switch extension {
		case ".json":
			metadata, err := readMediaCacheMetadata(paths.metadata)
			if err != nil || metadata.Version != mediaCacheVersion || metadata.LastUsedAt.IsZero() || now.Sub(metadata.LastUsedAt) > c.retention {
				c.removeEntry(paths)
			}
		case ".data":
			if _, err := os.Lstat(paths.metadata); errors.Is(err, os.ErrNotExist) {
				removeOldMediaFile(dir, entry, now, c.retention)
			}
		}
	}
	return nil
}

func (c *persistentMediaCache) loadValidEntryLocked(
	paths mediaCacheEntryPaths,
	identityHash string,
	expectedSize int64,
) (mediaCacheMetadata, bool, error) {
	metadata, err := readMediaCacheMetadata(paths.metadata)
	if errors.Is(err, os.ErrNotExist) {
		return mediaCacheMetadata{}, false, nil
	}
	if err != nil {
		c.removeEntry(paths)
		return mediaCacheMetadata{}, false, nil
	}
	if metadata.Version != mediaCacheVersion ||
		metadata.IdentitySHA256 != identityHash ||
		metadata.Size <= 0 ||
		(expectedSize > 0 && metadata.Size != expectedSize) {
		c.removeEntry(paths)
		return mediaCacheMetadata{}, false, nil
	}
	size, contentHash, err := mediaFileIdentity(paths.data)
	if errors.Is(err, os.ErrNotExist) {
		c.removeEntry(paths)
		return mediaCacheMetadata{}, false, nil
	}
	if err != nil {
		return mediaCacheMetadata{}, false, err
	}
	if size != metadata.Size || contentHash != metadata.ContentSHA256 {
		c.removeEntry(paths)
		return mediaCacheMetadata{}, false, nil
	}
	return metadata, true, nil
}

func (c *persistentMediaCache) entryPaths(identityHash string) mediaCacheEntryPaths {
	base := filepath.Join(c.root, identityHash[:2], identityHash)
	return mediaCacheEntryPaths{data: base + ".data", metadata: base + ".json"}
}

func (c *persistentMediaCache) removeEntry(paths mediaCacheEntryPaths) {
	_ = os.Remove(paths.metadata)
	_ = os.Remove(paths.data)
}

func mediaCacheIdentityHash(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func mediaFileIdentity(path string) (int64, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	hash := sha256.New()
	size, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil {
		return 0, "", copyErr
	}
	if closeErr != nil {
		return 0, "", closeErr
	}
	return size, hex.EncodeToString(hash.Sum(nil)), nil
}

func readMediaCacheMetadata(path string) (mediaCacheMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return mediaCacheMetadata{}, err
	}
	var metadata mediaCacheMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return mediaCacheMetadata{}, err
	}
	return metadata, nil
}

func writeMediaCacheMetadataAtomic(path string, metadata mediaCacheMetadata) error {
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), cacheMetadataTempPrefix+"*.tmp")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(tempPath)
	}
	if err := file.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := file.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return syncMediaDirectory(filepath.Dir(path))
}

func publishMediaFileAtomic(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tempFile, err := os.CreateTemp(filepath.Dir(target), mediaPublicationTempPrefix+"*.tmp")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Remove(tempPath); err != nil {
		return err
	}
	defer os.Remove(tempPath)
	if err := cloneMediaFile(source, tempPath); err != nil {
		if err := os.Link(source, tempPath); err != nil {
			if err := copyMediaFile(source, tempPath); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(tempPath, target); err != nil {
		return err
	}
	return syncMediaDirectory(filepath.Dir(target))
}

func copyMediaFile(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = output.Close()
		_ = os.Remove(target)
	}
	if _, err := io.Copy(output, input); err != nil {
		cleanup()
		return err
	}
	if err := output.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

func syncMediaDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
