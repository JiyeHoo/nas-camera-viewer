package main

import (
	"errors"
	"math"
	"sort"
	"time"
)

const decimalGB = int64(1_000_000_000)

// CheckAsync coalesces cleanup requests so camera and API goroutines do not
// each start their own sweep.
func (s *recordingStore) CheckAsync(cfg settings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextClean = &cfg
	if s.cleaning {
		return
	}
	s.cleaning = true
	go func() {
		for {
			s.mu.Lock()
			next := s.nextClean
			s.nextClean = nil
			if next == nil {
				s.cleaning = false
				s.mu.Unlock()
				return
			}
			_ = s.makeSpaceLocked(*next, 0)
			s.mu.Unlock()
		}
	}()
}

func (s *recordingStore) reserve(cfg settings, bytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.makeSpaceLocked(cfg, bytes); err != nil {
		return err
	}
	s.reserved[cfg.RecordingsDir] += bytes
	return nil
}

func (s *recordingStore) finishReservation(root string, reserved, written int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved[root] -= reserved
	s.written[root] += written
}

func (s *recordingStore) releaseWritten(root string, written int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.written[root] -= written
}

func (s *recordingStore) makeSpaceLocked(cfg settings, additional int64) error {
	root := cfg.RecordingsDir
	if root == "" {
		return errors.New("尚未选择录像存储目录")
	}
	maximum := recordingBytes(cfg.MaxTotalGB)
	minimum := recordingBytes(cfg.MinFreeGB)
	total := s.stored[root] + s.written[root] + s.reserved[root]
	outstanding := int64(0)
	for _, reserved := range s.reserved {
		outstanding += reserved
	}
	fits := func() (bool, error) {
		free, err := s.freeBytes(root)
		if err != nil {
			return false, err
		}
		return (maximum == 0 || total <= maximum-additional) &&
			free >= uint64(minimum)+uint64(outstanding)+uint64(additional), nil
	}
	enough, err := fits()
	if err != nil || enough && (additional > 0 || cfg.RetentionDays == 0) {
		return err
	}
	oldest := make([]recordingEntry, 0)
	cutoff := time.Now().AddDate(0, 0, -cfg.RetentionDays)
	for _, entry := range s.entries {
		// Explicitly captured snapshots count against quota but are only
		// removed by a user, never by scheduled video retention.
		if entry.Root != root || entry.Pending != "" || entry.Recording.Type != "video" ||
			s.remuxing[entry.Recording.ID] {
			continue
		}
		if additional == 0 && cfg.RetentionDays > 0 && entry.Recording.EndAt.Before(cutoff) {
			if err := s.deleteLocked(entry); err == nil {
				total -= entry.Recording.SizeBytes
				continue
			}
		}
		if !enough {
			oldest = append(oldest, entry)
		}
	}
	sort.Slice(oldest, func(i, j int) bool {
		a, b := oldest[i].Recording, oldest[j].Recording
		if a.StartAt.Equal(b.StartAt) {
			return a.ID < b.ID
		}
		return a.StartAt.Before(b.StartAt)
	})
	for _, entry := range oldest {
		enough, err := fits()
		if err != nil || enough {
			return err
		}
		if err := s.deleteLocked(entry); err == nil {
			total -= entry.Recording.SizeBytes
		}
	}
	enough, err = fits()
	if err != nil {
		return err
	}
	if !enough {
		return errRecordingCapacity
	}
	return nil
}

func recordingBytes(gb int) int64 {
	if gb <= 0 {
		return 0
	}
	return min(int64(gb), math.MaxInt64/decimalGB) * decimalGB
}
