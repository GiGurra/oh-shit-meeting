package ack

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Store defines the interface for acknowledgment storage
type Store interface {
	IsAcked(eventID, reminderID string) bool
	MarkAcked(eventID, reminderID string) error
	Unack(eventID, reminderID string) error
	SnoozedUntil(eventID string) time.Time
	Snooze(eventID string, until time.Time) error
}

// FileStore implements Store using the filesystem
type FileStore struct{}

func (s *FileStore) IsAcked(eventID, reminderID string) bool {
	return IsAcked(eventID, reminderID)
}

func (s *FileStore) MarkAcked(eventID, reminderID string) error {
	return MarkAcked(eventID, reminderID)
}

func (s *FileStore) Unack(eventID, reminderID string) error {
	return Unack(eventID, reminderID)
}

func (s *FileStore) SnoozedUntil(eventID string) time.Time {
	return SnoozedUntil(eventID)
}

func (s *FileStore) Snooze(eventID string, until time.Time) error {
	return Snooze(eventID, until)
}

// dirFunc returns the directory for storing ack files.
// It's a variable so tests can override it.
var dirFunc = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".oh-shit-meeting"
	}
	return filepath.Join(home, ".oh-shit-meeting")
}

func path(eventID, reminderID string) string {
	safeEventID := filepath.Base(eventID)
	return filepath.Join(dirFunc(), safeEventID, reminderID+".acked")
}

func IsAcked(eventID, reminderID string) bool {
	_, err := os.Stat(path(eventID, reminderID))
	return err == nil
}

func MarkAcked(eventID, reminderID string) error {
	ackPath := path(eventID, reminderID)
	ackDir := filepath.Dir(ackPath)

	if err := os.MkdirAll(ackDir, 0755); err != nil {
		return fmt.Errorf("failed to create ack directory: %w", err)
	}

	f, err := os.Create(ackPath)
	if err != nil {
		return fmt.Errorf("failed to create ack file: %w", err)
	}
	return f.Close()
}

// Unack removes a single ack marker. Missing files are treated as success
// so callers can idempotently "remove ack" without checking first.
func Unack(eventID, reminderID string) error {
	if err := os.Remove(path(eventID, reminderID)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove ack file: %w", err)
	}
	return nil
}

func snoozePath(eventID string) string {
	return filepath.Join(dirFunc(), filepath.Base(eventID), "snoozed-until")
}

// SnoozedUntil returns when the snooze for an event occurrence ends, or the
// zero time when it is not snoozed (or the marker is unreadable).
func SnoozedUntil(eventID string) time.Time {
	data, err := os.ReadFile(snoozePath(eventID))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}
	}
	return t
}

// Snooze silences every alert for an event occurrence until the given time.
// A later call replaces the previous snooze.
func Snooze(eventID string, until time.Time) error {
	p := snoozePath(eventID)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return fmt.Errorf("failed to create ack directory: %w", err)
	}
	if err := os.WriteFile(p, []byte(until.UTC().Format(time.RFC3339)), 0644); err != nil {
		return fmt.Errorf("failed to write snooze file: %w", err)
	}
	return nil
}

// Cleanup removes ack directories older than maxAge.
func Cleanup(maxAge time.Duration) {
	dir := dirFunc()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err == nil {
				removed++
			}
		}
	}
	if removed > 0 {
		slog.Info("Cleaned up old ack files", "removed", removed)
	}
}
