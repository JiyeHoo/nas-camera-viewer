package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type remuxTask struct {
	id  string
	cfg settings
}

func (s *recordingStore) offerRemux(ctx context.Context, id string, cfg settings) {
	select {
	case <-ctx.Done():
	case s.remux <- remuxTask{id: id, cfg: cfg}:
	default:
		// Native TS playback stays available if the remux queue is busy.
	}
}

func (s *recordingStore) processRemux(ctx context.Context) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case entry := <-s.remux:
			s.remuxVideo(ctx, ffmpeg, entry)
		}
	}
}

func (s *recordingStore) remuxVideo(ctx context.Context, ffmpeg string, task remuxTask) {
	const maxRemuxInput = 2 << 30
	item, input, err := s.open(task.id, false)
	if err != nil {
		return
	}
	defer input.Close()
	if item.Format != "ts" || item.SizeBytes > maxRemuxInput || ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	original, ok := s.entries[task.id]
	ok = ok && !s.viewedTS[task.id]
	if ok {
		s.remuxing[task.id] = true
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	defer func() {
		s.mu.Lock()
		delete(s.remuxing, task.id)
		s.mu.Unlock()
	}()
	dir, err := s.entryDir(original)
	if err != nil {
		return
	}
	defer dir.Close()
	budget := item.SizeBytes + (16 << 20)
	task.cfg.RecordingsDir = original.Root
	if err := s.reserve(task.cfg, budget); err != nil {
		return
	}
	defer s.finishReservation(original.Root, budget, 0)
	temporary := ".recording_" + item.ID + ".mp4"
	output, err := dir.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return
	}
	defer dir.Remove(temporary)
	defer output.Close()
	childContext, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(childContext, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-nostdin", "-y", "-protocol_whitelist", "pipe", "-f", "mpegts", "-i", "pipe:3",
		"-map", "0:v:0?", "-map", "0:a:0?", "-c", "copy", "-bsf:a", "aac_adtstoasc",
		"-movflags", "+frag_keyframe+delay_moov+default_base_moof",
		"-fs", strconv.FormatInt(budget-(8<<20), 10), "-f", "mp4", "pipe:4")
	command.ExtraFiles = []*os.File{input, output}
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if command.Run() != nil || output.Sync() != nil || ctx.Err() != nil {
		return
	}
	info, err := output.Stat()
	if err != nil || info.Size() == 0 || info.Size() >= budget-(8<<20) {
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.entries[task.id]
	if !ok || s.viewedTS[task.id] || current.Inode != original.Inode || current.Device != original.Device {
		return
	}
	final := strings.TrimSuffix(filepath.Base(original.Relative), ".ts") + ".mp4"
	if _, err := dir.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		final = strings.TrimSuffix(final, ".mp4") + "_" + task.id[:8] + ".mp4"
	}
	if err := dir.Link(temporary, final); err != nil {
		return
	}
	syncRecordingDir(dir)
	replacement := original
	replacement.Recording.Format, replacement.Recording.SizeBytes = "mp4", info.Size()
	replacement.Relative = filepath.Join(filepath.Dir(original.Relative), final)
	replacement.Recording.Path = filepath.Join(original.Root, replacement.Relative)
	replacement.Segments = nil
	replacement.Device, replacement.Inode, replacement.Mtime = uint64(stat.Dev), uint64(stat.Ino), info.ModTime()
	if err := s.saveEntry(replacement); err != nil {
		if safeInfo, _ := dir.Lstat(final); replacement.matches(safeInfo) {
			_ = dir.Remove(final)
		}
		return
	}
	_ = removeRecordingArtifact(dir, original, ".removing_"+newRecordingID())
	syncRecordingDir(dir)
}
