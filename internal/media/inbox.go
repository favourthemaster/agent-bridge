package media

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var sanitizeRegex = regexp.MustCompile(`[^a-zA-Z0-9_\.\-]`)

type SavedFile struct {
	Path     string
	Filename string
	MimeType string
	Size     int64
	IsVoice  bool
}

// BatchMeta carries chat and reply context attached to a batched media upload.
type BatchMeta struct {
	ChatID       int64
	SenderID     int64
	PromptPrefix string
	Caption      string
}

// BatchReady is delivered when an album or multi-file upload batch finishes debouncing.
type BatchReady struct {
	BatchMeta
	Files []SavedFile
}

// SaveInboxFile writes an incoming file to <projectDir>/.bridge/inbox/<YYYY-MM-DD>/<filename>,
// generating a unique suffix (_2, _3, ...) if a file with the same name already exists.
func SaveInboxFile(projectDir, rawFilename string, r io.Reader) (*SavedFile, error) {
	cleanName := filepath.Base(rawFilename)
	cleanName = sanitizeRegex.ReplaceAllString(cleanName, "_")
	if cleanName == "" || cleanName == "." || cleanName == ".." {
		cleanName = fmt.Sprintf("file_%d", time.Now().UnixNano())
	}

	dateDir := time.Now().Format("2006-01-02")
	targetDir := filepath.Join(projectDir, ".bridge", "inbox", dateDir)
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return nil, fmt.Errorf("creating inbox directory: %w", err)
	}

	f, targetPath, err := openUniqueInboxFile(targetDir, cleanName)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	n, err := io.Copy(f, r)
	if err != nil {
		return nil, fmt.Errorf("writing file %q: %w", targetPath, err)
	}

	actualName := filepath.Base(targetPath)
	mimeType := DetectFileType(actualName)

	return &SavedFile{
		Path:     targetPath,
		Filename: actualName,
		MimeType: mimeType,
		Size:     n,
	}, nil
}

func splitStemExt(name string) (string, string) {
	ext := filepath.Ext(name)
	// Treat leading dot with no other dots (e.g. ".env") as stem-only.
	if ext == name {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

func openUniqueInboxFile(targetDir, cleanName string) (*os.File, string, error) {
	stem, ext := splitStemExt(cleanName)

	tryOpen := func(candidate string) (*os.File, string, error) {
		p := filepath.Join(targetDir, candidate)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		return f, p, err
	}

	if f, p, err := tryOpen(cleanName); err == nil {
		return f, p, nil
	} else if !os.IsExist(err) {
		return nil, "", fmt.Errorf("creating file %q: %w", p, err)
	}

	for i := 2; i <= 1000; i++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, i, ext)
		if f, p, err := tryOpen(candidate); err == nil {
			return f, p, nil
		} else if !os.IsExist(err) {
			return nil, "", fmt.Errorf("creating file %q: %w", p, err)
		}
	}

	fallback := fmt.Sprintf("%s_%d%s", stem, time.Now().UnixNano(), ext)
	f, p, err := tryOpen(fallback)
	if err != nil {
		return nil, "", fmt.Errorf("creating file %q: %w", p, err)
	}
	return f, p, nil
}

type albumBatch struct {
	meta  BatchMeta
	files []SavedFile
	timer *time.Timer
}

// AlbumBatcher collects files arriving within a debounce window from Telegram media albums.
type AlbumBatcher struct {
	debounce     time.Duration
	onReady      func(caption string, files []SavedFile)
	onReadyBatch func(batch BatchReady)
	batches      map[string]*albumBatch
	mu           sync.Mutex
}

func NewAlbumBatcher(debounce time.Duration, onReady func(caption string, files []SavedFile)) *AlbumBatcher {
	if debounce <= 0 {
		debounce = 2 * time.Second
	}
	return &AlbumBatcher{
		debounce: debounce,
		onReady:  onReady,
		batches:  make(map[string]*albumBatch),
	}
}

func NewScopedAlbumBatcher(debounce time.Duration, onReadyBatch func(batch BatchReady)) *AlbumBatcher {
	if debounce <= 0 {
		debounce = 2 * time.Second
	}
	return &AlbumBatcher{
		debounce:     debounce,
		onReadyBatch: onReadyBatch,
		batches:      make(map[string]*albumBatch),
	}
}

func (b *AlbumBatcher) Add(file SavedFile, caption string) {
	b.AddForBatch("", BatchMeta{Caption: caption}, file)
}

func (b *AlbumBatcher) AddForBatch(key string, meta BatchMeta, file SavedFile) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.batches == nil {
		b.batches = make(map[string]*albumBatch)
	}

	batch, exists := b.batches[key]
	if !exists {
		batch = &albumBatch{
			meta:  meta,
			files: make([]SavedFile, 0, 1),
		}
		b.batches[key] = batch
	} else {
		if meta.Caption != "" && batch.meta.Caption == "" {
			batch.meta.Caption = meta.Caption
		}
		if meta.PromptPrefix != "" && batch.meta.PromptPrefix == "" {
			batch.meta.PromptPrefix = meta.PromptPrefix
		}
		if batch.meta.ChatID == 0 && meta.ChatID != 0 {
			batch.meta.ChatID = meta.ChatID
		}
		if batch.meta.SenderID == 0 && meta.SenderID != 0 {
			batch.meta.SenderID = meta.SenderID
		}
	}

	batch.files = append(batch.files, file)

	if batch.timer != nil {
		batch.timer.Stop()
	}

	batch.timer = time.AfterFunc(b.debounce, func() {
		b.mu.Lock()
		cur, ok := b.batches[key]
		if !ok || cur != batch {
			b.mu.Unlock()
			return
		}
		delete(b.batches, key)
		ready := BatchReady{
			BatchMeta: cur.meta,
			Files:     cur.files,
		}
		b.mu.Unlock()

		if len(ready.Files) == 0 {
			return
		}
		if b.onReadyBatch != nil {
			b.onReadyBatch(ready)
			return
		}
		if b.onReady != nil {
			b.onReady(ready.Caption, ready.Files)
		}
	})
}

// BuildPromptForFiles creates a clean instruction for agy referencing received files.
func BuildPromptForFiles(caption string, files []SavedFile) string {
	var sb strings.Builder

	// If this is a single voice message from the user, treat it as direct conversational input
	if len(files) == 1 && (files[0].IsVoice || strings.HasPrefix(files[0].Filename, "voice_note") || strings.HasPrefix(files[0].Filename, "voice_")) {
		if strings.TrimSpace(caption) != "" {
			sb.WriteString(caption + "\n\n")
		}
		sb.WriteString("The user sent a voice message. Listen to the audio file and respond directly to what the user said as a normal conversational turn (or execute whatever instruction the user spoke). Do not describe the file format or ask what to do with the file; respond directly to the spoken message.\n\n")
		sb.WriteString(fmt.Sprintf("Audio file:\n- Path: %s\n", files[0].Path))
		return strings.TrimRight(sb.String(), "\n")
	}

	if strings.TrimSpace(caption) != "" {
		sb.WriteString(caption + "\n\n")
	} else if len(files) > 1 {
		sb.WriteString("Describe what these files are and ask what I want done with them.\n\n")
	} else {
		sb.WriteString("Describe what this is and ask what I want done with it.\n\n")
	}

	sb.WriteString("Attached files:\n")
	for _, f := range files {
		sb.WriteString(fmt.Sprintf("- Path: %s (Type: %s, Size: %d bytes)\n", f.Path, f.MimeType, f.Size))
	}

	return strings.TrimRight(sb.String(), "\n")
}

// PruneInbox removes files and directories from <projectDir>/.bridge/inbox older than retentionDays.
func PruneInbox(projectDir string, retentionDays int) (int, error) {
	if retentionDays <= 0 {
		retentionDays = 7
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	inboxDir := filepath.Join(projectDir, ".bridge", "inbox")
	if _, err := os.Stat(inboxDir); os.IsNotExist(err) {
		return 0, nil
	}

	prunedCount := 0
	entries, err := os.ReadDir(inboxDir)
	if err != nil {
		return 0, err
	}

	for _, entry := range entries {
		entryPath := filepath.Join(inboxDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}

		// Try parsing date folder name "YYYY-MM-DD"
		if entry.IsDir() {
			if folderDate, err := time.Parse("2006-01-02", entry.Name()); err == nil {
				if folderDate.Before(cutoff) {
					if os.RemoveAll(entryPath) == nil {
						prunedCount++
					}
					continue
				}
			}
		}

		// Fallback to ModTime check
		if info.ModTime().Before(cutoff) {
			if entry.IsDir() {
				if os.RemoveAll(entryPath) == nil {
					prunedCount++
				}
			} else {
				if os.Remove(entryPath) == nil {
					prunedCount++
				}
			}
		}
	}

	return prunedCount, nil
}
