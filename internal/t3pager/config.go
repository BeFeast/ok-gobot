// Package t3pager turns a T3 Code server into a Telegram pager: blocking
// questions of watched T3 threads reach the owner's chat with answer buttons,
// agents can page milestones and artifacts through a small HTTP endpoint, and
// a daily summary lists what still waits. The bot only relays: answers go back
// into the asking thread, and action buttons become messages that the agent
// in that thread acts on with its own permissions.
package t3pager

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Defaults for optional settings.
const (
	DefaultDelay             = 3 * time.Minute
	DefaultShowstopperWatch  = 72 * time.Hour
	DefaultMilestoneInterval = 10 * time.Minute
	DefaultMaxPerHour        = 30
	DefaultTimezone          = "Asia/Jerusalem"
	DefaultStallAfter        = 15 * time.Minute
	DefaultWatchdogBackfill  = 2 * time.Hour
	DefaultWatchdogMaxPerDay = 6
)

// Config is the t3_pager section of config.yaml.
type Config struct {
	Enabled bool `json:"enabled" mapstructure:"enabled" yaml:"enabled"`
	// URL is the T3 server base URL. It must be https unless the host is
	// loopback: the bearer token travels with every request.
	URL string `json:"url" mapstructure:"url" yaml:"url"`
	// TokenFile holds the T3 bearer token (one line). The token needs read
	// access to orchestration and permission to dispatch commands.
	TokenFile string `json:"token_file" mapstructure:"token_file" yaml:"token_file"`
	// ChatID is the Telegram private chat that receives pages and owns the buttons.
	ChatID int64 `json:"chat_id" mapstructure:"chat_id" yaml:"chat_id"`
	// Delay before a pending question is paged, so a question answered at the
	// desk never reaches the phone. Go duration, default 3m.
	Delay string `json:"delay" mapstructure:"delay" yaml:"delay"`
	// Threads lists T3 thread IDs whose questions are always paged.
	Threads []string `json:"threads" mapstructure:"threads" yaml:"threads"`
	// TitlePatterns are regular expressions on thread titles (for example
	// "(?i)manager"). Matching top-level threads are watched; delegated child
	// threads never match, only the explicit Threads list covers them.
	TitlePatterns []string `json:"title_patterns" mapstructure:"title_patterns" yaml:"title_patterns"`
	// ShowstopperWatch is how long a thread stays watched after it paged a
	// showstopper milestone. Go duration, default 72h.
	ShowstopperWatch string `json:"showstopper_watch" mapstructure:"showstopper_watch" yaml:"showstopper_watch"`
	// MilestoneInterval is the minimum gap between milestone or artifact
	// pages of one thread; pages inside the gap are merged. Default 10m.
	MilestoneInterval string `json:"milestone_interval" mapstructure:"milestone_interval" yaml:"milestone_interval"`
	// MaxPerHour caps milestone and artifact pages per hour; the excess is
	// reported once and stays in the daily summary. Questions and
	// showstopper pages are never capped. Default 30.
	MaxPerHour int `json:"max_per_hour" mapstructure:"max_per_hour" yaml:"max_per_hour"`
	// DailySummary is the local time (HH:MM) of the daily summary; empty disables it.
	DailySummary string `json:"daily_summary" mapstructure:"daily_summary" yaml:"daily_summary"`
	// Timezone of DailySummary, default Asia/Jerusalem.
	Timezone string `json:"timezone" mapstructure:"timezone" yaml:"timezone"`
	// NotifyListen is the address of the page endpoint (POST /t3pager/notify);
	// empty disables it. It must be a loopback address unless TLS files are
	// set: remote agents reach a loopback endpoint through an SSH tunnel.
	NotifyListen string `json:"notify_listen" mapstructure:"notify_listen" yaml:"notify_listen"`
	// NotifyTokenFile holds the bearer token that agents send to the page endpoint.
	NotifyTokenFile string `json:"notify_token_file" mapstructure:"notify_token_file" yaml:"notify_token_file"`
	// NotifyTLSCertFile and NotifyTLSKeyFile serve the page endpoint over
	// TLS, which allows a non-loopback NotifyListen.
	NotifyTLSCertFile string `json:"notify_tls_cert_file" mapstructure:"notify_tls_cert_file" yaml:"notify_tls_cert_file"`
	NotifyTLSKeyFile  string `json:"notify_tls_key_file" mapstructure:"notify_tls_key_file" yaml:"notify_tls_key_file"`

	// WatchAllTopLevel pages formal questions of every top-level thread
	// (delegated children still need Threads or a showstopper page).
	WatchAllTopLevel bool `json:"watch_all_top_level" mapstructure:"watch_all_top_level" yaml:"watch_all_top_level"`
	// Watchdog reads the last message of every top-level thread whose turn
	// ended: a prose ask to the owner is paged; a promise of more work
	// followed by an idle thread gets a nudge into the thread, then a page.
	Watchdog bool `json:"watchdog" mapstructure:"watchdog" yaml:"watchdog"`
	// WatchdogModel classifies turn endings; empty uses ai.interaction_model,
	// then ai.model.
	WatchdogModel string `json:"watchdog_model" mapstructure:"watchdog_model" yaml:"watchdog_model"`
	// StallAfter is how long a thread that promised more work may stay idle
	// before it is nudged (and, after a nudge, before the owner is paged).
	// Go duration, default 15m.
	StallAfter string `json:"stall_after" mapstructure:"stall_after" yaml:"stall_after"`
	// WatchdogBackfill limits, at startup, how old a turn ending may be to
	// still be checked. Go duration, default 2h.
	WatchdogBackfill string `json:"watchdog_backfill" mapstructure:"watchdog_backfill" yaml:"watchdog_backfill"`
	// WatchdogOnly, when set, limits the watchdog to these thread IDs (a
	// test setup); empty follows every eligible top-level thread.
	WatchdogOnly []string `json:"watchdog_only" mapstructure:"watchdog_only" yaml:"watchdog_only"`
	// WatchdogExclude lists thread IDs the watchdog never reads or nudges.
	WatchdogExclude []string `json:"watchdog_exclude" mapstructure:"watchdog_exclude" yaml:"watchdog_exclude"`
	// WatchdogMaxPerDay caps ask and stall pages per 24 hours (one per thread
	// per hour in any case); the rest waits for the daily summary. Default 6.
	WatchdogMaxPerDay int `json:"watchdog_max_per_day" mapstructure:"watchdog_max_per_day" yaml:"watchdog_max_per_day"`
	// ThreadLink is an optional HTTPS template for request cards and pages
	// without an explicit link; {thread} is replaced by the escaped thread ID.
	ThreadLink string `json:"thread_link" mapstructure:"thread_link" yaml:"thread_link"`
}

// Settings is a validated Config.
type Settings struct {
	URL               string
	TokenFile         string
	ChatID            int64
	Delay             time.Duration
	Threads           map[string]bool
	TitlePatterns     []*regexp.Regexp
	ShowstopperWatch  time.Duration
	MilestoneInterval time.Duration
	MaxPerHour        int
	SummaryHour       int
	SummaryMinute     int
	SummaryEnabled    bool
	Location          *time.Location
	NotifyListen      string
	NotifyTokenFile   string
	NotifyTLSCertFile string
	NotifyTLSKeyFile  string
	WatchAllTopLevel  bool
	Watchdog          bool
	WatchdogModel     string
	StallAfter        time.Duration
	WatchdogBackfill  time.Duration
	WatchdogExclude   map[string]bool
	WatchdogOnly      map[string]bool
	WatchdogMaxPerDay int
	ThreadLink        string
}

// Resolve validates the section. A disabled section resolves to nil settings.
func (c Config) Resolve() (*Settings, error) {
	if !c.Enabled {
		return nil, nil
	}
	s := &Settings{
		URL:               strings.TrimRight(strings.TrimSpace(c.URL), "/"),
		TokenFile:         strings.TrimSpace(c.TokenFile),
		ChatID:            c.ChatID,
		Threads:           map[string]bool{},
		MaxPerHour:        c.MaxPerHour,
		NotifyListen:      strings.TrimSpace(c.NotifyListen),
		NotifyTokenFile:   strings.TrimSpace(c.NotifyTokenFile),
		NotifyTLSCertFile: strings.TrimSpace(c.NotifyTLSCertFile),
		NotifyTLSKeyFile:  strings.TrimSpace(c.NotifyTLSKeyFile),
		WatchAllTopLevel:  c.WatchAllTopLevel,
		Watchdog:          c.Watchdog,
		WatchdogModel:     strings.TrimSpace(c.WatchdogModel),
		WatchdogExclude:   map[string]bool{},
		WatchdogOnly:      map[string]bool{},
		WatchdogMaxPerDay: c.WatchdogMaxPerDay,
		ThreadLink:        strings.TrimSpace(c.ThreadLink),
	}
	u, err := url.Parse(s.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return nil, errors.New("t3_pager.url must be a plain http(s) URL")
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
		return nil, errors.New("t3_pager.url must use https for a non-loopback host")
	}
	if s.TokenFile == "" {
		return nil, errors.New("t3_pager.token_file is required")
	}
	if s.ChatID == 0 {
		return nil, errors.New("t3_pager.chat_id is required")
	}
	if s.Delay, err = duration(c.Delay, DefaultDelay, "delay"); err != nil {
		return nil, err
	}
	if s.ShowstopperWatch, err = duration(c.ShowstopperWatch, DefaultShowstopperWatch, "showstopper_watch"); err != nil {
		return nil, err
	}
	if s.MilestoneInterval, err = duration(c.MilestoneInterval, DefaultMilestoneInterval, "milestone_interval"); err != nil {
		return nil, err
	}
	if s.StallAfter, err = duration(c.StallAfter, DefaultStallAfter, "stall_after"); err != nil {
		return nil, err
	}
	if s.WatchdogBackfill, err = duration(c.WatchdogBackfill, DefaultWatchdogBackfill, "watchdog_backfill"); err != nil {
		return nil, err
	}
	if s.WatchdogMaxPerDay <= 0 {
		s.WatchdogMaxPerDay = DefaultWatchdogMaxPerDay
	}
	if s.StallAfter < time.Minute {
		return nil, errors.New("t3_pager.stall_after must be at least 1m")
	}
	for _, id := range c.WatchdogOnly {
		if id = strings.TrimSpace(id); id != "" {
			s.WatchdogOnly[id] = true
		}
	}
	for _, id := range c.WatchdogExclude {
		if id = strings.TrimSpace(id); id != "" {
			s.WatchdogExclude[id] = true
		}
	}
	if s.ThreadLink != "" {
		lu, err := url.Parse(strings.ReplaceAll(s.ThreadLink, "{thread}", "x"))
		if err != nil || lu.Scheme != "https" || lu.Host == "" || !strings.Contains(s.ThreadLink, "{thread}") {
			return nil, errors.New("t3_pager.thread_link must be an https URL containing {thread}")
		}
	}
	if s.MaxPerHour <= 0 {
		s.MaxPerHour = DefaultMaxPerHour
	}
	for _, id := range c.Threads {
		if id = strings.TrimSpace(id); id != "" {
			s.Threads[id] = true
		}
	}
	for _, p := range c.TitlePatterns {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("t3_pager.title_patterns %q: %w", p, err)
		}
		s.TitlePatterns = append(s.TitlePatterns, re)
	}
	tz := strings.TrimSpace(c.Timezone)
	if tz == "" {
		tz = DefaultTimezone
	}
	if s.Location, err = time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("t3_pager.timezone %q: %w", tz, err)
	}
	if hm := strings.TrimSpace(c.DailySummary); hm != "" {
		t, err := time.Parse("15:04", hm)
		if err != nil {
			return nil, fmt.Errorf("t3_pager.daily_summary %q: want HH:MM", hm)
		}
		s.SummaryEnabled, s.SummaryHour, s.SummaryMinute = true, t.Hour(), t.Minute()
	}
	if s.NotifyListen != "" {
		if s.NotifyTokenFile == "" {
			return nil, errors.New("t3_pager.notify_token_file is required when notify_listen is set")
		}
		if (s.NotifyTLSCertFile == "") != (s.NotifyTLSKeyFile == "") {
			return nil, errors.New("t3_pager.notify_tls_cert_file and notify_tls_key_file go together")
		}
		host, _, err := net.SplitHostPort(s.NotifyListen)
		if err != nil {
			return nil, fmt.Errorf("t3_pager.notify_listen %q: want host:port", s.NotifyListen)
		}
		if s.NotifyTLSCertFile == "" && !loopbackHost(host) {
			return nil, errors.New("t3_pager.notify_listen must be a loopback address unless notify_tls_cert_file is set")
		}
	}
	return s, nil
}

// loopbackHost reports literal loopback hosts (and localhost).
func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// SummarySpec is the native cron spec of the daily summary.
func (s *Settings) SummarySpec() string {
	return fmt.Sprintf("CRON_TZ=%s 0 %d %d * * *", s.Location.String(), s.SummaryMinute, s.SummaryHour)
}

func duration(v string, def time.Duration, name string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("t3_pager.%s %q: want a Go duration such as 3m", name, v)
	}
	return d, nil
}

// ReadSecretFile reads a one-line token file.
func ReadSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("%s: expected one non-empty line", path)
	}
	return token, nil
}
