package gui

import (
	"bytes"
	"encoding/json"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gigurra/oh-shit-meeting/internal/calendar"
)

func mkEvent(id, summary string, start, end time.Time) calendar.Event {
	return calendar.Event{
		ID:      id,
		Summary: summary,
		Start:   calendar.EventTime{DateTime: start.Format(time.RFC3339)},
		End:     calendar.EventTime{DateTime: end.Format(time.RFC3339)},
	}
}

func TestSplitEvents_SplitsAroundNow(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	events := []calendar.Event{
		mkEvent("past", "Past", now.Add(-30*time.Minute), now.Add(-10*time.Minute)),
		mkEvent("future", "Future", now.Add(10*time.Minute), now.Add(30*time.Minute)),
	}

	previous, upcoming := splitEvents(events, now, nil, nil)
	if len(previous) != 1 || previous[0].ID != "past" {
		t.Errorf("expected previous to contain past event, got %+v", previous)
	}
	if len(upcoming) != 1 || upcoming[0].ID != "future" {
		t.Errorf("expected upcoming to contain future event, got %+v", upcoming)
	}
}

func TestSplitEvents_KeepsEarlierEventsFromSameDay(t *testing.T) {
	// At 16:00, lookback should extend to 00:00 (start-of-day), so a 09:00
	// event from the same day is still listed under "previous".
	now := time.Date(2026, 4, 20, 16, 0, 0, 0, time.UTC)
	events := []calendar.Event{
		mkEvent("morning", "Morning", time.Date(2026, 4, 20, 9, 0, 0, 0, time.UTC), time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)),
	}

	previous, _ := splitEvents(events, now, nil, nil)
	if len(previous) != 1 || previous[0].ID != "morning" {
		t.Errorf("expected morning event in previous, got %+v", previous)
	}
}

func TestSplitEvents_DropsEventsBeforeStartOfToday(t *testing.T) {
	// An event from yesterday afternoon is outside the window.
	now := time.Date(2026, 4, 20, 16, 0, 0, 0, time.UTC)
	events := []calendar.Event{
		mkEvent("yesterday", "Yesterday", time.Date(2026, 4, 19, 14, 0, 0, 0, time.UTC), time.Date(2026, 4, 19, 15, 0, 0, 0, time.UTC)),
		mkEvent("today", "Today", time.Date(2026, 4, 20, 9, 0, 0, 0, time.UTC), time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)),
	}

	previous, _ := splitEvents(events, now, nil, nil)
	if len(previous) != 1 || previous[0].ID != "today" {
		t.Errorf("expected only today's event, got %+v", previous)
	}
}

func TestSplitEvents_JustAfterMidnightUsesRollingHour(t *testing.T) {
	// At 00:30 the rolling -1h (23:30 prev day) is earlier than start-of-day
	// (today 00:00), so a 23:45 event from yesterday should still show.
	now := time.Date(2026, 4, 20, 0, 30, 0, 0, time.UTC)
	events := []calendar.Event{
		mkEvent("late-yesterday", "Late", time.Date(2026, 4, 19, 23, 45, 0, 0, time.UTC), time.Date(2026, 4, 20, 0, 15, 0, 0, time.UTC)),
	}

	previous, _ := splitEvents(events, now, nil, nil)
	if len(previous) != 1 || previous[0].ID != "late-yesterday" {
		t.Errorf("expected late-yesterday event to show right after midnight, got %+v", previous)
	}
}

func TestSplitEvents_PopulatesAckedFlag(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	acked := mkEvent("ack", "Acked", now.Add(5*time.Minute), now.Add(30*time.Minute))
	notAcked := mkEvent("no-ack", "Clear", now.Add(10*time.Minute), now.Add(40*time.Minute))

	isAcked := func(id string, _ time.Time) bool { return id == "ack" }
	_, upcoming := splitEvents([]calendar.Event{acked, notAcked}, now, isAcked, nil)

	if len(upcoming) != 2 {
		t.Fatalf("expected 2 upcoming events, got %d", len(upcoming))
	}
	byID := map[string]eventDTO{}
	for _, e := range upcoming {
		byID[e.ID] = e
	}
	if !byID["ack"].Acked {
		t.Error("expected event 'ack' to be flagged Acked=true")
	}
	if byID["no-ack"].Acked {
		t.Error("expected event 'no-ack' to be flagged Acked=false")
	}
}

func TestSplitEvents_PopulatesOnlySelfResponseFlags(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	declined := mkEvent("declined", "Declined", now.Add(5*time.Minute), now.Add(30*time.Minute))
	declined.Attendees = []calendar.Attendee{{Self: true, ResponseStatus: "declined"}}
	otherDeclined := mkEvent("other", "Other declined", now.Add(10*time.Minute), now.Add(40*time.Minute))
	otherDeclined.Attendees = []calendar.Attendee{{ResponseStatus: "declined"}, {Self: true, ResponseStatus: "accepted"}}
	waiting := mkEvent("waiting", "Waiting", now.Add(15*time.Minute), now.Add(45*time.Minute))
	waiting.Attendees = []calendar.Attendee{{Self: true, ResponseStatus: "needsAction"}}

	_, upcoming := splitEvents([]calendar.Event{declined, otherDeclined, waiting}, now, nil, nil)
	byID := map[string]eventDTO{}
	for _, event := range upcoming {
		byID[event.ID] = event
	}
	if !byID["declined"].Declined {
		t.Fatal("self-declined event missing declined flag")
	}
	if byID["other"].Declined {
		t.Fatal("another attendee's decline marked the event declined")
	}
	if !byID["waiting"].AwaitingResponse {
		t.Fatal("self needsAction event missing awaiting-response flag")
	}
}

func TestSplitEvents_PassesStartTimeToAckLookup(t *testing.T) {
	// Verifies the ack lookup receives the parsed start time, not a zero value —
	// the ack key depends on it, so getting it wrong would silently fail.
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	start := now.Add(5 * time.Minute)
	e := mkEvent("evt", "Stamped", start, now.Add(30*time.Minute))

	var seenStart time.Time
	lookup := func(id string, st time.Time) bool {
		seenStart = st
		return false
	}
	_, _ = splitEvents([]calendar.Event{e}, now, lookup, nil)

	if !seenStart.Equal(start) {
		t.Errorf("expected lookup to receive start=%v, got %v", start, seenStart)
	}
}

func TestSplitEvents_SkipsEventsWithNoStartTime(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	events := []calendar.Event{
		{ID: "no-start", Summary: "Missing"},
		mkEvent("ok", "OK", now.Add(5*time.Minute), now.Add(30*time.Minute)),
	}

	previous, upcoming := splitEvents(events, now, nil, nil)
	if len(previous) != 0 {
		t.Errorf("expected no previous, got %+v", previous)
	}
	if len(upcoming) != 1 || upcoming[0].ID != "ok" {
		t.Errorf("expected only 'ok' upcoming, got %+v", upcoming)
	}
}

func TestSplitEvents_NilIsAckedIsSafe(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	e := mkEvent("evt", "OK", now.Add(5*time.Minute), now.Add(30*time.Minute))
	_, upcoming := splitEvents([]calendar.Event{e}, now, nil, nil)
	if len(upcoming) != 1 || upcoming[0].Acked {
		t.Errorf("expected single non-acked event, got %+v", upcoming)
	}
}

func TestTrayIconStatesAreDistinct22PixelPNGs(t *testing.T) {
	states := []trayIconState{trayHealthy, trayAuthAttention, trayAlert, trayAlertAlternate}
	encoded := make([][]byte, len(states))
	for i, state := range states {
		encoded[i] = makeIconPNG(state)
		img, err := png.Decode(bytes.NewReader(encoded[i]))
		if err != nil {
			t.Fatalf("state %d is not a PNG: %v", state, err)
		}
		if got := img.Bounds().Size(); got.X != 22 || got.Y != 22 {
			t.Fatalf("state %d dimensions = %v, want 22x22", state, got)
		}
		if _, _, _, alpha := img.At(0, 0).RGBA(); alpha != 0 {
			t.Errorf("state %d corner is opaque; want transparent padding", state)
		}
	}

	for i := range encoded {
		for j := i + 1; j < len(encoded); j++ {
			if bytes.Equal(encoded[i], encoded[j]) {
				t.Errorf("states %d and %d encoded identically", states[i], states[j])
			}
		}
	}
}

func TestRefreshTrayIconFollowsAuthStatusChanges(t *testing.T) {
	oldCfg, oldHealthy, oldAuth := cfg, healthyIcon, authIcon
	t.Cleanup(func() {
		cfg, healthyIcon, authIcon = oldCfg, oldHealthy, oldAuth
		mu.Lock()
		trayReady, alertActive, lastBaseIcon = false, false, nil
		mu.Unlock()
	})
	healthyIcon = makeTrayIcon(trayHealthy)
	authIcon = makeTrayIcon(trayAuthAttention)
	status := AuthStatus{HasToken: true, ExpiresAt: time.Now().Add(-time.Minute)}
	cfg = Config{AuthStatusFn: func() AuthStatus { return status }}
	shown := func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return lastBaseIcon
	}

	RefreshTrayIcon()
	if shown() != nil {
		t.Fatal("icon set before tray was ready")
	}

	mu.Lock()
	trayReady = true
	mu.Unlock()
	RefreshTrayIcon()
	if !bytes.Equal(shown(), authIcon) {
		t.Fatal("stale auth should show the auth-attention icon")
	}

	// A re-auth outside the tray/dashboard paths (e.g. at startup).
	status.ExpiresAt = time.Now().Add(time.Hour)
	RefreshTrayIcon()
	if !bytes.Equal(shown(), healthyIcon) {
		t.Fatal("fresh auth should show the healthy icon")
	}
}

func TestTrayIconGlyphsCarryStateWithoutColor(t *testing.T) {
	wantAt := func(state trayIconState, x, y int, want color.NRGBA) {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(makeIconPNG(state)))
		if err != nil {
			t.Fatal(err)
		}
		got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
		if got != want {
			t.Errorf("state %d pixel (%d,%d) = %#v, want %#v", state, x, y, got, want)
		}
	}

	white := color.NRGBA{R: 248, G: 250, B: 252, A: 255}
	red := color.NRGBA{R: 217, G: 45, B: 32, A: 255}
	wantAt(trayHealthy, 7, 12, white)        // rising stroke of the check
	wantAt(trayAuthAttention, 11, 11, white) // round head of the keyhole
	wantAt(trayAlert, 11, 10, white)         // exclamation stem
	wantAt(trayAlertAlternate, 11, 10, red)  // inverted exclamation stem
}

// withStubConfig swaps the package-level cfg for the duration of the test
// and restores it after. Allows exercising the HTTP handlers against fakes.
func withStubConfig(t *testing.T, c Config) {
	t.Helper()
	prev := cfg
	cfg = c
	t.Cleanup(func() { cfg = prev })
}

func TestHandleFavicon_MatchesHealthyTrayIcon(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/favicon.png", nil)
	w := httptest.NewRecorder()

	handleFavicon(w, req)

	if got := w.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("expected image/png content type, got %q", got)
	}
	if !bytes.Equal(w.Body.Bytes(), makeIconPNG(trayHealthy)) {
		t.Fatal("favicon does not match the healthy tray icon")
	}
	if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
		t.Fatalf("favicon is not a valid PNG: %v", err)
	}
}

func TestIndexHTML_DeclaresFavicon(t *testing.T) {
	if !strings.Contains(indexHTML, `<link rel="icon" type="image/png" href="/favicon.png">`) {
		t.Fatal("index HTML does not declare the favicon")
	}
}

func TestHandleIndex_RequestsCalendarRefresh(t *testing.T) {
	called := false
	withStubConfig(t, Config{RefreshFn: func() { called = true }})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	handleIndex(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !called {
		t.Fatal("expected loading the dashboard to request a calendar refresh")
	}
}

func TestHandleIndex_NonDashboardPathDoesNotRequestCalendarRefresh(t *testing.T) {
	called := false
	withStubConfig(t, Config{RefreshFn: func() { called = true }})
	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	w := httptest.NewRecorder()

	handleIndex(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
	if called {
		t.Fatal("unexpected calendar refresh for a missing page")
	}
}

func TestHandleState_DoesNotRequestCalendarRefresh(t *testing.T) {
	called := false
	withStubConfig(t, Config{RefreshFn: func() { called = true }})
	req := httptest.NewRequest(http.MethodGet, "/state", nil)
	w := httptest.NewRecorder()

	handleState(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if called {
		t.Fatal("automatic state polling unexpectedly requested a calendar refresh")
	}
}

func TestHandleEventAck_CallsAckFunc(t *testing.T) {
	var gotID string
	var gotStart time.Time
	withStubConfig(t, Config{
		AckEventFn: func(id string, st time.Time) error {
			gotID, gotStart = id, st
			return nil
		},
	})

	start := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	req := httptest.NewRequest(http.MethodPost, "/ack-event?eventId=evt1&startTime="+start.Format(time.RFC3339), nil)
	w := httptest.NewRecorder()

	handleEventAck(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d (%s)", w.Code, w.Body.String())
	}
	if gotID != "evt1" {
		t.Errorf("expected eventId=evt1, got %q", gotID)
	}
	if !gotStart.Equal(start) {
		t.Errorf("expected startTime %v, got %v", start, gotStart)
	}
}

func TestHandleEventUnack_CallsUnackFunc(t *testing.T) {
	called := false
	withStubConfig(t, Config{
		UnackEventFn: func(id string, st time.Time) error {
			called = true
			return nil
		},
	})

	start := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	req := httptest.NewRequest(http.MethodPost, "/unack-event?eventId=evt1&startTime="+start.Format(time.RFC3339), nil)
	w := httptest.NewRecorder()

	handleEventUnack(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d", w.Code)
	}
	if !called {
		t.Error("expected UnackEventFn to be called")
	}
}

func TestHandleEventAck_RejectsNonPost(t *testing.T) {
	withStubConfig(t, Config{AckEventFn: func(string, time.Time) error { return nil }})
	req := httptest.NewRequest(http.MethodGet, "/ack-event?eventId=evt1&startTime=2026-04-20T12:00:00Z", nil)
	w := httptest.NewRecorder()
	handleEventAck(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", w.Code)
	}
}

func TestHandleEventAck_RejectsMissingParams(t *testing.T) {
	withStubConfig(t, Config{AckEventFn: func(string, time.Time) error { return nil }})
	req := httptest.NewRequest(http.MethodPost, "/ack-event?eventId=evt1", nil)
	w := httptest.NewRecorder()
	handleEventAck(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing startTime, got %d", w.Code)
	}
}

func TestHandleEventAck_RejectsBadStartTime(t *testing.T) {
	withStubConfig(t, Config{AckEventFn: func(string, time.Time) error { return nil }})
	req := httptest.NewRequest(http.MethodPost, "/ack-event?eventId=evt1&startTime=not-a-time", nil)
	w := httptest.NewRecorder()
	handleEventAck(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid startTime, got %d", w.Code)
	}
}

func TestHandleReminderAck_PassesAllArgs(t *testing.T) {
	var gotID, gotRemID string
	var gotStart time.Time
	withStubConfig(t, Config{
		AckReminderFn: func(id string, st time.Time, rid string) error {
			gotID, gotStart, gotRemID = id, st, rid
			return nil
		},
	})

	start := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	req := httptest.NewRequest(http.MethodPost,
		"/ack-reminder?eventId=evt1&startTime="+start.Format(time.RFC3339)+"&reminderId=10m", nil)
	w := httptest.NewRecorder()
	handleReminderAck(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d (%s)", w.Code, w.Body.String())
	}
	if gotID != "evt1" || gotRemID != "10m" || !gotStart.Equal(start) {
		t.Errorf("unexpected args: id=%q rid=%q start=%v", gotID, gotRemID, gotStart)
	}
}

func TestHandleReminderUnack_CallsUnackFunc(t *testing.T) {
	called := false
	withStubConfig(t, Config{
		UnackReminderFn: func(id string, st time.Time, rid string) error {
			called = true
			return nil
		},
	})

	start := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	req := httptest.NewRequest(http.MethodPost,
		"/unack-reminder?eventId=evt1&startTime="+start.Format(time.RFC3339)+"&reminderId=global", nil)
	w := httptest.NewRecorder()
	handleReminderUnack(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", w.Code)
	}
	if !called {
		t.Error("expected UnackReminderFn to be called")
	}
}

func TestHandleReminderAck_RejectsMissingReminderId(t *testing.T) {
	withStubConfig(t, Config{AckReminderFn: func(string, time.Time, string) error { return nil }})
	req := httptest.NewRequest(http.MethodPost,
		"/ack-reminder?eventId=evt1&startTime=2026-04-20T12:00:00Z", nil)
	w := httptest.NewRecorder()
	handleReminderAck(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing reminderId, got %d", w.Code)
	}
}

func TestHandleReminderAck_RejectsNonPost(t *testing.T) {
	withStubConfig(t, Config{AckReminderFn: func(string, time.Time, string) error { return nil }})
	req := httptest.NewRequest(http.MethodGet,
		"/ack-reminder?eventId=evt1&startTime=2026-04-20T12:00:00Z&reminderId=global", nil)
	w := httptest.NewRecorder()
	handleReminderAck(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", w.Code)
	}
}

func TestSplitEvents_PopulatesReminders(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	e := mkEvent("evt1", "Has Reminders", now.Add(5*time.Minute), now.Add(30*time.Minute))

	remindersFn := func(_ calendar.Event, _ time.Time) []Reminder {
		return []Reminder{
			{ID: "10m", Label: "10 min before", Acked: true},
			{ID: "global", Label: "5 min before (default)", Acked: false},
		}
	}
	_, upcoming := splitEvents([]calendar.Event{e}, now, nil, remindersFn)
	if len(upcoming) != 1 {
		t.Fatalf("expected 1 upcoming, got %d", len(upcoming))
	}
	if len(upcoming[0].Reminders) != 2 {
		t.Fatalf("expected 2 reminders, got %d", len(upcoming[0].Reminders))
	}
	if upcoming[0].Reminders[0].ID != "10m" || !upcoming[0].Reminders[0].Acked {
		t.Errorf("expected first reminder id=10m acked=true, got %+v", upcoming[0].Reminders[0])
	}
	if upcoming[0].Reminders[1].ID != "global" || upcoming[0].Reminders[1].Acked {
		t.Errorf("expected second reminder id=global acked=false, got %+v", upcoming[0].Reminders[1])
	}
}

func TestRefreshEndpointGuardsAndQueues(t *testing.T) {
	for _, tc := range []struct {
		name, method, host, origin string
		enabled                    bool
		code                       int
	}{
		{"refresh", "POST", "127.0.0.1:8080", "http://127.0.0.1:8080", true, 202},
		{"method", "GET", "127.0.0.1:8080", "", true, 405},
		{"foreign origin", "POST", "127.0.0.1:8080", "https://example.com", true, 403},
		{"foreign host", "POST", "example.com", "", true, 403},
		{"disabled", "POST", "127.0.0.1:8080", "", false, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			config := Config{Port: 8080}
			if tc.enabled {
				config.RefreshFn = func() { called = true }
			}
			withStubConfig(t, config)
			req := httptest.NewRequest(tc.method, "http://"+tc.host+"/refresh", nil)
			req.Header.Set("Origin", tc.origin)
			response := httptest.NewRecorder()
			guardLocal(handleRefresh)(response, req)
			if response.Code != tc.code || called != (tc.code == 202) {
				t.Fatalf("code=%d, called=%v", response.Code, called)
			}
		})
	}
}

func TestAlertUnansweredPreferenceEndpoint(t *testing.T) {
	var got bool
	called := false
	withStubConfig(t, Config{SetAlertUnansweredInvitationsFn: func(enabled bool) error {
		called = true
		got = enabled
		return nil
	}})
	response := httptest.NewRecorder()
	handleAlertUnansweredPreference(response, httptest.NewRequest(http.MethodPost, "/preferences/alert-unanswered?enabled=false", nil))
	if response.Code != http.StatusNoContent || !called || got {
		t.Fatalf("code=%d, called=%v, saved=%v", response.Code, called, got)
	}
}

func TestStateIncludesAlertUnansweredPreference(t *testing.T) {
	withStubConfig(t, Config{AlertUnansweredInvitationsFn: func() bool { return false }})
	response := httptest.NewRecorder()
	handleState(response, httptest.NewRequest(http.MethodGet, "/state", nil))
	var state stateDTO
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Preferences == nil || state.Preferences.AlertUnansweredInvitations {
		t.Fatalf("preferences DTO = %+v", state.Preferences)
	}
}

func TestIndexHTMLRendersDeclinedAndUnansweredControls(t *testing.T) {
	for _, fragment := range []string{"declined-badge", "AWAITING RESPONSE", "Alert for unanswered invitations", "/preferences/alert-unanswered"} {
		if !strings.Contains(indexHTML, fragment) {
			t.Errorf("index HTML missing %q", fragment)
		}
	}
}

func TestStateIncludesBackendFetchOutcome(t *testing.T) {
	completed := time.Now().UTC().Truncate(time.Second)
	withStubConfig(t, Config{
		EventsFn:  func() []calendar.Event { return nil },
		RefreshFn: func() {},
		FetchStatusFn: func() FetchStatus {
			return FetchStatus{
				State: "partial", Reason: "after re-auth", LastSuccessAt: completed.Add(-time.Minute),
				PollResult: calendar.PollResult{CompletedAt: completed, Received: 12, Included: 9, Error: "team unavailable", Calendars: []calendar.CalendarResult{{Name: "Work", Received: 12}, {Name: "Team", Error: "unavailable"}}},
			}
		},
	})
	response := httptest.NewRecorder()
	handleState(response, httptest.NewRequest("GET", "/state", nil))
	var state stateDTO
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Fetch == nil || state.Fetch.State != "partial" || state.Fetch.Received != 12 || state.Fetch.Included != 9 || !state.Fetch.CanRefresh || !state.Fetch.CompletedAt.Equal(completed) || len(state.Fetch.Calendars) != 2 {
		t.Fatalf("fetch DTO = %+v", state.Fetch)
	}
}

func TestHandleSnooze(t *testing.T) {
	setActive := func() chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		done := make(chan struct{})
		active = &ReminderInfo{ReminderID: "global"}
		activeDone = done
		activeResult = AlertResult{}
		return done
	}
	t.Cleanup(func() {
		mu.Lock()
		active, activeDone, activeResult = nil, nil, AlertResult{}
		mu.Unlock()
	})

	for _, tc := range []struct {
		name, query string
		want        int
	}{
		{"missing minutes", "id=global", http.StatusBadRequest},
		{"zero", "id=global&minutes=0", http.StatusBadRequest},
		{"fraction", "id=global&minutes=1.5", http.StatusBadRequest},
		{"too long", "id=global&minutes=1441", http.StatusBadRequest},
		{"wrong id", "id=10m&minutes=5", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setActive()
			rec := httptest.NewRecorder()
			handleSnooze(rec, httptest.NewRequest(http.MethodPost, "/snooze?"+tc.query, nil))
			if rec.Code != tc.want {
				t.Fatalf("got %d, want %d", rec.Code, tc.want)
			}
		})
	}

	done := setActive()
	rec := httptest.NewRecorder()
	handleSnooze(rec, httptest.NewRequest(http.MethodPost, "/snooze?id=global&minutes=10", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204", rec.Code)
	}
	select {
	case <-done:
	default:
		t.Fatal("snooze did not dismiss the alert")
	}
	mu.Lock()
	got := activeResult.Snooze
	mu.Unlock()
	if got != 10*time.Minute {
		t.Fatalf("got snooze %v, want 10m", got)
	}

	// A plain ack records no snooze.
	done = setActive()
	rec = httptest.NewRecorder()
	handleAck(rec, httptest.NewRequest(http.MethodPost, "/ack?id=global", nil))
	<-done
	if activeResult.Snooze != 0 {
		t.Fatalf("ack should not snooze, got %v", activeResult.Snooze)
	}
}
