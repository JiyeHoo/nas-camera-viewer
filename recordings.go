package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const recordingSnapshotLimit = 4 << 20

var (
	recordingID          = regexp.MustCompile(`^[0-9a-f]{32}$`)
	errRecordingCapacity = errors.New("录像盘达到容量上限或无法保持预留空间")
)

type recording struct {
	ID              string    `json:"id"`
	CameraID        string    `json:"cameraId"`
	CameraName      string    `json:"cameraName"`
	Type            string    `json:"type"`
	Date            string    `json:"date"`
	StartAt         time.Time `json:"startAt"`
	EndAt           time.Time `json:"endAt"`
	DurationSeconds float64   `json:"durationSeconds"`
	SizeBytes       int64     `json:"sizeBytes"`
	Format          string    `json:"format"`
	Source          string    `json:"source"`
	Path            string    `json:"path"`
	segments        []recordingSegment
}

type recordingSegment struct {
	Offset   int64   `json:"offset"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
}

type recordingEntry struct {
	Recording recording          `json:"recording"`
	Segments  []recordingSegment `json:"segments,omitempty"`
	Root      string             `json:"root"`
	Relative  string             `json:"relative"`
	Pending   string             `json:"pending,omitempty"`
	Deleting  string             `json:"deleting,omitempty"`
	Device    uint64             `json:"device"`
	Inode     uint64             `json:"inode"`
	Mtime     time.Time          `json:"mtime"`
}

type recordingStore struct {
	index     *os.Root
	openRoot  func(string) (*os.Root, error)
	freeBytes func(string) (uint64, error)

	mu        sync.Mutex
	entries   map[string]recordingEntry
	written   map[string]int64
	reserved  map[string]int64
	stored    map[string]int64
	cleaning  bool
	nextClean *settings
	remux     chan remuxTask
	remuxing  map[string]bool
	viewedTS  map[string]bool
}

func newRecordingStore(home string, openRoot func(string) (*os.Root, error), freeBytes func(string) (uint64, error)) (*recordingStore, error) {
	indexDir := filepath.Join(home, "recordings-index")
	if err := os.Mkdir(indexDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(indexDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("录像索引目录不是私有目录")
	}
	index, err := os.OpenRoot(indexDir)
	if err != nil {
		return nil, err
	}
	s := &recordingStore{
		index: index, openRoot: openRoot, freeBytes: freeBytes,
		entries: make(map[string]recordingEntry), written: make(map[string]int64),
		reserved: make(map[string]int64), stored: make(map[string]int64), remux: make(chan remuxTask, 64), remuxing: make(map[string]bool), viewedTS: make(map[string]bool),
	}
	if err := s.load(); err != nil {
		index.Close()
		return nil, err
	}
	return s, nil
}

func (s *recordingStore) load() error {
	dir, err := s.index.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		files, readErr := dir.ReadDir(256)
		for _, file := range files {
			id := strings.TrimSuffix(file.Name(), ".json")
			if id == file.Name() || !recordingID.MatchString(id) || !file.Type().IsRegular() {
				continue
			}
			entry, err := s.loadEntry(file.Name(), id)
			if err != nil {
				return fmt.Errorf("录像索引 %s 无法校验: %w", id, err)
			}
			s.trackEntry(entry)
			if entry.Pending != "" {
				s.recoverPending(id)
			} else if entry.Deleting != "" {
				_ = s.deleteLocked(entry)
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (s *recordingStore) loadEntry(name, id string) (recordingEntry, error) {
	file, err := s.index.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return recordingEntry{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 1<<20))
	if err != nil {
		return recordingEntry{}, err
	}
	var entry recordingEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return recordingEntry{}, err
	}
	record := entry.Recording
	if record.ID != id || !cameraID.MatchString(record.CameraID) || !filepath.IsAbs(entry.Root) ||
		!filepath.IsLocal(entry.Relative) || record.Path != filepath.Join(entry.Root, entry.Relative) ||
		record.SizeBytes < 1 || entry.Inode == 0 || entry.Mtime.IsZero() ||
		(record.Type != "video" && record.Type != "snapshot") ||
		(record.Format != "ts" && record.Format != "mp4" && record.Format != "jpg") {
		return recordingEntry{}, errors.New("录像索引字段无效")
	}
	if entry.Pending != "" && entry.Pending != ".recording_"+id+"."+record.Format {
		return recordingEntry{}, errors.New("录像暂存路径无效")
	}
	if entry.Deleting != "" && (entry.Pending != "" ||
		!strings.HasPrefix(entry.Deleting, ".removing_") ||
		!recordingID.MatchString(strings.TrimPrefix(entry.Deleting, ".removing_"))) {
		return recordingEntry{}, errors.New("录像删除路径无效")
	}
	return entry, nil
}

func (s *recordingStore) saveEntry(entry recordingEntry) error {
	id := entry.Recording.ID
	nonce := newRecordingID()
	temporary := "." + id + "-" + nonce + ".tmp"
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	file, err := s.index.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer s.index.Remove(temporary)
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := s.index.Rename(temporary, id+".json"); err != nil {
		return err
	}
	s.trackEntry(entry)
	// The file is already visible after Rename. Keep its in-memory entry even
	// if a filesystem does not support syncing directory metadata.
	syncRecordingDir(s.index)
	return nil
}

func (s *recordingStore) trackEntry(entry recordingEntry) {
	id := entry.Recording.ID
	if previous, exists := s.entries[id]; exists && previous.Pending == "" {
		s.stored[previous.Root] -= previous.Recording.SizeBytes
	}
	s.entries[id] = entry
	if entry.Pending == "" {
		s.stored[entry.Root] += entry.Recording.SizeBytes
	}
}

func syncRecordingDir(root *os.Root) {
	if file, err := root.Open("."); err == nil {
		_ = file.Sync()
		_ = file.Close()
	}
}

func newRecordingID() string {
	var raw [16]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

func recordingName(name string) string {
	var out strings.Builder
	const unsafe = `/\:*?"<>|`
	for _, char := range strings.TrimSpace(name) {
		if out.Len() >= 72 {
			break
		}
		if unicode.IsControl(char) || strings.ContainsRune(unsafe, char) {
			out.WriteRune('_')
		} else {
			out.WriteRune(char)
		}
	}
	clean := strings.Trim(out.String(), " .")
	if clean == "" {
		return "摄像头"
	}
	return clean
}

func (s *recordingStore) entryDir(entry recordingEntry) (*os.Root, error) {
	root, err := s.openRoot(entry.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openRootDirectory(root, filepath.Dir(entry.Relative))
}

func (e recordingEntry) matches(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Size() != e.Recording.SizeBytes || !info.ModTime().Equal(e.Mtime) {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && uint64(stat.Dev) == e.Device && uint64(stat.Ino) == e.Inode
}

func (s *recordingStore) recoverPending(id string) {
	entry := s.entries[id]
	dir, err := s.entryDir(entry)
	if err != nil {
		return
	}
	defer dir.Close()
	final := filepath.Base(entry.Relative)
	finalInfo, _ := dir.Lstat(final)
	pendingInfo, _ := dir.Lstat(entry.Pending)
	if !entry.matches(finalInfo) {
		if !entry.matches(pendingInfo) || dir.Link(entry.Pending, final) != nil {
			return
		}
		syncRecordingDir(dir)
	}
	pending := entry.Pending
	entry.Pending = ""
	if s.saveEntry(entry) == nil && entry.matches(pendingInfo) {
		_ = dir.Remove(pending)
	}
}

func (s *recordingStore) List(cameraID, date, kind string) []recording {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]recording, 0)
	for _, entry := range s.entries {
		item := entry.Recording
		if entry.Pending != "" || entry.Deleting != "" || cameraID != "" && item.CameraID != cameraID ||
			date != "" && item.Date != date || kind != "" && item.Type != kind {
			continue
		}
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].StartAt.Equal(result[j].StartAt) {
			return result[i].ID > result[j].ID
		}
		return result[i].StartAt.After(result[j].StartAt)
	})
	return result
}

func (s *recordingStore) Open(id string) (recording, *os.File, error) {
	return s.open(id, true)
}

func (s *recordingStore) open(id string, viewing bool) (recording, *os.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok || entry.Pending != "" || entry.Deleting != "" {
		return recording{}, nil, os.ErrNotExist
	}
	dir, err := s.entryDir(entry)
	if err != nil {
		return recording{}, nil, err
	}
	defer dir.Close()
	file, err := dir.OpenFile(filepath.Base(entry.Relative), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return recording{}, nil, err
	}
	info, err := file.Stat()
	if err != nil || !entry.matches(info) {
		file.Close()
		return recording{}, nil, os.ErrNotExist
	}
	item := entry.Recording
	item.segments = entry.Segments
	if viewing && item.Format == "ts" {
		s.viewedTS[id] = true
	}
	return item, file, nil
}

func (s *recordingStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok || entry.Pending != "" {
		return os.ErrNotExist
	}
	return s.deleteLocked(entry)
}

func (s *recordingStore) deleteLocked(entry recordingEntry) error {
	dir, err := s.entryDir(entry)
	if err != nil {
		return err
	}
	defer dir.Close()
	filename := filepath.Base(entry.Relative)
	if entry.Deleting == "" {
		info, err := dir.Lstat(filename)
		if err == nil && !entry.matches(info) {
			return errors.New("归档文件已变化，未删除")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			entry.Deleting = ".removing_" + newRecordingID()
			if err := s.saveEntry(entry); err != nil {
				return err
			}
		}
	}
	if entry.Deleting != "" {
		if err := removeRecordingArtifact(dir, entry, entry.Deleting); err != nil {
			return err
		}
	}
	if err := s.index.Remove(entry.Recording.ID + ".json"); err != nil {
		return err
	}
	syncRecordingDir(s.index)
	delete(s.entries, entry.Recording.ID)
	delete(s.viewedTS, entry.Recording.ID)
	s.stored[entry.Root] -= entry.Recording.SizeBytes
	return nil
}

// Move the exact app-owned file to an unguessable name and verify it again
// before unlinking. A file substituted between the first check and rename is
// restored without replacing a newer occupant of its previous name.
func removeRecordingArtifact(dir *os.Root, entry recordingEntry, quarantine string) error {
	name := filepath.Base(entry.Relative)
	info, err := dir.Lstat(quarantine)
	if errors.Is(err, os.ErrNotExist) {
		info, err = dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.matches(info) {
			return errors.New("归档文件已变化，未删除")
		}
		if err := dir.Rename(name, quarantine); err != nil {
			return err
		}
		info, err = dir.Lstat(quarantine)
	}
	if err != nil {
		return err
	}
	if !entry.matches(info) {
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			if dir.Link(quarantine, name) == nil {
				// The original path now holds the same inode. Removing this
				// temporary link preserves the unowned file.
				_ = dir.Remove(quarantine)
			}
		}
		return errors.New("归档文件已变化，未删除")
	}
	if err := dir.Remove(quarantine); err != nil {
		return err
	}
	syncRecordingDir(dir)
	return nil
}

func (r recording) VOD() (string, error) {
	if r.Format != "ts" || len(r.segments) == 0 {
		return "", errors.New("录像没有 TS 播放列表")
	}
	var longest int
	var lines strings.Builder
	for _, segment := range r.segments {
		longest = max(longest, int(math.Ceil(segment.Duration)))
		fmt.Fprintf(&lines, "#EXTINF:%.6f,\n#EXT-X-BYTERANGE:%d@%d\n./file\n", segment.Duration, segment.Size, segment.Offset)
	}
	return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n%s#EXT-X-ENDLIST\n", longest, lines.String()), nil
}

type recordingFile struct {
	store  *recordingStore
	cfg    settings
	dir    *os.Root
	file   *os.File
	entry  recordingEntry
	size   int64
	broken bool
}

func (s *recordingStore) begin(camera camera, cfg settings, start time.Time, kind, format, source string) (*recordingFile, error) {
	if cfg.RecordingsDir == "" {
		return nil, errors.New("尚未选择录像存储目录")
	}
	root, err := s.openRoot(cfg.RecordingsDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	id := newRecordingID()
	name := recordingName(camera.Name)
	folder := start.Format("2006-01-02")
	prefix := start.Format("150405")
	if kind == "snapshot" {
		folder = "抓拍"
		prefix = start.Format("20060102_150405")
	}
	relativeDir := filepath.Join(name, folder)
	if err := makeRecordingDirectory(root, relativeDir); err != nil {
		return nil, err
	}
	dir, err := openRootDirectory(root, relativeDir)
	if err != nil {
		return nil, err
	}
	staging := ".recording_" + id + "." + format
	file, err := dir.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		dir.Close()
		return nil, err
	}
	relative := filepath.Join(relativeDir, prefix+"_"+name+"."+format)
	return &recordingFile{store: s, cfg: cfg, dir: dir, file: file, entry: recordingEntry{
		Recording: recording{ID: id, CameraID: camera.ID, CameraName: camera.Name, Type: kind,
			Date: start.Format("2006-01-02"), StartAt: start, Format: format, Source: source,
			Path: filepath.Join(cfg.RecordingsDir, relative)},
		Root: cfg.RecordingsDir, Relative: relative, Pending: staging,
	}}, nil
}

func makeRecordingDirectory(root *os.Root, relative string) error {
	parent := root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if err := parent.Mkdir(part, 0750); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		directory, err := openRootDirectory(parent, part)
		if err != nil {
			return err
		}
		defer directory.Close()
		parent = directory
	}
	return nil
}

func (f *recordingFile) append(reader io.Reader, limit int64, duration float64) error {
	if f.broken {
		return errors.New("录像文件已停止写入")
	}
	if limit <= 0 || limit > mediaLimit {
		return errors.New("录像分片超出大小限制")
	}
	if err := f.store.reserve(f.cfg, limit+1); err != nil {
		return err
	}
	count, err := io.Copy(f.file, io.LimitReader(reader, limit+1))
	if count < 1 || count > limit {
		err = errors.New("录像分片为空或超出大小限制")
	}
	if err != nil {
		truncateErr := f.file.Truncate(f.size)
		_, seekErr := f.file.Seek(f.size, io.SeekStart)
		f.broken = truncateErr != nil || seekErr != nil
		f.store.finishReservation(f.entry.Root, limit+1, 0)
		return errors.Join(err, truncateErr, seekErr)
	}
	if duration > 0 && f.entry.Recording.Type == "video" {
		f.entry.Segments = append(f.entry.Segments, recordingSegment{Offset: f.size, Size: count, Duration: duration})
		f.entry.Recording.DurationSeconds += duration
	}
	f.size += count
	f.store.finishReservation(f.entry.Root, limit+1, count)
	return nil
}

func (f *recordingFile) close(publish bool) (recording, error) {
	defer f.dir.Close()
	charged := f.size
	defer func() { f.store.releaseWritten(f.entry.Root, charged) }()
	if !publish || f.broken || f.size == 0 || f.entry.Recording.Type == "video" && len(f.entry.Segments) == 0 {
		return recording{}, errors.Join(f.file.Close(), f.dir.Remove(f.entry.Pending))
	}
	info, statErr := f.file.Stat()
	syncErr := f.file.Sync()
	closeErr := f.file.Close()
	if err := errors.Join(statErr, syncErr, closeErr); err != nil {
		_ = f.dir.Remove(f.entry.Pending)
		return recording{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = f.dir.Remove(f.entry.Pending)
		return recording{}, errors.New("无法确认录像文件身份")
	}
	item := &f.entry.Recording
	item.SizeBytes = f.size
	item.EndAt = item.StartAt.Add(time.Duration(item.DurationSeconds * float64(time.Second)))
	f.entry.Device, f.entry.Inode, f.entry.Mtime = uint64(stat.Dev), uint64(stat.Ino), info.ModTime()
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	final := filepath.Base(f.entry.Relative)
	if _, err := f.dir.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		ext := filepath.Ext(final)
		final = strings.TrimSuffix(final, ext) + "_" + item.ID[:8] + ext
		f.entry.Relative = filepath.Join(filepath.Dir(f.entry.Relative), final)
		item.Path = filepath.Join(f.entry.Root, f.entry.Relative)
	}
	if err := f.store.saveEntry(f.entry); err != nil {
		_ = f.dir.Remove(f.entry.Pending)
		return recording{}, err
	}
	if err := f.dir.Link(f.entry.Pending, final); err != nil {
		return recording{}, err
	}
	syncRecordingDir(f.dir)
	staging := f.entry.Pending
	f.entry.Pending = ""
	if err := f.store.saveEntry(f.entry); err != nil {
		return recording{}, err
	}
	_ = f.dir.Remove(staging)
	f.store.written[f.entry.Root] -= charged
	charged = 0
	return *item, nil
}

func (s *recordingStore) Snapshot(camera camera, jpeg []byte, cfg settings) (recording, error) {
	if len(jpeg) < 3 || len(jpeg) > recordingSnapshotLimit || !bytes.Equal(jpeg[:3], []byte{0xff, 0xd8, 0xff}) {
		return recording{}, errors.New("抓拍不是有效 JPEG 或超过 4 MB")
	}
	still, err := s.begin(camera, cfg, time.Now(), "snapshot", "jpg", "manual")
	if err != nil {
		return recording{}, err
	}
	if err := still.append(bytes.NewReader(jpeg), int64(len(jpeg)), 0); err != nil {
		_, _ = still.close(false)
		return recording{}, err
	}
	item, err := still.close(true)
	s.CheckAsync(cfg)
	return item, err
}
