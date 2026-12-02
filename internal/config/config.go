package config

import (
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPublishBind    = "0.0.0.0"
	DefaultPublishNetwork = "nori-publish"
	DefaultPublishScheme  = "http"
	MaxPublishPoolSize    = 256
)

var validPublishNetworkName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

type Config struct {
	ListenAddr        string
	DBPath            string
	EncryptionKey     []byte
	SessionKey        []byte
	AdminPasswordHash string
	DockerHost        string
	TerminalDir       string
	PollInterval      time.Duration
	MonitorInterval   time.Duration
	Twilio            TwilioConfig
	Telegram          TelegramConfig
	Publish           PublishConfig
}

// PublishConfig describes the pre-registered host port pool and shared bridge
// network used for port-based HTTP service publishing.
type PublishConfig struct {
	RangeStart int
	RangeEnd   int
	Bind       string
	Network    string
	Scheme     string
}

func (p PublishConfig) Enabled() bool {
	return p.RangeStart > 0 && p.RangeEnd >= p.RangeStart
}

func (p PublishConfig) Contains(port int) bool {
	return p.Enabled() && port >= p.RangeStart && port <= p.RangeEnd
}

func (p PublishConfig) Size() int {
	if !p.Enabled() {
		return 0
	}
	return p.RangeEnd - p.RangeStart + 1
}

// ParsePublishPortRange parses an inclusive port range "<start>-<end>" or a
// single port "<port>". Valid ports are unprivileged (1024..65535) and the
// pool size is capped at MaxPublishPoolSize (256).
func ParsePublishPortRange(raw string) (int, int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, fmt.Errorf("publish port range is empty")
	}
	parts := strings.Split(raw, "-")
	var startStr, endStr string
	switch len(parts) {
	case 1:
		startStr, endStr = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[0])
	case 2:
		startStr, endStr = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	default:
		return 0, 0, fmt.Errorf("invalid publish port range %q (expected <port> or <start>-<end>)", raw)
	}
	start, err := strconv.Atoi(startStr)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid publish port range %q: %w", raw, err)
	}
	end, err := strconv.Atoi(endStr)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid publish port range %q: %w", raw, err)
	}
	if start < 1024 || end > 65535 || start > end {
		return 0, 0, fmt.Errorf("publish port range %q must satisfy 1024 <= start <= end <= 65535", raw)
	}
	if end-start+1 > MaxPublishPoolSize {
		return 0, 0, fmt.Errorf("publish port range %q exceeds maximum pool size of %d ports", raw, MaxPublishPoolSize)
	}
	return start, end, nil
}

// TwilioConfig holds optional Twilio SMS settings. When every field is empty,
// SMS notifications are disabled and the app behaves as before. Partial
// configuration is rejected so a typo does not silently disable alerts.
type TwilioConfig struct {
	AccountSID string
	AuthToken  string
	From       string
	To         string
}

// Enabled reports whether all required Twilio fields are present.
func (t TwilioConfig) Enabled() bool {
	return t.AccountSID != "" && t.AuthToken != "" && t.From != "" && t.To != ""
}

// TelegramConfig holds optional Telegram notification settings. When both
// fields are empty, Telegram notifications are disabled. Partial
// configuration is rejected so a typo does not silently disable alerts.
type TelegramConfig struct {
	BotToken string
	ChatID   string
}

// Enabled reports whether all required Telegram fields are present.
func (t TelegramConfig) Enabled() bool {
	return t.BotToken != "" && t.ChatID != ""
}

func Load() (Config, error) {
	c := Config{
		ListenAddr:      getenv("NORI_LISTEN", ":8080"),
		DBPath:          getenv("NORI_DB", "nori.db"),
		DockerHost:      os.Getenv("NORI_DOCKER_HOST"),
		TerminalDir:     getenv("NORI_TERMINAL_DIR", "."),
		PollInterval:    60 * time.Second,
		MonitorInterval: 60 * time.Second,
	}
	keyB64 := os.Getenv("NORI_KEY")
	if keyB64 == "" {
		return Config{}, fmt.Errorf("NORI_KEY is required (base64-encoded 32 bytes)")
	}
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return Config{}, fmt.Errorf("NORI_KEY: %w", err)
	}
	if len(key) != 32 {
		return Config{}, fmt.Errorf("NORI_KEY must decode to 32 bytes, got %d", len(key))
	}
	c.EncryptionKey = key

	sessionB64 := os.Getenv("NORI_SESSION_KEY")
	if sessionB64 == "" {
		return Config{}, fmt.Errorf("NORI_SESSION_KEY is required (base64-encoded 32 bytes)")
	}
	sessionKey, err := base64.StdEncoding.DecodeString(sessionB64)
	if err != nil {
		return Config{}, fmt.Errorf("NORI_SESSION_KEY: %w", err)
	}
	if len(sessionKey) < 32 {
		return Config{}, fmt.Errorf("NORI_SESSION_KEY must decode to at least 32 bytes, got %d", len(sessionKey))
	}
	c.SessionKey = sessionKey

	c.AdminPasswordHash = os.Getenv("NORI_ADMIN_HASH")
	if c.AdminPasswordHash == "" {
		return Config{}, fmt.Errorf("NORI_ADMIN_HASH is required (bcrypt hash of admin password)")
	}

	if v := os.Getenv("NORI_POLL_INTERVAL"); v != "" {
		c.PollInterval, err = parsePositiveDuration("NORI_POLL_INTERVAL", v)
		if err != nil {
			return Config{}, err
		}
	}

	if v := os.Getenv("NORI_MONITOR_INTERVAL"); v != "" {
		c.MonitorInterval, err = parsePositiveDuration("NORI_MONITOR_INTERVAL", v)
		if err != nil {
			return Config{}, err
		}
	}

	c.Twilio, c.Telegram, err = LoadNotificationChannels(os.Getenv)
	if err != nil {
		return Config{}, err
	}
	c.Publish, err = loadPublish(os.Getenv, c.ListenAddr)
	if err != nil {
		return Config{}, err
	}
	return c, nil
}

// ValidateEnvironment validates the known runtime settings that an operator
// may provide through an environment editor. Unknown keys remain valid so
// Docker, reverse-proxy, and future application settings can pass through.
func ValidateEnvironment(values map[string]string) error {
	for _, name := range []string{"NORI_POLL_INTERVAL", "NORI_MONITOR_INTERVAL"} {
		if value := values[name]; value != "" {
			if _, err := parsePositiveDuration(name, value); err != nil {
				return err
			}
		}
	}
	get := func(name string) string { return values[name] }
	if _, _, err := LoadNotificationChannels(get); err != nil {
		return err
	}
	listenAddr := values["NORI_LISTEN"]
	if listenAddr == "" {
		listenAddr = ":8080"
	}
	_, err := loadPublish(get, listenAddr)
	return err
}

func loadPublish(get func(string) string, listenAddr string) (PublishConfig, error) {
	p := PublishConfig{
		Bind:    DefaultPublishBind,
		Network: DefaultPublishNetwork,
		Scheme:  DefaultPublishScheme,
	}
	if bind := strings.TrimSpace(get("NORI_PUBLISH_BIND")); bind != "" {
		if net.ParseIP(bind) == nil {
			return PublishConfig{}, fmt.Errorf("NORI_PUBLISH_BIND: invalid IP address %q", bind)
		}
		p.Bind = bind
	}
	if network := strings.TrimSpace(get("NORI_PUBLISH_NETWORK")); network != "" {
		if !validPublishNetworkName.MatchString(network) {
			return PublishConfig{}, fmt.Errorf("NORI_PUBLISH_NETWORK: invalid network name %q", network)
		}
		p.Network = network
	}
	if scheme := strings.ToLower(strings.TrimSpace(get("NORI_PUBLISH_SCHEME"))); scheme != "" {
		if scheme != "http" && scheme != "https" {
			return PublishConfig{}, fmt.Errorf("NORI_PUBLISH_SCHEME must be http or https, got %q", scheme)
		}
		p.Scheme = scheme
	}
	rawRange := strings.TrimSpace(get("NORI_PUBLISH_PORT_RANGE"))
	if rawRange == "" {
		return p, nil
	}
	start, end, err := ParsePublishPortRange(rawRange)
	if err != nil {
		return PublishConfig{}, fmt.Errorf("NORI_PUBLISH_PORT_RANGE: %w", err)
	}
	p.RangeStart, p.RangeEnd = start, end
	if _, portStr, err := net.SplitHostPort(listenAddr); err == nil {
		if listenPort, err := strconv.Atoi(portStr); err == nil && p.Contains(listenPort) {
			return PublishConfig{}, fmt.Errorf("NORI_PUBLISH_PORT_RANGE %q must not include NORI_LISTEN port %d", rawRange, listenPort)
		}
	}
	return p, nil
}

// LoadNotificationChannels validates notification credentials independently
// of application startup, including for the detached update launcher.
func LoadNotificationChannels(get func(string) string) (TwilioConfig, TelegramConfig, error) {
	tw, err := loadTwilio(get)
	if err != nil {
		return TwilioConfig{}, TelegramConfig{}, err
	}
	tg, err := loadTelegram(get)
	return tw, tg, err
}

func parsePositiveDuration(name, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if duration <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", name)
	}
	return duration, nil
}

func loadTwilio(get func(string) string) (TwilioConfig, error) {
	t := TwilioConfig{
		AccountSID: strings.TrimSpace(get("NORI_TWILIO_ACCOUNT_SID")),
		AuthToken:  get("NORI_TWILIO_AUTH_TOKEN"),
		From:       strings.TrimSpace(get("NORI_TWILIO_FROM")),
		To:         strings.TrimSpace(get("NORI_TWILIO_TO")),
	}
	// Treat "all empty" as "intentionally disabled". Any partial set is an
	// operator error: half-configured Twilio would silently never fire and
	// defeat the purpose of wiring it up.
	any := t.AccountSID != "" || t.AuthToken != "" || t.From != "" || t.To != ""
	if !any {
		return TwilioConfig{}, nil
	}
	var missing []string
	if t.AccountSID == "" {
		missing = append(missing, "NORI_TWILIO_ACCOUNT_SID")
	}
	if t.AuthToken == "" {
		missing = append(missing, "NORI_TWILIO_AUTH_TOKEN")
	}
	if t.From == "" {
		missing = append(missing, "NORI_TWILIO_FROM")
	}
	if t.To == "" {
		missing = append(missing, "NORI_TWILIO_TO")
	}
	if len(missing) > 0 {
		return TwilioConfig{}, fmt.Errorf(
			"NORI_TWILIO_* partially configured: missing %s", strings.Join(missing, ", "))
	}
	return t, nil
}

func loadTelegram(get func(string) string) (TelegramConfig, error) {
	t := TelegramConfig{
		BotToken: get("NORI_TELEGRAM_BOT_TOKEN"),
		ChatID:   strings.TrimSpace(get("NORI_TELEGRAM_CHAT_ID")),
	}
	// Treat "all empty" as "intentionally disabled", mirroring Twilio: a
	// half-configured channel would silently never fire and defeat the
	// purpose of wiring it up.
	if t.BotToken == "" && t.ChatID == "" {
		return TelegramConfig{}, nil
	}
	var missing []string
	if t.BotToken == "" {
		missing = append(missing, "NORI_TELEGRAM_BOT_TOKEN")
	}
	if t.ChatID == "" {
		missing = append(missing, "NORI_TELEGRAM_CHAT_ID")
	}
	if len(missing) > 0 {
		return TelegramConfig{}, fmt.Errorf(
			"NORI_TELEGRAM_* partially configured: missing %s", strings.Join(missing, ", "))
	}
	return t, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
