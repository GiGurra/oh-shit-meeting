package reminder

import (
	"fmt"
	"time"

	"github.com/gigurra/oh-shit-meeting/internal/calendar"
)

// AckStore defines the interface for acknowledgment storage
type AckStore interface {
	IsAcked(eventID, reminderID string) bool
	MarkAcked(eventID, reminderID string) error
}

// EventAckID marks a whole event as acknowledged — suppresses every
// reminder (custom, global, and "started") for that occurrence.
const EventAckID = "event"

// Clock provides the current time (mockable for tests)
type Clock interface {
	Now() time.Time
}

// RealClock uses the system time
type RealClock struct{}

func (c *RealClock) Now() time.Time {
	return time.Now()
}

// Info contains information about a reminder that should fire
type Info struct {
	Event       calendar.Event
	StartTime   time.Time
	EndTime     time.Time
	TimeUntil   time.Duration
	ReminderID  string
	Sound       string
	AckEventKey string // composite key: eventID + start time (handles rescheduled/recurring events)
}

// Config holds configuration for the reminder finder
type Config struct {
	WarnBefore time.Duration
	Sound      string
	// AlertUnansweredInvitations is evaluated for each reminder check so a
	// dashboard preference change takes effect immediately. Nil defaults on.
	AlertUnansweredInvitations func() bool
	// SnoozedUntil returns when a snooze on the event occurrence (by ack
	// key) ends. Every alert for that occurrence is held until then. Nil
	// disables snoozing.
	SnoozedUntil func(ackKey string) time.Time
}

// Finder finds reminders that should fire
type Finder struct {
	ackStore AckStore
	clock    Clock
	config   Config
}

// NewFinder creates a new Finder with the given dependencies
func NewFinder(ackStore AckStore, clock Clock, config Config) *Finder {
	return &Finder{
		ackStore: ackStore,
		clock:    clock,
		config:   config,
	}
}

// AckEventKey computes a unique ack key from event ID and start time.
// This ensures rescheduled or recurring events (same ID, different time)
// get fresh ack state instead of being silenced by stale ack files.
func AckEventKey(eventID string, startTime time.Time) string {
	return eventID + "_" + startTime.UTC().Format("20060102T150405Z")
}

// ReminderState describes one configurable alert for an event occurrence
// along with its current ack state. Used by the dashboard.
type ReminderState struct {
	ID    string // ack file ID: "10m", "global", "started"
	Label string // human-readable, e.g. "10 min before"
	Acked bool
}

// Reminders enumerates every alert that can fire for this event occurrence:
// each popup override, plus global (when WarnBefore>0), plus started.
// Each is annotated with current ack state.
func (f *Finder) Reminders(event calendar.Event, startTime time.Time) []ReminderState {
	ackKey := AckEventKey(event.ID, startTime)
	out := make([]ReminderState, 0, len(event.Reminders.Overrides)+2)

	for _, r := range event.Reminders.Overrides {
		if r.Method != "popup" {
			continue
		}
		id := fmt.Sprintf("%dm", r.Minutes)
		out = append(out, ReminderState{
			ID:    id,
			Label: fmt.Sprintf("%d min before", r.Minutes),
			Acked: f.ackStore.IsAcked(ackKey, id),
		})
	}

	if f.config.WarnBefore > 0 {
		mins := int(f.config.WarnBefore.Minutes())
		out = append(out, ReminderState{
			ID:    "global",
			Label: fmt.Sprintf("%d min before (default)", mins),
			Acked: f.ackStore.IsAcked(ackKey, "global"),
		})
	}

	out = append(out, ReminderState{
		ID:    "started",
		Label: "when meeting starts",
		Acked: f.ackStore.IsAcked(ackKey, "started"),
	})

	return out
}

// IsFullyAcked returns true when every alert that can fire for this event
// occurrence has been acked: each custom popup override, plus the terminal
// alert (global if WarnBefore>0, else started as the only post-start alert).
// "started" counts as a fallback for global, since started only fires when
// global was missed entirely.
func (f *Finder) IsFullyAcked(event calendar.Event, startTime time.Time) bool {
	ackKey := AckEventKey(event.ID, startTime)

	for _, r := range event.Reminders.Overrides {
		if r.Method != "popup" {
			continue
		}
		if !f.ackStore.IsAcked(ackKey, fmt.Sprintf("%dm", r.Minutes)) {
			return false
		}
	}

	if f.config.WarnBefore > 0 {
		if !f.ackStore.IsAcked(ackKey, "global") && !f.ackStore.IsAcked(ackKey, "started") {
			return false
		}
	} else {
		if !f.ackStore.IsAcked(ackKey, "started") {
			return false
		}
	}
	return true
}

// hasGlobalAck checks if the global or started reminder was acknowledged.
// Used to suppress "started" alerts when user already saw the main reminder.
// Custom reminders (10m, 30m, etc.) are early warnings and don't count.
func (f *Finder) hasGlobalAck(ackKey string) bool {
	return f.ackStore.IsAcked(ackKey, "global") || f.ackStore.IsAcked(ackKey, "started")
}

// FindNext returns the next reminder that should fire, or nil if none.
// Events must be pre-sorted by start time.
func (f *Finder) FindNext(events []calendar.Event) *Info {
	now := f.clock.Now()

	for _, event := range events {
		if event.IsDeclinedBySelf() {
			continue
		}
		if event.IsAwaitingSelfResponse() && f.config.AlertUnansweredInvitations != nil && !f.config.AlertUnansweredInvitations() {
			continue
		}
		startTime, err := time.Parse(time.RFC3339, event.Start.DateTime)
		if err != nil {
			continue
		}
		endTime, err := time.Parse(time.RFC3339, event.End.DateTime)
		if err != nil {
			continue
		}

		timeUntil := startTime.Sub(now)
		ackKey := AckEventKey(event.ID, startTime)

		// Skip if the user ack'd the whole event from the dashboard
		if f.ackStore.IsAcked(ackKey, EventAckID) {
			continue
		}

		// Hold every alert for a snoozed occurrence until the snooze ends.
		// Whichever reminder is still pending (or "started") fires after.
		if f.config.SnoozedUntil != nil && now.Before(f.config.SnoozedUntil(ackKey)) {
			continue
		}

		// Skip events that have already ended
		if now.After(endTime) {
			continue
		}

		// Check if event has already started (you're late!)
		if timeUntil < 0 {
			// Don't show "started" if user already acked the global reminder
			if f.hasGlobalAck(ackKey) {
				continue
			}
			return &Info{
				Event:       event,
				StartTime:   startTime,
				EndTime:     endTime,
				TimeUntil:   timeUntil,
				ReminderID:  "started",
				Sound:       f.config.Sound,
				AckEventKey: ackKey,
			}
		}

		// Check custom reminder overrides
		for _, reminder := range event.Reminders.Overrides {
			if reminder.Method != "popup" {
				continue
			}

			reminderID := fmt.Sprintf("%dm", reminder.Minutes)
			reminderTime := time.Duration(reminder.Minutes) * time.Minute
			if timeUntil <= reminderTime && !f.ackStore.IsAcked(ackKey, reminderID) {
				return &Info{
					Event:       event,
					StartTime:   startTime,
					EndTime:     endTime,
					TimeUntil:   timeUntil,
					ReminderID:  reminderID,
					Sound:       f.config.Sound,
					AckEventKey: ackKey,
				}
			}
		}

		// Check global warn-before threshold
		reminderID := "global"
		if timeUntil <= f.config.WarnBefore && !f.ackStore.IsAcked(ackKey, reminderID) {
			return &Info{
				Event:       event,
				StartTime:   startTime,
				EndTime:     endTime,
				TimeUntil:   timeUntil,
				ReminderID:  reminderID,
				Sound:       f.config.Sound,
				AckEventKey: ackKey,
			}
		}
	}

	return nil
}
