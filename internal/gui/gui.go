package gui

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"fyne.io/systray"
	"github.com/gigurra/oh-shit-meeting/internal/calendar"
	"github.com/gigurra/oh-shit-meeting/internal/sound"
)

type Config struct {
	Port     int
	EventsFn func() []calendar.Event

	// RefreshFn requests a fresh calendar poll. It is called when the user
	// loads or reloads the dashboard document and must not block the HTTP
	// handler. May be nil when no calendar backend is configured.
	RefreshFn       func()
	IsEventAckedFn  func(eventID string, startTime time.Time) bool
	AckEventFn      func(eventID string, startTime time.Time) error
	UnackEventFn    func(eventID string, startTime time.Time) error
	RemindersFn     func(event calendar.Event, startTime time.Time) []Reminder
	AckReminderFn   func(eventID string, startTime time.Time, reminderID string) error
	UnackReminderFn func(eventID string, startTime time.Time, reminderID string) error
	// SnoozedUntilFn reports when an event occurrence's snooze ends (zero if
	// not snoozed) so the dashboard can show it. May be nil.
	SnoozedUntilFn func(eventID string, startTime time.Time) time.Time
	// AuthStatusFn is called whenever the dashboard or tray needs to know
	// whether browser auth is current. May be nil (tray stays healthy).
	AuthStatusFn  func() AuthStatus
	FetchStatusFn func() FetchStatus
	// AlertUnansweredInvitationsFn and its setter expose the persistent alert
	// preference to the dashboard. Both may be nil to hide the control.
	AlertUnansweredInvitationsFn    func() bool
	SetAlertUnansweredInvitationsFn func(bool) error
	// ReAuthFn triggers the OAuth2 browser flow. May be nil to disable the
	// re-auth button and tray menu item.
	ReAuthFn func() error
}

// AuthStatus describes the state of stored Google credentials. It's a thin
// pass-through DTO so the gui package doesn't need to import the calendar
// package's TokenStatus directly.
type AuthStatus struct {
	HasToken        bool
	HasCredentials  bool
	AuthenticatedAt time.Time
	// ExpiresAt is when the stored auth crosses the "needs browser re-auth"
	// threshold (AuthenticatedAt + MaxAge). Zero if AuthenticatedAt is zero.
	ExpiresAt time.Time
	MaxAge    time.Duration
}

// FetchStatus separates credential health from the result of actual calendar IO.
// Timestamps describe this process; a restart starts with no known successful fetch.
type FetchStatus struct {
	calendar.PollResult
	State         string    `json:"state"`
	Reason        string    `json:"reason"`
	LastSuccessAt time.Time `json:"lastSuccessAt"`
	CanRefresh    bool      `json:"canRefresh"`
}

// NeedsAttention is true when the tray should show the auth-attention icon: there's
// no token at all, or the stored token has aged past ExpiresAt.
func (s AuthStatus) NeedsAttention() bool {
	if !s.HasToken {
		return true
	}
	if s.ExpiresAt.IsZero() {
		return false
	}
	return time.Now().After(s.ExpiresAt)
}

// Reminder mirrors reminder.ReminderState for the gui layer (kept here so
// callers can wire up Config without importing the reminder package types
// into HTTP handlers).
type Reminder struct {
	ID    string
	Label string
	Acked bool
}

type ReminderInfo struct {
	Summary        string
	StartTime      time.Time
	EndTime        time.Time
	TimeUntil      time.Duration
	ReminderID     string
	Sound          string
	Location       string
	OrganizerName  string
	OrganizerEmail string
	Fullscreen     bool
	Calendar       string
	Description    string
	HangoutLink    string
	HtmlLink       string
	Attendees      []Attendee
}

type Attendee struct {
	Email          string
	DisplayName    string
	ResponseStatus string
	Self           bool
	Organizer      bool
}

// AlertResult says how the user dismissed an alert. Snooze is zero for a
// plain acknowledge.
type AlertResult struct {
	Snooze time.Duration
}

// MaxSnooze caps custom snooze lengths so a typo can't silence an event for days.
const MaxSnooze = 24 * time.Hour

var (
	mu           sync.Mutex
	active       *ReminderInfo
	activeDone   chan struct{}
	activeResult AlertResult
	cfg          Config
	healthyIcon  []byte
	authIcon     []byte
	alertIcon    []byte
	alertAltIcon []byte
	faviconIcon  = makeIconPNG(trayHealthy)
	alertActive  bool // protected by mu; true while an alert is flashing
	trayReady    bool // protected by mu; true once systray has called onReady
	lastBaseIcon []byte
)

type trayIconState uint8

const (
	trayHealthy trayIconState = iota
	trayAuthAttention
	trayAlert
	trayAlertAlternate
)

// Init prepares icons and starts the local HTTP server.
// Safe to call once before Run.
func Init(c Config) error {
	cfg = c
	healthyIcon = makeTrayIcon(trayHealthy)
	authIcon = makeTrayIcon(trayAuthAttention)
	alertIcon = makeTrayIcon(trayAlert)
	alertAltIcon = makeTrayIcon(trayAlertAlternate)

	mux := http.NewServeMux()
	mux.HandleFunc("/", guardLocal(handleIndex))
	mux.HandleFunc("/favicon.png", guardLocal(handleFavicon))
	mux.HandleFunc("/state", guardLocal(handleState))
	mux.HandleFunc("/ack", guardLocal(handleAck))
	mux.HandleFunc("/snooze", guardLocal(handleSnooze))
	mux.HandleFunc("/ack-event", guardLocal(handleEventAck))
	mux.HandleFunc("/unack-event", guardLocal(handleEventUnack))
	mux.HandleFunc("/ack-reminder", guardLocal(handleReminderAck))
	mux.HandleFunc("/unack-reminder", guardLocal(handleReminderUnack))
	mux.HandleFunc("/reauth", guardLocal(handleReAuth))
	mux.HandleFunc("/refresh", guardLocal(handleRefresh))
	mux.HandleFunc("/preferences/alert-unanswered", guardLocal(handleAlertUnansweredPreference))

	addr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("bind %s: %w", addr, err)
	}
	slog.Info("dashboard listening", "url", "http://"+addr)
	go func() {
		if err := http.Serve(ln, mux); err != nil {
			slog.Error("http serve failed", "error", err)
		}
	}()
	return nil
}

// Run blocks on the systray main loop. Must be called from the main goroutine.
func Run() {
	systray.Run(onReady, func() {})
}

func onReady() {
	mu.Lock()
	trayReady = true
	mu.Unlock()
	refreshBaseIcon()
	systray.SetTitle("")
	systray.SetTooltip("oh-shit-meeting — " + dashURL())

	mTitle := systray.AddMenuItem("oh-shit-meeting", "")
	mTitle.Disable()
	systray.AddSeparator()
	mOpen := systray.AddMenuItem("Open dashboard", dashURL())
	mReAuth := systray.AddMenuItem("Re-authenticate", "Re-run the Google OAuth browser flow")
	if cfg.ReAuthFn == nil {
		mReAuth.Disable()
	}
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Quit oh-shit-meeting")

	// Refresh the tray icon periodically so it shows auth attention when stored
	// auth ages past the threshold without any other event nudging it.
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for range t.C {
			refreshBaseIcon()
		}
	}()

	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				if err := openBrowser(dashURL()); err != nil {
					slog.Warn("failed to open browser", "error", err)
				}
			case <-mReAuth.ClickedCh:
				go runReAuth("tray")
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}

// runReAuth invokes cfg.ReAuthFn off the systray click goroutine so it can
// block on the browser flow without freezing the menu. Refreshes the tray
// icon when done so healthy/auth-attention reflects the new state.
func runReAuth(source string) {
	if cfg.ReAuthFn == nil {
		slog.Warn("re-auth requested but ReAuthFn not configured", "source", source)
		return
	}
	slog.Info("re-auth triggered", "source", source)
	if err := cfg.ReAuthFn(); err != nil {
		slog.Error("re-auth failed", "source", source, "error", err)
	} else {
		slog.Info("re-auth succeeded", "source", source)
	}
	refreshBaseIcon()
}

// currentBaseIcon picks the tray icon that should be shown when no alert
// is firing. Amber keyhole when auth needs attention, neutral check otherwise.
func currentBaseIcon() []byte {
	if cfg.AuthStatusFn != nil {
		if cfg.AuthStatusFn().NeedsAttention() {
			return authIcon
		}
	}
	return healthyIcon
}

// RefreshTrayIcon re-evaluates auth state and updates the tray icon. Callers
// that change credentials outside the tray/dashboard re-auth paths (startup
// stale-token re-auth, re-auth after a 401) use it so the icon doesn't lag
// behind until the next periodic refresh. Safe to call from any goroutine,
// including before the tray is ready.
func RefreshTrayIcon() {
	refreshBaseIcon()
}

// refreshBaseIcon updates the tray icon to the base (non-flashing) state if
// no alert is currently flashing. Safe to call from any goroutine.
func refreshBaseIcon() {
	icon := currentBaseIcon()
	mu.Lock()
	defer mu.Unlock()
	if !trayReady || alertActive {
		return
	}
	if !bytes.Equal(icon, lastBaseIcon) {
		slog.Info("tray icon state changed", "authAttention", bytes.Equal(icon, authIcon))
	}
	lastBaseIcon = icon
	systray.SetIcon(icon)
}

func dashURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/", cfg.Port)
}

// ShowPopupBlocking sets the active alert, pops the dashboard to front, and
// blocks until /ack or /snooze is called for this reminder.
func ShowPopupBlocking(info ReminderInfo) AlertResult {
	done := make(chan struct{})
	mu.Lock()
	active = &info
	activeDone = done
	activeResult = AlertResult{}
	mu.Unlock()

	sound.StartLoop(info.Sound)
	go flashTray(done)
	if err := openBrowser(dashURL()); err != nil {
		slog.Warn("failed to open browser", "error", err)
	}

	<-done
	sound.StopLoop()

	mu.Lock()
	result := activeResult
	active = nil
	activeDone = nil
	mu.Unlock()

	// Let UI settle before a potential next alert
	time.Sleep(100 * time.Millisecond)
	return result
}

func flashTray(done <-chan struct{}) {
	mu.Lock()
	alertActive = true
	mu.Unlock()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	alternate := false
	for {
		select {
		case <-done:
			mu.Lock()
			alertActive = false
			mu.Unlock()
			refreshBaseIcon()
			return
		case <-ticker.C:
			if alternate {
				systray.SetIcon(alertAltIcon)
			} else {
				systray.SetIcon(alertIcon)
			}
			alternate = !alternate
		}
	}
}

// ---------------- HTTP handlers ----------------

type alertDTO struct {
	Summary        string        `json:"summary"`
	StartTime      time.Time     `json:"startTime"`
	EndTime        time.Time     `json:"endTime,omitempty"`
	ReminderID     string        `json:"reminderId"`
	Location       string        `json:"location,omitempty"`
	OrganizerName  string        `json:"organizerName,omitempty"`
	OrganizerEmail string        `json:"organizerEmail,omitempty"`
	Fullscreen     bool          `json:"fullscreen"`
	Calendar       string        `json:"calendar,omitempty"`
	Description    string        `json:"description,omitempty"`
	HangoutLink    string        `json:"hangoutLink,omitempty"`
	HtmlLink       string        `json:"htmlLink,omitempty"`
	Attendees      []attendeeDTO `json:"attendees,omitempty"`
}

type eventDTO struct {
	ID               string        `json:"id"`
	Summary          string        `json:"summary"`
	StartTime        time.Time     `json:"startTime"`
	EndTime          time.Time     `json:"endTime,omitempty"`
	Location         string        `json:"location,omitempty"`
	Organizer        string        `json:"organizer,omitempty"`
	Calendar         string        `json:"calendar,omitempty"`
	Description      string        `json:"description,omitempty"`
	HangoutLink      string        `json:"hangoutLink,omitempty"`
	HtmlLink         string        `json:"htmlLink,omitempty"`
	Attendees        []attendeeDTO `json:"attendees,omitempty"`
	Status           string        `json:"status,omitempty"`
	Acked            bool          `json:"acked,omitempty"`
	SnoozedUntil     *time.Time    `json:"snoozedUntil,omitempty"`
	Declined         bool          `json:"declined,omitempty"`
	AwaitingResponse bool          `json:"awaitingResponse,omitempty"`
	Reminders        []reminderDTO `json:"reminders,omitempty"`
}

type reminderDTO struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Acked bool   `json:"acked"`
}

type attendeeDTO struct {
	Email          string `json:"email,omitempty"`
	DisplayName    string `json:"displayName,omitempty"`
	ResponseStatus string `json:"responseStatus,omitempty"`
	Self           bool   `json:"self,omitempty"`
	Organizer      bool   `json:"organizer,omitempty"`
}

type stateDTO struct {
	Alert       *alertDTO       `json:"alert,omitempty"`
	Previous    []eventDTO      `json:"previous"`
	Upcoming    []eventDTO      `json:"upcoming"`
	Now         time.Time       `json:"now"`
	Auth        *authDTO        `json:"auth,omitempty"`
	Fetch       *FetchStatus    `json:"fetch,omitempty"`
	Preferences *preferencesDTO `json:"preferences,omitempty"`
}

type preferencesDTO struct {
	AlertUnansweredInvitations bool `json:"alertUnansweredInvitations"`
}

type authDTO struct {
	HasToken        bool      `json:"hasToken"`
	HasCredentials  bool      `json:"hasCredentials"`
	AuthenticatedAt time.Time `json:"authenticatedAt,omitempty"`
	ExpiresAt       time.Time `json:"expiresAt,omitempty"`
	MaxAgeSeconds   int64     `json:"maxAgeSeconds"`
	NeedsAttention  bool      `json:"needsAttention"`
	CanReAuth       bool      `json:"canReAuth"`
}

// guardLocal rejects requests with a non-loopback Host header (blocking
// DNS-rebinding attacks) and requires a same-origin Origin header for
// state-changing methods (blocking cross-origin POSTs to /ack).
func guardLocal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		switch host {
		case "127.0.0.1", "::1", "localhost":
			// ok
		default:
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		// Non-idempotent methods must come from our own origin (or no origin,
		// which includes direct CLI/curl invocations).
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin := r.Header.Get("Origin"); origin != "" {
				if !isOwnOrigin(origin) {
					http.Error(w, "cross-origin forbidden", http.StatusForbidden)
					return
				}
			}
		}
		next(w, r)
	}
}

func isOwnOrigin(origin string) bool {
	origin = strings.TrimSuffix(origin, "/")
	for _, host := range []string{"127.0.0.1", "[::1]", "localhost"} {
		if origin == fmt.Sprintf("http://%s:%d", host, cfg.Port) {
			return true
		}
	}
	return false
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && cfg.RefreshFn != nil {
		cfg.RefreshFn()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}

func handleFavicon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(faviconIcon)
}

func handleState(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	var al *alertDTO
	if active != nil {
		attendees := make([]attendeeDTO, 0, len(active.Attendees))
		for _, a := range active.Attendees {
			attendees = append(attendees, attendeeDTO{
				Email:          a.Email,
				DisplayName:    a.DisplayName,
				ResponseStatus: a.ResponseStatus,
				Self:           a.Self,
				Organizer:      a.Organizer,
			})
		}
		al = &alertDTO{
			Summary:        active.Summary,
			StartTime:      active.StartTime,
			EndTime:        active.EndTime,
			ReminderID:     active.ReminderID,
			Location:       active.Location,
			OrganizerName:  active.OrganizerName,
			OrganizerEmail: active.OrganizerEmail,
			Fullscreen:     active.Fullscreen,
			Calendar:       active.Calendar,
			Description:    active.Description,
			HangoutLink:    active.HangoutLink,
			HtmlLink:       active.HtmlLink,
			Attendees:      attendees,
		}
	}
	mu.Unlock()

	previous, upcoming := visibleEvents()
	resp := stateDTO{
		Alert:       al,
		Previous:    previous,
		Upcoming:    upcoming,
		Now:         time.Now(),
		Auth:        buildAuthDTO(),
		Fetch:       buildFetchDTO(),
		Preferences: buildPreferencesDTO(),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func buildPreferencesDTO() *preferencesDTO {
	if cfg.AlertUnansweredInvitationsFn == nil {
		return nil
	}
	return &preferencesDTO{AlertUnansweredInvitations: cfg.AlertUnansweredInvitationsFn()}
}

func buildFetchDTO() *FetchStatus {
	if cfg.FetchStatusFn == nil {
		return nil
	}
	status := cfg.FetchStatusFn()
	status.CanRefresh = cfg.RefreshFn != nil
	return &status
}

func handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if cfg.RefreshFn == nil {
		http.Error(w, "refresh not configured", http.StatusServiceUnavailable)
		return
	}
	cfg.RefreshFn()
	w.WriteHeader(http.StatusAccepted)
}

func handleAlertUnansweredPreference(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if cfg.SetAlertUnansweredInvitationsFn == nil {
		http.Error(w, "preference not configured", http.StatusServiceUnavailable)
		return
	}
	enabled, err := strconv.ParseBool(r.URL.Query().Get("enabled"))
	if err != nil {
		http.Error(w, "invalid enabled value", http.StatusBadRequest)
		return
	}
	if err := cfg.SetAlertUnansweredInvitationsFn(enabled); err != nil {
		slog.Error("failed to save unanswered invitation preference", "error", err)
		http.Error(w, "failed to save preference", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func buildAuthDTO() *authDTO {
	if cfg.AuthStatusFn == nil {
		return nil
	}
	s := cfg.AuthStatusFn()
	return &authDTO{
		HasToken:        s.HasToken,
		HasCredentials:  s.HasCredentials,
		AuthenticatedAt: s.AuthenticatedAt,
		ExpiresAt:       s.ExpiresAt,
		MaxAgeSeconds:   int64(s.MaxAge / time.Second),
		NeedsAttention:  s.NeedsAttention(),
		CanReAuth:       cfg.ReAuthFn != nil,
	}
}

// handleReAuth kicks off the OAuth2 browser flow. Returns immediately so the
// dashboard stays responsive — the caller polls /state to see when auth comes
// back fresh.
func handleReAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if cfg.ReAuthFn == nil {
		http.Error(w, "re-auth not configured", http.StatusServiceUnavailable)
		return
	}
	go runReAuth("dashboard")
	w.WriteHeader(http.StatusAccepted)
}

func handleAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	dismissActive(w, id, AlertResult{})
}

// handleSnooze dismisses the active alert for ?minutes=N; the caller decides
// when to alert again.
func handleSnooze(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	minutes, err := strconv.Atoi(r.URL.Query().Get("minutes"))
	d := time.Duration(minutes) * time.Minute
	if err != nil || minutes < 1 || d > MaxSnooze {
		http.Error(w, fmt.Sprintf("minutes must be a whole number from 1 to %d", int(MaxSnooze/time.Minute)), http.StatusBadRequest)
		return
	}
	dismissActive(w, id, AlertResult{Snooze: d})
}

func dismissActive(w http.ResponseWriter, id string, result AlertResult) {
	mu.Lock()
	defer mu.Unlock()
	if active == nil || activeDone == nil {
		http.Error(w, "no active alert", http.StatusConflict)
		return
	}
	if id != active.ReminderID {
		http.Error(w, "alert id mismatch", http.StatusConflict)
		return
	}
	activeResult = result
	close(activeDone)
	activeDone = nil
	w.WriteHeader(http.StatusNoContent)
}

func handleEventAck(w http.ResponseWriter, r *http.Request) {
	handleEventAckChange(w, r, cfg.AckEventFn, "ack")
}

func handleEventUnack(w http.ResponseWriter, r *http.Request) {
	handleEventAckChange(w, r, cfg.UnackEventFn, "unack")
}

func handleReminderAck(w http.ResponseWriter, r *http.Request) {
	handleReminderAckChange(w, r, cfg.AckReminderFn, "ack")
}

func handleReminderUnack(w http.ResponseWriter, r *http.Request) {
	handleReminderAckChange(w, r, cfg.UnackReminderFn, "unack")
}

func handleReminderAckChange(w http.ResponseWriter, r *http.Request, fn func(string, time.Time, string) error, label string) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if fn == nil {
		http.Error(w, label+" not configured", http.StatusInternalServerError)
		return
	}
	eventID := r.URL.Query().Get("eventId")
	startStr := r.URL.Query().Get("startTime")
	reminderID := r.URL.Query().Get("reminderId")
	if eventID == "" || startStr == "" || reminderID == "" {
		http.Error(w, "missing eventId, startTime, or reminderId", http.StatusBadRequest)
		return
	}
	st, err := time.Parse(time.RFC3339, startStr)
	if err != nil {
		http.Error(w, "invalid startTime", http.StatusBadRequest)
		return
	}
	if err := fn(eventID, st, reminderID); err != nil {
		slog.Error("reminder "+label+" failed", "error", err, "eventId", eventID, "reminderId", reminderID)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func handleEventAckChange(w http.ResponseWriter, r *http.Request, fn func(string, time.Time) error, label string) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if fn == nil {
		http.Error(w, label+" not configured", http.StatusInternalServerError)
		return
	}
	eventID := r.URL.Query().Get("eventId")
	startStr := r.URL.Query().Get("startTime")
	if eventID == "" || startStr == "" {
		http.Error(w, "missing eventId or startTime", http.StatusBadRequest)
		return
	}
	st, err := time.Parse(time.RFC3339, startStr)
	if err != nil {
		http.Error(w, "invalid startTime", http.StatusBadRequest)
		return
	}
	if err := fn(eventID, st); err != nil {
		slog.Error("event "+label+" failed", "error", err, "eventId", eventID)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// visibleEvents splits the current event list into past (within the last hour)
// and future events. Both lists are used by the dashboard.
func visibleEvents() (previous, upcoming []eventDTO) {
	if cfg.EventsFn == nil {
		return nil, nil
	}
	now := time.Now()
	previous, upcoming = splitEvents(cfg.EventsFn(), now, cfg.IsEventAckedFn, cfg.RemindersFn)
	if cfg.SnoozedUntilFn != nil {
		for _, list := range [][]eventDTO{previous, upcoming} {
			for i := range list {
				if until := cfg.SnoozedUntilFn(list[i].ID, list[i].StartTime); until.After(now) {
					list[i].SnoozedUntil = &until
				}
			}
		}
	}
	return previous, upcoming
}

// splitEvents is the pure, testable core of visibleEvents. It keeps events
// whose start falls in the window [lookback, ∞) and splits them around now.
// Lookback is the earlier of (now - 1h) and start-of-today, so mid-afternoon
// reloads still show the morning's events.
// isAcked and remindersFn may be nil.
func splitEvents(events []calendar.Event, now time.Time, isAcked func(string, time.Time) bool, remindersFn func(calendar.Event, time.Time) []Reminder) (previous, upcoming []eventDTO) {
	lookback := calendar.LookbackStart(now, 1*time.Hour)
	previous = make([]eventDTO, 0)
	upcoming = make([]eventDTO, 0)
	for _, e := range events {
		if e.Start.DateTime == "" {
			continue
		}
		st, err := time.Parse(time.RFC3339, e.Start.DateTime)
		if err != nil {
			continue
		}
		if st.Before(lookback) {
			continue
		}
		dto := toEventDTO(e, st)
		if isAcked != nil {
			dto.Acked = isAcked(e.ID, st)
		}
		if remindersFn != nil {
			rs := remindersFn(e, st)
			rems := make([]reminderDTO, 0, len(rs))
			for _, r := range rs {
				rems = append(rems, reminderDTO{ID: r.ID, Label: r.Label, Acked: r.Acked})
			}
			dto.Reminders = rems
		}
		if st.Before(now) {
			previous = append(previous, dto)
		} else {
			upcoming = append(upcoming, dto)
		}
	}
	return previous, upcoming
}

func toEventDTO(e calendar.Event, st time.Time) eventDTO {
	org := e.Organizer.DisplayName
	if org == "" {
		org = e.Organizer.Email
	}
	var end time.Time
	if e.End.DateTime != "" {
		end, _ = time.Parse(time.RFC3339, e.End.DateTime)
	}
	attendees := make([]attendeeDTO, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		attendees = append(attendees, attendeeDTO{
			Email:          a.Email,
			DisplayName:    a.DisplayName,
			ResponseStatus: a.ResponseStatus,
			Self:           a.Self,
			Organizer:      a.Organizer,
		})
	}
	return eventDTO{
		ID:               e.ID,
		Summary:          e.Summary,
		StartTime:        st,
		EndTime:          end,
		Location:         e.Location,
		Organizer:        org,
		Calendar:         e.Calendar,
		Description:      e.Description,
		HangoutLink:      e.HangoutLink,
		HtmlLink:         e.HtmlLink,
		Attendees:        attendees,
		Status:           e.Status,
		Declined:         e.IsDeclinedBySelf(),
		AwaitingResponse: e.IsAwaitingSelfResponse(),
	}
}

// ---------------- helpers ----------------

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

// makeTrayIcon returns platform-appropriate icon bytes: ICO on Windows
// (which Shell_NotifyIcon requires), PNG elsewhere.
func makeTrayIcon(state trayIconState) []byte {
	pngBytes := makeIconPNG(state)
	if runtime.GOOS == "windows" {
		return pngToICO(pngBytes, 22)
	}
	return pngBytes
}

func makeIconPNG(state trayIconState) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 22, 22))
	white := color.RGBA{R: 248, G: 250, B: 252, A: 255}
	graphite := color.RGBA{R: 55, G: 65, B: 81, A: 255}
	amber := color.RGBA{R: 217, G: 154, B: 0, A: 255}
	red := color.RGBA{R: 217, G: 45, B: 32, A: 255}

	switch state {
	case trayHealthy:
		// The light keyline remains visible on a dark tray, while the graphite
		// fill remains visible on a light tray. The API offers no theme signal.
		drawCalendar(img, 3, 2, white)
		fillRect(img, 4, 7, 18, 19, graphite)
		drawCheck(img, white)
	case trayAuthAttention:
		drawCalendar(img, 3, 2, amber)
		drawKeyhole(img, white)
	case trayAlert:
		drawCalendar(img, 3, 2, red)
		drawExclamation(img, white)
	case trayAlertAlternate:
		drawCircle(img, 11, 11, 10, red)
		drawSmallCalendar(img, white)
		drawSmallExclamation(img, red)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(fmt.Sprintf("failed to encode icon: %v", err))
	}
	return buf.Bytes()
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

func drawCalendar(img *image.RGBA, x, y int, c color.RGBA) {
	fillRect(img, x, y+3, x+16, y+18, c)
	fillRect(img, x+3, y, x+6, y+6, c)
	fillRect(img, x+10, y, x+13, y+6, c)
	// Clip the four body corners to keep the silhouette soft at 22 px.
	img.SetRGBA(x, y+3, color.RGBA{})
	img.SetRGBA(x+15, y+3, color.RGBA{})
	img.SetRGBA(x, y+17, color.RGBA{})
	img.SetRGBA(x+15, y+17, color.RGBA{})
}

func drawSmallCalendar(img *image.RGBA, c color.RGBA) {
	fillRect(img, 6, 7, 16, 17, c)
	fillRect(img, 8, 5, 10, 9, c)
	fillRect(img, 12, 5, 14, 9, c)
	img.SetRGBA(6, 7, color.RGBA{})
	img.SetRGBA(15, 7, color.RGBA{})
	img.SetRGBA(6, 16, color.RGBA{})
	img.SetRGBA(15, 16, color.RGBA{})
}

func drawCircle(img *image.RGBA, cx, cy, radius int, c color.RGBA) {
	r2 := radius * radius
	for y := cy - radius; y <= cy+radius; y++ {
		for x := cx - radius; x <= cx+radius; x++ {
			dx, dy := x-cx, y-cy
			if dx*dx+dy*dy <= r2 {
				img.SetRGBA(x, y, c)
			}
		}
	}
}

func drawCheck(img *image.RGBA, c color.RGBA) {
	fillRect(img, 7, 12, 9, 15, c)
	fillRect(img, 9, 14, 11, 17, c)
	fillRect(img, 11, 12, 13, 15, c)
	fillRect(img, 13, 10, 15, 13, c)
}

func drawKeyhole(img *image.RGBA, c color.RGBA) {
	drawCircle(img, 11, 11, 2, c)
	fillRect(img, 10, 12, 13, 17, c)
}

func drawExclamation(img *image.RGBA, c color.RGBA) {
	fillRect(img, 10, 9, 13, 15, c)
	fillRect(img, 10, 17, 13, 19, c)
}

func drawSmallExclamation(img *image.RGBA, c color.RGBA) {
	fillRect(img, 10, 9, 12, 13, c)
	fillRect(img, 10, 15, 12, 17, c)
}

// pngToICO wraps a PNG in a single-image ICO container. Windows Vista+
// accepts PNG-inside-ICO for icons ≥ 48×48 and works fine for smaller too.
// size is the pixel dimension of the PNG (use 0 to mean 256).
func pngToICO(pngBytes []byte, size int) []byte {
	var b uint8
	if size >= 256 {
		b = 0
	} else {
		b = uint8(size)
	}
	var buf bytes.Buffer
	// ICONDIR
	binary.Write(&buf, binary.LittleEndian, uint16(0)) // reserved
	binary.Write(&buf, binary.LittleEndian, uint16(1)) // type = 1 (ICO)
	binary.Write(&buf, binary.LittleEndian, uint16(1)) // image count
	// ICONDIRENTRY
	buf.WriteByte(b)                                               // width
	buf.WriteByte(b)                                               // height
	buf.WriteByte(0)                                               // color palette
	buf.WriteByte(0)                                               // reserved
	binary.Write(&buf, binary.LittleEndian, uint16(1))             // color planes
	binary.Write(&buf, binary.LittleEndian, uint16(32))            // bits per pixel
	binary.Write(&buf, binary.LittleEndian, uint32(len(pngBytes))) // image size
	binary.Write(&buf, binary.LittleEndian, uint32(22))            // image offset
	buf.Write(pngBytes)
	return buf.Bytes()
}

// ---------------- embedded HTML ----------------

const indexHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>oh-shit-meeting</title>
<link rel="icon" type="image/png" href="/favicon.png">
<style>
  :root { color-scheme: light dark; }
  html { scrollbar-gutter: stable; }
  html, body { margin: 0; padding: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; }
  body { min-height: 100vh; }
  .dashboard { padding: 2rem; max-width: 900px; margin: 0 auto; }
  .dashboard h1 { margin-top: 0; }
  .status { color: #1a7f1a; font-weight: 600; }
  .events { list-style: none; padding: 0; }
  .event { border: 1px solid #ccc5; border-radius: 0.5rem; margin-bottom: 0.5rem; overflow: hidden; }
  .event > summary { padding: 0.75rem 1rem; cursor: pointer; list-style: none; }
  .event > summary::-webkit-details-marker { display: none; }
  .event > summary::before { content: "▸"; display: inline-block; width: 1em; transition: transform 0.15s; opacity: 0.6; }
  .event[open] > summary::before { transform: rotate(90deg); }
  .event .title { font-weight: 600; font-size: 1.1rem; }
  .event .meta { font-size: 0.9rem; opacity: 0.8; margin-top: 0.25rem; padding-left: 1em; }
  .event.acked > summary .title, .event.declined > summary .title { text-decoration: line-through; opacity: 0.6; }
  .event.acked > summary, .event.declined > summary { opacity: 0.85; }
  /* Collapsed handled rows shrink to a single ellipsized line so they don't
     compete for attention with events that still need action. */
  .event.acked:not([open]) > summary, .event.declined:not([open]) > summary {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    padding-right: 1rem;
  }
  .event.acked:not([open]) > summary .meta, .event.declined:not([open]) > summary .meta {
    display: inline;
    margin-top: 0;
    padding-left: 0.5rem;
    font-size: 0.85rem;
  }
  .ack-badge {
    display: inline-block; margin-left: 0.4rem; padding: 0.05rem 0.45rem;
    background: #1a7f1a; color: white; border-radius: 999px;
    font-size: 0.7rem; font-weight: 600; vertical-align: middle; letter-spacing: 0.02em;
  }
  .declined-badge, .awaiting-badge {
    display: inline-block; margin-left: 0.4rem; padding: 0.05rem 0.45rem;
    border-radius: 999px; font-size: 0.7rem; font-weight: 600;
    vertical-align: middle; letter-spacing: 0.02em;
  }
  .declined-badge { background: #e9ecef; color: #59616b; }
  .awaiting-badge { background: #fff3cd; color: #795b00; }
  .event .body { padding: 0.25rem 1rem 1rem 2rem; border-top: 1px solid #ccc3; }
  .ack-actions { margin-top: 0.75rem; display: flex; gap: 0.5rem; flex-wrap: wrap; }
  .ack-btn {
    font-size: 0.9rem; padding: 0.35rem 0.85rem; border-radius: 0.25rem;
    border: 1px solid #ccc5; background: transparent; cursor: pointer; color: inherit;
  }
  .ack-btn:hover { background: #ccc3; }
  .ack-btn.primary { background: #1a7f1a; color: white; border-color: #1a7f1a; }
  .ack-btn.primary:hover { background: #156515; }
  .reminders { list-style: none; padding: 0; margin: 0.25rem 0 0; }
  .reminders li {
    display: flex; align-items: center; justify-content: space-between;
    padding: 0.3rem 0; gap: 0.5rem;
    border-top: 1px dashed #ccc4;
  }
  .reminders li:first-child { border-top: none; }
  .reminders .label { font-size: 0.9rem; }
  .reminders .label.acked { text-decoration: line-through; opacity: 0.6; }
  .reminders .ack-btn { font-size: 0.8rem; padding: 0.2rem 0.6rem; }
  .previous-group { margin-bottom: 1rem; }
  .previous-group > summary {
    cursor: pointer; padding: 0.5rem 0; font-weight: 600; list-style: none;
    font-size: 0.95rem; opacity: 0.8;
  }
  .previous-group > summary::-webkit-details-marker { display: none; }
  .previous-group > summary::before {
    content: "▸"; display: inline-block; width: 1em; transition: transform 0.15s; opacity: 0.6;
  }
  .previous-group[open] > summary::before { transform: rotate(90deg); }
  .event .body section { margin-top: 0.75rem; }
  .event .body h3 { font-size: 0.85rem; text-transform: uppercase; letter-spacing: 0.05em; opacity: 0.6; margin: 0 0 0.25rem; }
  .event .description { word-wrap: break-word; font-size: 0.95rem; line-height: 1.4; }
  .event .description a { color: #2a6fdb; }
  .event .description ul, .event .description ol { padding-left: 1.5rem; }
  .event .description p { margin: 0.5rem 0; }
  .meet-btn {
    display: inline-block; padding: 0.5rem 1rem; background: #1a73e8; color: white !important;
    text-decoration: none; border-radius: 0.25rem; font-weight: 600; font-size: 0.95rem;
  }
  .meet-btn:hover { background: #1557b0; }
  .cal-link { font-size: 0.85rem; opacity: 0.8; }
  .attendees { list-style: none; padding: 0; margin: 0; font-size: 0.9rem; }
  .attendees li { padding: 0.15rem 0; }
  .rs-accepted  { color: #1a7f1a; }
  .rs-declined  { color: #c82828; }
  .rs-tentative { color: #b88a1a; }
  .rs-needsAction { opacity: 0.6; }
  .countdown { font-variant-numeric: tabular-nums; }
  .empty { opacity: 0.6; font-style: italic; }
  .meet-badge { color: #1a73e8; font-weight: 600; }

  /* Auth status row — small calm version when fresh, large alert version
     when expired. Always at the very top of the dashboard. */
  .auth-status {
    border: 1px solid #ccc5; border-radius: 0.5rem;
    padding: 0.5rem 0.75rem; margin: 0 0 1rem;
    font-size: 0.9rem; opacity: 0.85;
    display: flex; gap: 0.75rem; align-items: center; justify-content: space-between;
    flex-wrap: wrap;
  }
  .auth-status.warn {
    background: #fff8e1; border-color: #e6c14a; color: #6e4f00;
    opacity: 1;
  }
  .auth-status.expired {
    background: #c81e1e; border-color: #961414; color: white;
    opacity: 1; font-size: 1.05rem;
    padding: 1.25rem 1.5rem;
  }
  .auth-status.expired strong { font-size: 1.2rem; }
  .auth-status .label { font-weight: 600; }
  .auth-status .reauth-btn {
    font-size: 0.95rem; padding: 0.45rem 1rem; font-weight: 600;
    border-radius: 0.25rem; border: 1px solid currentColor;
    background: transparent; cursor: pointer; color: inherit;
  }
  .auth-status.expired .reauth-btn {
    background: white; color: #c81e1e; border-color: white; font-size: 1.1rem;
    padding: 0.6rem 1.5rem;
  }
  .auth-status .reauth-btn:disabled { opacity: 0.6; cursor: not-allowed; }
  @media (prefers-color-scheme: dark) {
    .auth-status.warn { background: #3a2f08; border-color: #b08a2c; color: #f4d27a; }
  }

  .fetch-status { border: 1px solid #ccc6; border-radius: 0.5rem; padding: 1rem; margin-bottom: 1rem; }
  .fetch-heading { display: flex; justify-content: space-between; gap: 0.75rem; align-items: center; flex-wrap: wrap; }
  .fetch-badge { display: inline-block; font-size: 0.8rem; margin-left: 0.5rem; padding: 0.2rem 0.5rem; border-radius: 0.25rem; background: #e9f5ed; color: #236b3a; }
  .waiting .fetch-badge { background: #e9edf1; color: #526171; }
  .fetch-status.fetching { background: #f2f7fd; border-color: #bad1ed; }
  .fetching .fetch-badge { background: #e0edfc; color: #285b9b; }
  .fetch-status.partial { background: #fffaf0; border-color: #e2ca91; }
  .partial .fetch-badge { background: #f9edcc; color: #806019; }
  .fetch-status.failed { background: #fff3f2; border-color: #e4b1ac; }
  .failed .fetch-badge { background: #f8dad7; color: #a33229; }
  .fetch-meta { font-size: 0.85rem; margin-top: 0.65rem; line-height: 1.6; overflow-wrap: anywhere; }
  .fetch-preference { border-top: 1px solid #ccc6; margin-top: 0.65rem; padding-top: 0.55rem; font-size: 0.8rem; opacity: 0.85; }
  .fetch-preference label { display: inline-flex; align-items: center; gap: 0.4rem; cursor: pointer; }
  .fetch-preference input { margin: 0; accent-color: #1a7f1a; }
  .fetch-details { font-size: 0.8rem; margin-top: 0.65rem; overflow-wrap: anywhere; }
  .fetch-details summary { cursor: pointer; }
  .fetch-status .auth-status { margin: 0.8rem 0 0; font-size: 0.8rem; }
  .fetch-status .auth-status[data-state="ok"] { border: 0; border-top: 1px solid #ccc6; border-radius: 0; padding: 0.8rem 0 0; }
  .fetch-btn { font: inherit; font-size: 0.85rem; padding: 0.45rem 0.75rem; border: 1px solid #8889; border-radius: 0.25rem; background: transparent; color: inherit; cursor: pointer; }
  .fetch-btn:disabled { opacity: 0.6; cursor: wait; }
  .fetch-error { color: #c82828; font-size: 0.85rem; }
  @media (prefers-color-scheme: dark) {
    .fetch-status.fetching { background: #18283c; border-color: #41628a; }
    .fetch-status.partial { background: #332b19; border-color: #806a36; }
    .fetch-status.failed { background: #371e1e; border-color: #8e4740; }
    .fetch-error { color: #ffa69e; }
  }

  .panic {
    position: fixed; inset: 0;
    display: flex; align-items: center; justify-content: center;
    background: #c81e1e;
    color: white;
    animation: flash 1s infinite;
    text-align: center;
    padding: 2rem;
    box-sizing: border-box;
  }
  .panic .inner { max-width: 900px; width: 90vw; max-height: 90vh; overflow-y: auto; }
  .panic h1 { font-size: clamp(2rem, 6vw, 4rem); margin: 0 0 1rem; }
  .panic .when { font-size: clamp(1.25rem, 3.5vw, 2.25rem); margin-bottom: 1rem; }
  .panic .sub { font-size: clamp(0.95rem, 2.2vw, 1.35rem); margin: 0.25rem 0; }
  .panic-actions { display: flex; flex-wrap: wrap; gap: 1rem; justify-content: center; margin: 1.5rem 0; }
  .panic button, .panic .join-meet {
    font-size: clamp(1rem, 2.5vw, 1.75rem);
    padding: 0.75rem 2rem;
    font-weight: 700;
    border: none; border-radius: 0.5rem; cursor: pointer;
    text-decoration: none; display: inline-block;
  }
  .panic button { background: white; color: #c81e1e; }
  .panic button:hover { background: #eee; }
  .panic .snooze { display: inline-flex; gap: 0.5rem; align-items: stretch; flex-wrap: wrap; justify-content: center; }
  .panic .snooze select, .panic .snooze input {
    font: inherit; font-size: clamp(1rem, 2.2vw, 1.4rem); font-weight: 600;
    border: 2px solid white; border-radius: 0.5rem; padding: 0.5rem 0.75rem;
    background: rgba(0, 0, 0, 0.25); color: white;
  }
  .panic .snooze select option { color: black; }
  .panic .snooze input { width: 6.5em; }
  .panic .snooze input::placeholder { color: #fffb; }
  .panic button.snooze-btn { background: transparent; color: white; border: 2px solid white; }
  .panic button.snooze-btn:hover { background: rgba(255, 255, 255, 0.15); }
  .panic .snooze-error { flex-basis: 100%; font-weight: 600; min-height: 0; }
  .snooze-badge { background: #e0e7ff; color: #3a3f9b; }
  .panic .join-meet { background: #1a73e8; color: white; }
  .panic .join-meet:hover { background: #1557b0; }
  .panic .details {
    text-align: left;
    background: rgba(0, 0, 0, 0.2);
    border-radius: 0.5rem;
    padding: 0.75rem 1rem;
    margin-top: 1rem;
    font-size: clamp(0.9rem, 1.8vw, 1.05rem);
  }
  .panic .details h3 {
    font-size: 0.8rem; text-transform: uppercase; letter-spacing: 0.05em;
    opacity: 0.8; margin: 0 0 0.25rem;
  }
  .panic .details section { margin: 0.5rem 0; }
  .panic .details .description { word-wrap: break-word; max-height: 20vh; overflow-y: auto; line-height: 1.4; }
  .panic .details .description p { margin: 0.4rem 0; }
  .panic .details .description ul, .panic .details .description ol { padding-left: 1.25rem; }
  .panic .details a { color: #ffeaa7; }
  .panic .attendees { list-style: none; padding: 0; margin: 0; max-height: 20vh; overflow-y: auto; }
  .panic .attendees li { padding: 0.1rem 0; }
  .panic .cal-link { font-size: 0.85rem; opacity: 0.9; display: inline-block; margin-top: 0.5rem; }
  @keyframes flash {
    0%, 49% { background: #c81e1e; }
    50%, 100% { background: #961414; }
  }
</style>
</head>
<body>
<div id="root"></div>
<script>
const root = document.getElementById("root");
let lastRendered = "";
let wasFullscreen = false;

function fmtDuration(ms) {
  const abs = Math.abs(ms);
  const sign = ms < 0 ? "-" : "";
  const totalSec = Math.floor(abs / 1000);
  const d = Math.floor(totalSec / 86400);
  const h = Math.floor((totalSec % 86400) / 3600);
  const m = Math.floor((totalSec % 3600) / 60);
  const s = totalSec % 60;
  const pad = n => String(n).padStart(2, "0");
  if (d > 0) return sign + d + "d " + h + "h " + pad(m) + "m";
  if (h > 0) return sign + h + "h " + pad(m) + "m " + pad(s) + "s";
  return sign + m + "m " + pad(s) + "s";
}

// Time formatting uses timeStyle: "short" so each locale picks its own hour
// cycle (24h in sv-SE, 12h AM/PM in en-US). Explicit hour: "2-digit" would
// make Chrome force 12h for en-US regardless, so we avoid it.
function fmtTime(d) {
  return d.toLocaleTimeString([], { timeStyle: "short" });
}

function fmtDateTime(d) {
  const date = d.toLocaleDateString([], {
    weekday: "short",
    day: "2-digit",
    month: "short",
  });
  return date + " " + d.toLocaleTimeString([], { timeStyle: "short" });
}

function relPhrase(startMs, nowMs) {
  const diff = startMs - nowMs;
  if (diff >= 0) return "starts in " + fmtDuration(diff);
  return "started " + fmtDuration(-diff) + " ago";
}

function renderEventBody(e) {
  let html = '<div class="body">';
  if (e.hangoutLink) {
    html += '<section><a class="meet-btn" href="' + escapeAttr(e.hangoutLink) + '" target="_blank" rel="noopener">📹 Join Google Meet</a></section>';
  }
  if (e.description) {
    html += '<section><h3>Description</h3><div class="description">' + renderDescription(e.description) + '</div></section>';
  }
  if (e.location) {
    html += '<section><h3>Location</h3><div>' + linkify(e.location) + '</div></section>';
  }
  if (e.attendees && e.attendees.length) {
    html += '<section><h3>Attendees (' + e.attendees.length + ')</h3><ul class="attendees">';
    for (const a of e.attendees) {
      const name = a.displayName || a.email || "(unknown)";
      const rs = a.responseStatus || "needsAction";
      const marker = a.self ? " (you)" : a.organizer ? " (organizer)" : "";
      html += '<li class="rs-' + escapeAttr(rs) + '">' + escapeHtml(name) + marker;
      if (a.email && a.email !== name) html += ' <span style="opacity:0.6">&lt;' + escapeHtml(a.email) + '&gt;</span>';
      html += ' — ' + escapeHtml(rs);
      html += '</li>';
    }
    html += '</ul></section>';
  }
  if (e.endTime) {
    html += '<section><h3>Ends</h3><div>' + escapeHtml(fmtDateTime(new Date(e.endTime))) + '</div></section>';
  }
  if (e.htmlLink) {
    html += '<section><a class="cal-link" href="' + escapeAttr(e.htmlLink) + '" target="_blank" rel="noopener">Open in Google Calendar ↗</a></section>';
  }
  html += renderRemindersSection(e);
  html += renderAckActions(e);
  html += '</div>';
  return html;
}

function renderRemindersSection(e) {
  if (e.declined || !e.reminders || !e.reminders.length || !e.id) return "";
  const payload = 'data-event-id="' + escapeAttr(e.id) + '" data-start="' + escapeAttr(e.startTime) + '"';
  let html = '<section><h3>Reminders</h3><ul class="reminders">';
  for (const r of e.reminders) {
    const labelCls = r.acked ? 'label acked' : 'label';
    html += '<li><span class="' + labelCls + '">' + escapeHtml(r.label);
    if (r.acked) html += ' <span class="ack-badge">✓</span>';
    html += '</span>';
    const btnCls = r.acked ? 'ack-btn unack-reminder-btn' : 'ack-btn ack-reminder-btn';
    const btnText = r.acked ? 'Unack' : 'Ack';
    html += '<button class="' + btnCls + '" ' + payload + ' data-reminder-id="' + escapeAttr(r.id) + '">' + btnText + '</button>';
    html += '</li>';
  }
  html += '</ul></section>';
  return html;
}

function renderAckActions(e) {
  if (e.declined || !e.id) return "";
  const payload = 'data-event-id="' + escapeAttr(e.id) + '" data-start="' + escapeAttr(e.startTime) + '"';
  if (e.acked) {
    return '<div class="ack-actions"><button class="ack-btn unack-btn" ' + payload + '>Remove ack</button></div>';
  }
  return '<div class="ack-actions"><button class="ack-btn primary ack-btn-event" ' + payload + '>Acknowledge</button></div>';
}

function eventKey(e) {
  const remKey = (e.reminders || []).map(r => r.id + (r.acked ? "1" : "0")).join(",");
  return (e.id || "") + "|" + (e.summary || "") + "|" + (e.startTime || "") + "|" + (e.hangoutLink || "") + "|" + ((e.attendees || []).length) + "|" + (e.description || "").length + "|" + (e.location || "") + "|" + (e.acked ? "1" : "0") + "|" + (e.declined ? "1" : "0") + "|" + (e.awaitingResponse ? "1" : "0") + "|" + (e.snoozedUntil || "") + "|" + remKey;
}

function renderEventListItem(e, now) {
  const start = new Date(e.startTime);
  const cls = 'event' + (e.declined ? ' declined' : (e.acked ? ' acked' : ''));
  const detailsKey = 'event:' + (e.id || '') + '|' + (e.startTime || '');
  let html = '<li><details class="' + cls + '" data-details-key="' + escapeAttr(detailsKey) + '"><summary>';
  html += '<span class="title">' + escapeHtml(e.summary || "(no title)") + '</span>';
  if (e.hangoutLink) html += ' <span class="meet-badge" title="Has Google Meet">📹</span>';
  if (e.declined) html += ' <span class="declined-badge">× DECLINED</span>';
  else if (e.acked) html += ' <span class="ack-badge">✓ ACKED</span>';
  else if (e.snoozedUntil) html += ' <span class="ack-badge snooze-badge">💤 until ' + escapeHtml(fmtTime(new Date(e.snoozedUntil))) + '</span>';
  else if (e.awaitingResponse) html += ' <span class="awaiting-badge">AWAITING RESPONSE</span>';
  html += '<div class="meta">';
  html += '<span class="countdown">' + fmtDateTime(start) + ' — ' + relPhrase(start.getTime(), now) + '</span>';
  if (e.calendar)  html += ' · 📅 ' + escapeHtml(e.calendar);
  if (e.organizer) html += ' · ' + escapeHtml(e.organizer);
  if (e.location)  html += ' · ' + escapeHtml(e.location);
  html += '</div>';
  html += '</summary>';
  html += renderEventBody(e);
  html += '</details></li>';
  return html;
}

function authStatusKey(auth) {
  if (!auth) return "no-auth-block";
  return [
    auth.hasToken ? "1" : "0",
    auth.hasCredentials ? "1" : "0",
    auth.needsAttention ? "1" : "0",
    auth.canReAuth ? "1" : "0",
    auth.expiresAt || "",
    auth.authenticatedAt || "",
  ].join("|");
}

function renderAuthBlock(auth, nowMs) {
  if (!auth) return "";
  const expiresAt = auth.expiresAt ? new Date(auth.expiresAt).getTime() : 0;
  const timeLeftMs = expiresAt ? (expiresAt - nowMs) : 0;
  // Only offer the button when stored client credentials exist — otherwise
  // we'd just fail and confuse the user. First-time setup needs the CLI.
  const reauthBtn = (auth.canReAuth && auth.hasCredentials)
    ? '<button class="reauth-btn" id="reAuthBtn">Re-authenticate now</button>'
    : '<span style="opacity:0.8">Run <code>oh-shit-meeting auth --interactive</code> in a terminal</span>';

  // Past expiry — big banner with button.
  if (auth.needsAttention) {
    let title;
    if (!auth.hasToken && !auth.hasCredentials) {
      title = "Not authenticated with Google Calendar";
    } else if (!auth.hasToken) {
      title = "Google Calendar token missing — re-auth required";
    } else {
      title = "Google Calendar auth expired — re-auth required";
    }
    let detail = "";
    if (expiresAt && timeLeftMs <= 0) {
      detail = ' <span class="countdown" id="reauthCountdown">expired ' + fmtDuration(-timeLeftMs) + ' ago</span>';
    }
    return '<div class="auth-status expired" data-state="expired">'
      + '<div><strong>' + escapeHtml(title) + '</strong>' + detail + '</div>'
      + '<div>' + reauthBtn + '</div>'
      + '</div>';
  }

  // Fresh auth — small calm row.
  if (!expiresAt) return "";
  const warn = timeLeftMs < 24 * 60 * 60 * 1000; // <24h left
  const cls = warn ? "auth-status warn" : "auth-status";
  return '<div class="' + cls + '" data-state="ok">'
    + '<div><span class="label">Google Calendar auth:</span> '
    +   (knownFetchTime(auth.authenticatedAt) ? 'authenticated ' + escapeHtml(new Date(auth.authenticatedAt).toLocaleString()) + ' · ' : 'authentication date unknown · ')
    +   're-auth required in <span class="countdown" id="reauthCountdown">'
    +   fmtDuration(timeLeftMs) + '</span></div>'
    + '<div>' + reauthBtn + '</div>'
    + '</div>';
}

function bindReAuthButton() {
  const btn = document.getElementById("reAuthBtn");
  if (!btn) return;
  btn.addEventListener("click", async () => {
    btn.disabled = true;
    const original = btn.textContent;
    btn.textContent = "Opening browser…";
    try {
      await fetch("/reauth", { method: "POST" });
    } catch (e) { /* ignore */ }
    // Re-enable shortly so a failed/cancelled flow can be retried.
    setTimeout(() => {
      btn.disabled = false;
      btn.textContent = original;
    }, 4000);
    lastRendered = "";
    tick();
  });
}

function knownFetchTime(value) {
  return value && !value.startsWith("0001-") && Number.isFinite(new Date(value).getTime());
}

function fetchTime(value, now) {
  if (!knownFetchTime(value)) return "No successful fetch yet";
  const date = new Date(value);
  return fmtDuration(Math.max(0, now - date.getTime())) + " ago · " + date.toLocaleString();
}

function renderFetchBlock(f, auth, now, preferences) {
  if (!f) return renderAuthBlock(auth, now);
  const labels = {success: "✓ Fetched successfully", fetching: "↻ Fetching…", partial: "! Partial results", failed: "! Fetch failed"};
  const state = Object.hasOwn(labels, f.state) ? f.state : "waiting";
  const busy = state === "fetching";
  const hasResult = knownFetchTime(f.completedAt);
  let html = '<section class="fetch-status ' + state + '" aria-label="Calendar fetch status">';
  html += '<div class="fetch-heading"><strong>Google Calendar <span class="fetch-badge">' + (labels[state] || "No successful fetch yet") + '</span></strong>';
  if (f.canRefresh) html += '<button class="fetch-btn" id="fetchNowBtn"' + (busy ? ' disabled' : '') + '>' + (busy ? 'Fetching…' : (state === 'failed' || state === 'partial') ? 'Retry fetch' : 'Fetch now') + '</button>';
  html += '</div><div class="fetch-meta">';
  if (busy) html += '<div><b>' + (f.reason === 'after re-auth' ? 'Authentication succeeded. Fetching calendar events from Google…' : 'Fetching calendar events from Google…') + '</b></div>';
  if (hasResult && state !== 'success') html += '<div>Latest attempt: <span data-fetch-time="' + escapeAttr(f.completedAt) + '">' + escapeHtml(fetchTime(f.completedAt, now)) + '</span></div>';
  html += '<div><b>Last successful fetch: <span data-fetch-time="' + escapeAttr(f.lastSuccessAt || '') + '">' + escapeHtml(fetchTime(f.lastSuccessAt, now)) + '</span></b></div>';
  if (hasResult) {
    html += '<div>' + f.received + ' events received · ' + f.included + ' timed events';
    if (f.calendars) html += ' · ' + f.calendars.filter(c => !c.error).length + '/' + f.calendars.length + ' calendars fetched';
    html += '</div>';
  }
  if (state === 'partial' || state === 'failed') html += '<div>' + (knownFetchTime(f.lastSuccessAt) ? 'Showing the previous complete fetch; events may be outdated.' : 'No complete calendar data available yet.') + '</div>';
  if (busy && knownFetchTime(f.lastSuccessAt)) html += '<div>Showing previously fetched events.</div>';
  html += '</div>';
  if (hasResult) {
    html += '<details class="fetch-details" data-details-key="fetch-details"><summary>Fetch details · ' + escapeHtml(f.reason || '') + ' · ' + Math.max(0, (new Date(f.completedAt) - new Date(f.startedAt)) / 1000).toFixed(1) + ' seconds</summary>';
    html += '<p>Backend: ' + escapeHtml(f.backend || 'unavailable') + '<br>Requested range: ' + escapeHtml(f.from) + ' → ' + escapeHtml(f.to) + '<br>' + (f.received - f.included) + ' excluded (all-day, working location or invalid start time).</p>';
    if (f.error) html += '<p class="fetch-error">' + escapeHtml(f.error) + '</p>';
    for (const c of f.calendars || []) html += '<p><b>' + escapeHtml(c.name) + '</b>: ' + (c.error ? 'Failed — ' + escapeHtml(c.error) : c.received + ' events received') + '</p>';
    html += '</details>';
  }
  if (preferences) {
    html += '<div class="fetch-preference"><label><input type="checkbox" id="alertUnansweredCheckbox"'
      + (preferences.alertUnansweredInvitations ? ' checked' : '')
      + '> <span><strong>Alert for unanswered invitations</strong> · saved automatically</span></label></div>';
  }
  html += renderAuthBlock(auth, now);
  return html + '<div id="fetchActionError" class="fetch-error" role="alert"></div></section>';
}

function bindFetchButton() {
  const btn = document.getElementById('fetchNowBtn');
  if (!btn) return;
  btn.addEventListener('click', async () => {
    btn.disabled = true;
    try {
      const response = await fetch('/refresh', {method: 'POST'});
      if (!response.ok) throw new Error('Could not request a fetch. Please try again.');
      await tick();
    } catch (error) {
      const output = document.getElementById('fetchActionError');
      if (output) output.textContent = 'Could not request a fetch. Please try again.';
    } finally {
      btn.disabled = false;
    }
  });
}

function bindAlertUnansweredPreference() {
  const checkbox = document.getElementById('alertUnansweredCheckbox');
  if (!checkbox) return;
  checkbox.addEventListener('change', async () => {
    const enabled = checkbox.checked;
    checkbox.disabled = true;
    try {
      const response = await fetch('/preferences/alert-unanswered?enabled=' + enabled, {method: 'POST'});
      if (!response.ok) throw new Error('Could not save preference');
    } catch (error) {
      checkbox.checked = !enabled;
    } finally {
      checkbox.disabled = false;
      lastRendered = '';
      tick();
    }
  });
}

function renderDashboard(state) {
  const previous = state.previous || [];
  const upcoming = state.upcoming || [];
  const now = new Date(state.now).getTime();
  const key = "dash:" + authStatusKey(state.auth) + "::" + JSON.stringify(state.fetch) + "::" + JSON.stringify(state.preferences) + "::"
    + previous.map(eventKey).join(";;") + "::" + upcoming.map(eventKey).join(";;");
  if (key !== lastRendered) {
    let html = '<div class="dashboard">';
    html += renderFetchBlock(state.fetch, state.auth, now, state.preferences);
    html += '<h1>oh-shit-meeting <span class="status">running</span></h1>';

    if (previous.length > 0) {
      html += '<details class="previous-group" data-details-key="previous-group"><summary>Previous (' + previous.length + ')</summary>';
      html += '<ul class="events" style="list-style:none;padding:0">';
      for (const e of previous) html += renderEventListItem(e, now);
      html += '</ul></details>';
    }

    html += '<h2>Upcoming</h2>';
    if (upcoming.length === 0) {
      html += '<p class="empty">No upcoming events.</p>';
    } else {
      html += '<ul class="events" style="list-style:none;padding:0">';
      for (const e of upcoming) html += renderEventListItem(e, now);
      html += '</ul>';
    }
    html += '</div>';
    const openKeys = captureOpenDetails();
    root.innerHTML = html;
    restoreOpenDetails(openKeys);
    lastRendered = key;
    bindAckButtons();
    bindReAuthButton();
    bindFetchButton();
    bindAlertUnansweredPreference();
  } else {
    // live-update countdowns without collapsing any open accordion. The auth
    // countdown lives in #reauthCountdown so we update it separately and skip
    // it when iterating event countdowns.
    updateAuthCountdown(state.auth, now);
    root.querySelectorAll("[data-fetch-time]").forEach(el => { el.textContent = fetchTime(el.dataset.fetchTime, now); });
    const spans = Array.from(root.querySelectorAll(".countdown")).filter(s => s.id !== "reauthCountdown");
    const all = previous.concat(upcoming);
    all.forEach((e, i) => {
      if (!spans[i]) return;
      const start = new Date(e.startTime);
      spans[i].textContent = fmtDateTime(start) + ' — ' + relPhrase(start.getTime(), now);
    });
  }
}

function updateAuthCountdown(auth, nowMs) {
  const el = document.getElementById("reauthCountdown");
  if (!el || !auth || !auth.expiresAt) return;
  const expiresAt = new Date(auth.expiresAt).getTime();
  const diff = expiresAt - nowMs;
  if (diff <= 0) {
    el.textContent = "expired " + fmtDuration(-diff) + " ago";
  } else {
    el.textContent = fmtDuration(diff);
  }
}

// captureOpenDetails records which <details data-details-key="…"> blocks are
// currently expanded so the set can be re-applied after a re-render. Without
// this, acking an event collapses the "Previous" section and any open event.
function captureOpenDetails() {
  const keys = new Set();
  root.querySelectorAll("details[data-details-key]").forEach(d => {
    if (d.open) keys.add(d.dataset.detailsKey);
  });
  return keys;
}

function restoreOpenDetails(keys) {
  if (!keys || keys.size === 0) return;
  root.querySelectorAll("details[data-details-key]").forEach(d => {
    if (keys.has(d.dataset.detailsKey)) d.open = true;
  });
}

function bindAckButtons() {
  root.querySelectorAll(".ack-btn-event").forEach(btn => {
    btn.addEventListener("click", ev => {
      ev.preventDefault();
      ev.stopPropagation();
      ackEvent(btn.dataset.eventId, btn.dataset.start, "/ack-event", true);
    });
  });
  root.querySelectorAll(".unack-btn").forEach(btn => {
    btn.addEventListener("click", ev => {
      ev.preventDefault();
      ev.stopPropagation();
      ackEvent(btn.dataset.eventId, btn.dataset.start, "/unack-event", false);
    });
  });
  root.querySelectorAll(".ack-reminder-btn").forEach(btn => {
    btn.addEventListener("click", ev => {
      ev.preventDefault();
      ev.stopPropagation();
      ackReminder(btn.dataset.eventId, btn.dataset.start, btn.dataset.reminderId, "/ack-reminder");
    });
  });
  root.querySelectorAll(".unack-reminder-btn").forEach(btn => {
    btn.addEventListener("click", ev => {
      ev.preventDefault();
      ev.stopPropagation();
      ackReminder(btn.dataset.eventId, btn.dataset.start, btn.dataset.reminderId, "/unack-reminder");
    });
  });
}

async function ackReminder(eventId, startTime, reminderId, endpoint) {
  if (!eventId || !startTime || !reminderId) return;
  try {
    await fetch(endpoint
      + "?eventId=" + encodeURIComponent(eventId)
      + "&startTime=" + encodeURIComponent(startTime)
      + "&reminderId=" + encodeURIComponent(reminderId), { method: "POST" });
  } catch (e) { /* ignore */ }
  lastRendered = "";
  tick();
}

async function ackEvent(eventId, startTime, endpoint, collapseAfter) {
  if (!eventId || !startTime) return;
  try {
    await fetch(endpoint + "?eventId=" + encodeURIComponent(eventId) + "&startTime=" + encodeURIComponent(startTime), { method: "POST" });
  } catch (e) { /* ignore */ }
  if (collapseAfter) {
    // Collapse the acked event before re-render so captureOpenDetails doesn't
    // record it as open. The Previous category keeps its open state.
    const detailsKey = 'event:' + eventId + '|' + startTime;
    root.querySelectorAll('details[data-details-key]').forEach(d => {
      if (d.dataset.detailsKey === detailsKey) d.open = false;
    });
  }
  // Force re-render to reflect new ack state without waiting for the next poll.
  lastRendered = "";
  tick();
}

function renderPanic(state) {
  const a = state.alert;
  const now = new Date(state.now).getTime();
  const startMs = new Date(a.startTime).getTime();
  const key = "panic:" + a.reminderId + ":" + a.summary + ":" + (a.hangoutLink || "") + ":" + ((a.attendees || []).length);
  if (key !== lastRendered) {
    const org = a.organizerName || a.organizerEmail || "";
    let html = '<div class="panic"><div class="inner">';
    html += '<h1>' + escapeHtml(a.summary || "Meeting") + '</h1>';
    html += '<div class="when" id="when"></div>';
    if (a.calendar) html += '<div class="sub">📅 ' + escapeHtml(a.calendar) + '</div>';
    if (org)        html += '<div class="sub">Organizer: ' + escapeHtml(org) + '</div>';
    if (a.location) html += '<div class="sub">Location: ' + escapeHtml(a.location) + '</div>';
    html += '<div class="sub" style="opacity:0.7">Reminder: ' + escapeHtml(a.reminderId) + '</div>';

    html += '<div class="panic-actions">';
    if (a.hangoutLink) {
      html += '<a class="join-meet" href="' + escapeAttr(a.hangoutLink) + '" target="_blank" rel="noopener">📹 Join Google Meet</a>';
    }
    html += '<button id="ackBtn">ACKNOWLEDGE</button>';
    html += '<div class="snooze">'
      + '<select id="snoozeSel" aria-label="Snooze length">'
      + [1, 2, 3, 5, 10].map(m => '<option value="' + m + '"' + (m === 5 ? ' selected' : '') + '>' + m + ' min</option>').join('')
      + '<option value="custom">Custom…</option></select>'
      + '<input id="snoozeCustom" type="number" min="1" max="1440" step="1" placeholder="minutes" aria-label="Custom snooze minutes" hidden>'
      + '<button id="snoozeBtn" class="snooze-btn">💤 SNOOZE</button>'
      + '<div id="snoozeError" class="snooze-error" role="alert"></div>'
      + '</div>';
    html += '</div>';

    const hasDetails = a.description || (a.attendees && a.attendees.length) || a.endTime || a.htmlLink;
    if (hasDetails) {
      html += '<div class="details">';
      if (a.description) {
        html += '<section><h3>Description</h3><div class="description">' + renderDescription(a.description) + '</div></section>';
      }
      if (a.attendees && a.attendees.length) {
        html += '<section><h3>Attendees (' + a.attendees.length + ')</h3><ul class="attendees">';
        for (const at of a.attendees) {
          const name = at.displayName || at.email || "(unknown)";
          const rs = at.responseStatus || "needsAction";
          const marker = at.self ? " (you)" : at.organizer ? " (organizer)" : "";
          html += '<li>' + escapeHtml(name) + marker + ' — ' + escapeHtml(rs) + '</li>';
        }
        html += '</ul></section>';
      }
      if (a.endTime) {
        html += '<section><h3>Ends</h3><div>' + escapeHtml(fmtDateTime(new Date(a.endTime))) + '</div></section>';
      }
      if (a.htmlLink) {
        html += '<a class="cal-link" href="' + escapeAttr(a.htmlLink) + '" target="_blank" rel="noopener">Open in Google Calendar ↗</a>';
      }
      html += '</div>';
    }

    html += '</div></div>';
    root.innerHTML = html;
    lastRendered = key;
    document.getElementById("ackBtn").addEventListener("click", () => ack(a.reminderId));
    bindSnooze(a.reminderId);
    const joinEl = root.querySelector('a.join-meet');
    if (joinEl) joinEl.addEventListener("click", () => ack(a.reminderId));
    if (a.fullscreen && !wasFullscreen) {
      wasFullscreen = true;
      // best-effort — browsers may reject without a user gesture
      document.documentElement.requestFullscreen?.().catch(() => {});
    }
  }
  const whenEl = document.getElementById("when");
  if (whenEl) {
    whenEl.textContent = fmtDateTime(new Date(a.startTime)) + " — " + relPhrase(startMs, now);
  }
}

function bindSnooze(id) {
  const sel = document.getElementById("snoozeSel");
  const custom = document.getElementById("snoozeCustom");
  const btn = document.getElementById("snoozeBtn");
  const err = document.getElementById("snoozeError");
  const submit = () => {
    const raw = sel.value === "custom" ? custom.value : sel.value;
    const minutes = Number(raw);
    if (!Number.isInteger(minutes) || minutes < 1 || minutes > 1440) {
      err.textContent = "Enter whole minutes from 1 to 1440";
      custom.focus();
      return;
    }
    snooze(id, minutes);
  };
  sel.addEventListener("change", () => {
    custom.hidden = sel.value !== "custom";
    err.textContent = "";
    if (!custom.hidden) custom.focus();
  });
  custom.addEventListener("keydown", ev => { if (ev.key === "Enter") submit(); });
  btn.addEventListener("click", submit);
}

async function snooze(id, minutes) {
  await dismiss("/snooze?id=" + encodeURIComponent(id) + "&minutes=" + minutes);
}

async function ack(id) {
  await dismiss("/ack?id=" + encodeURIComponent(id));
}

async function dismiss(url) {
  try {
    await fetch(url, { method: "POST" });
  } catch (e) { /* ignore */ }
  if (document.fullscreenElement) {
    document.exitFullscreen?.().catch(() => {});
  }
  wasFullscreen = false;
  // Force-refresh so the view flips away from panic mode immediately,
  // without waiting for the next 1-second poll.
  tick();
}

function escapeHtml(s) {
  return String(s).replace(/[&<>"']/g, c => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
  }[c]));
}
function escapeAttr(s) { return escapeHtml(s); }

// linkify escapes html then turns bare URLs into clickable links.
function linkify(s) {
  const escaped = escapeHtml(s);
  return escaped.replace(/(https?:\/\/[^\s<]+)/g, url => {
    return '<a href="' + url + '" target="_blank" rel="noopener">' + url + '</a>';
  });
}

// renderDescription handles both plain text (linkify + newlines → <br>)
// and HTML (sanitize against an allowlist). Descriptions come from calendar
// invite senders and must be treated as untrusted input.
function renderDescription(text) {
  if (!text) return "";
  const normalized = text.replace(/\r\n|\r/g, "\n");
  if (/<[a-z][\s\S]*?>/i.test(normalized)) {
    return sanitizeHTML(normalized);
  }
  return linkify(normalized).replace(/\n/g, "<br>");
}

const ALLOWED_TAGS = new Set([
  "a", "b", "strong", "i", "em", "u", "s", "strike", "br", "p", "div", "span",
  "ul", "ol", "li", "h1", "h2", "h3", "h4", "h5", "h6",
  "pre", "code", "blockquote", "hr",
  "table", "thead", "tbody", "tr", "td", "th",
]);

function sanitizeHTML(unsafe) {
  const doc = new DOMParser().parseFromString(unsafe, "text/html");
  walkAndSanitize(doc.body);
  return doc.body.innerHTML;
}

function walkAndSanitize(node) {
  const kids = Array.from(node.childNodes);
  for (const child of kids) {
    if (child.nodeType === Node.TEXT_NODE) continue;
    if (child.nodeType !== Node.ELEMENT_NODE) {
      node.removeChild(child);
      continue;
    }
    const tag = child.tagName.toLowerCase();
    if (!ALLOWED_TAGS.has(tag)) {
      // Unwrap: move children out, drop the element.
      while (child.firstChild) node.insertBefore(child.firstChild, child);
      node.removeChild(child);
      continue;
    }
    // Strip every attribute, then re-apply safe ones.
    const attrs = Array.from(child.attributes);
    for (const attr of attrs) child.removeAttribute(attr.name);
    if (tag === "a") {
      const href = attrs.find(a => a.name.toLowerCase() === "href");
      if (href && /^(https?:|mailto:)/i.test(href.value.trim())) {
        child.setAttribute("href", href.value.trim());
        child.setAttribute("target", "_blank");
        child.setAttribute("rel", "noopener");
      }
      const title = attrs.find(a => a.name.toLowerCase() === "title");
      if (title) child.setAttribute("title", title.value);
    }
    walkAndSanitize(child);
  }
}

async function tick() {
  try {
    const r = await fetch("/state", { cache: "no-store" });
    const s = await r.json();
    if (s.alert) renderPanic(s);
    else renderDashboard(s);
  } catch (e) { /* ignore */ }
}

tick();
setInterval(tick, 1000);
</script>
</body>
</html>
`
