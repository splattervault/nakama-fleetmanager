// Copyright 2026 SplatterVault
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package splattervault

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultAPIBaseURL is the SplatterVault API every request goes to unless SPLATTERVAULT_API_URL says otherwise.
const DefaultAPIBaseURL = "https://splattervault.com/rest"

// MaxPlayerIPs is the most addresses the create route accepts in playerIps.
const MaxPlayerIPs = 32

// MaxFriendlyNameLength is the longest friendlyName sent: the SplatterVault rename limit, so the name can always be
// shown and edited in the dashboard.
const MaxFriendlyNameLength = 255

// Environment variable names read by ConfigFromEnv (Nakama runtime.env).
const (
	EnvAPIKey                     = "SPLATTERVAULT_API_KEY"
	EnvGameKey                    = "SPLATTERVAULT_GAME_KEY"
	EnvAPIURL                     = "SPLATTERVAULT_API_URL"
	EnvDefaultArea                = "SPLATTERVAULT_DEFAULT_AREA"
	EnvPollInterval               = "SPLATTERVAULT_POLL_INTERVAL"
	EnvMaxWait                    = "SPLATTERVAULT_MAX_WAIT"
	EnvRequestTimeout             = "SPLATTERVAULT_REQUEST_TIMEOUT"
	EnvIdleTimeoutMinutes         = "SPLATTERVAULT_IDLE_TIMEOUT_MINUTES"
	EnvAutoDestroyOnProcessExit   = "SPLATTERVAULT_AUTO_DESTROY_ON_PROCESS_EXIT"
	EnvServerSizeID               = "SPLATTERVAULT_SERVER_SIZE_ID"
	EnvChannel                    = "SPLATTERVAULT_CHANNEL"
	EnvLaunchArgs                 = "SPLATTERVAULT_LAUNCH_ARGS"
	EnvMatchIDArg                 = "SPLATTERVAULT_MATCH_ID_ARG"
	EnvMaxPlayersArg              = "SPLATTERVAULT_MAX_PLAYERS_ARG"
	EnvFriendlyNamePrefix         = "SPLATTERVAULT_FRIENDLY_NAME_PREFIX"
	EnvRequireSecureURL           = "SPLATTERVAULT_REQUIRE_SECURE_URL"
	EnvAllowReadyDeadlineFallback = "SPLATTERVAULT_ALLOW_READY_DEADLINE_FALLBACK"
	EnvSyncInterval               = "SPLATTERVAULT_SYNC_INTERVAL"
	EnvReservationTTL             = "SPLATTERVAULT_RESERVATION_TTL"
	EnvCapturePlayerIPs           = "SPLATTERVAULT_CAPTURE_PLAYER_IPS"
)

// Config is the fleet manager's configuration. Build it with ConfigFromEnv (Nakama runtime.env) or by hand, then
// pass it to NewFleetManager, which validates it.
//
// APIKey is a secret: it is sent only in the X-API-Key header to APIBaseURL, never logged and never put in an error.
type Config struct {
	// APIKey is a SplatterVault organization API key with the "Create sessions" and "Stop own sessions" permissions.
	APIKey string
	// GameKey is the game's key from the SplatterVault game console (sent as gameTypeConfigKey).
	GameKey string
	// APIBaseURL is the API root, https only (http only for localhost, 127.0.0.1 and ::1).
	APIBaseURL string
	// DefaultArea is where servers start when Create names no region: an area id (us-east, us-central, us-west,
	// europe, southeast-asia, south-asia, oceania, latam where enabled) or a region code such as NYC3, or AUTO.
	DefaultArea string
	// PollInterval is the wait between two reads of a starting session.
	PollInterval time.Duration
	// MaxWait is how long Create waits for a server to be ready before it ends the session and reports CreateTimeout.
	MaxWait time.Duration
	// RequestTimeout bounds one SplatterVault request.
	RequestTimeout time.Duration
	// IdleTimeoutMinutes stops a server after this many minutes with no players (5-1440); 0 leaves it out.
	IdleTimeoutMinutes int
	// AutoDestroyOnProcessExit ends the session when the game server process exits.
	AutoDestroyOnProcessExit bool
	// ServerSizeID is one of the game's server sizes; 0 uses the game's default size.
	ServerSizeID int
	// Channel is a rooms build channel; empty uses the game's default build.
	Channel string
	// LaunchArgs are fixed launch-argument values for every server, keyed by the exact flag declared on the game's
	// Arguments tab in the SplatterVault game console (undeclared flags are ignored by SplatterVault).
	LaunchArgs map[string]string
	// MatchIDArg, when set, is the launch argument that receives the match id (see Create's "match_id" metadata).
	MatchIDArg string
	// MaxPlayersArg, when set, is the launch argument that receives Create's maxPlayers.
	MaxPlayersArg string
	// FriendlyNamePrefix starts every session name. The name is how a create whose answer was lost is found again.
	FriendlyNamePrefix string
	// RequireSecureURL waits for connection.url (wss://) before a server counts as ready: browser games only.
	RequireSecureURL bool
	// AllowReadyDeadlineFallback also hands out a server whose ready deadline (server up + 300 s, more for browser
	// games) has passed although its game never said it was ready. Create then waits past MaxWait for that deadline (at
	// most 15 minutes more). Off by default: without a Game Ready event players may get a server that is not accepting
	// them yet.
	AllowReadyDeadlineFallback bool
	// SyncInterval is how often the stored instances are checked against SplatterVault's open sessions, to forget
	// those that ended; 0 turns the check off.
	SyncInterval time.Duration
	// ReservationTTL is how long a Join reservation holds a seat.
	ReservationTTL time.Duration
	// CapturePlayerIPs tells the sample module to register the after-authenticate hooks that record each player's
	// address (see RegisterPlayerIPHooks). The fleet manager itself only reads what was recorded.
	CapturePlayerIPs bool
}

// DefaultConfig returns the defaults; APIKey and GameKey still have to be set.
func DefaultConfig() Config {
	return Config{
		APIBaseURL:               DefaultAPIBaseURL,
		DefaultArea:              "us-east",
		PollInterval:             2 * time.Second,
		MaxWait:                  300 * time.Second,
		RequestTimeout:           10 * time.Second,
		IdleTimeoutMinutes:       15,
		AutoDestroyOnProcessExit: true,
		FriendlyNamePrefix:       "nk-",
		SyncInterval:             60 * time.Second,
		ReservationTTL:           60 * time.Second,
		CapturePlayerIPs:         true,
	}
}

// ConfigFromEnv reads the configuration from the Nakama runtime environment (runtime.env in the Nakama config, or
// --runtime.env on the command line). Unset values keep their DefaultConfig value. Errors never contain the API key.
func ConfigFromEnv(env map[string]string) (Config, error) {
	cfg := DefaultConfig()
	get := func(key string) (string, bool) {
		v, ok := env[key]
		return strings.TrimSpace(v), ok
	}

	cfg.APIKey, _ = get(EnvAPIKey)
	cfg.GameKey, _ = get(EnvGameKey)
	if v, ok := get(EnvAPIURL); ok && v != "" {
		cfg.APIBaseURL = v
	}
	if v, ok := get(EnvDefaultArea); ok && v != "" {
		cfg.DefaultArea = v
	}
	if v, ok := get(EnvChannel); ok {
		cfg.Channel = v
	}
	if v, ok := get(EnvMatchIDArg); ok {
		cfg.MatchIDArg = v
	}
	if v, ok := get(EnvMaxPlayersArg); ok {
		cfg.MaxPlayersArg = v
	}
	if v, ok := env[EnvFriendlyNamePrefix]; ok {
		cfg.FriendlyNamePrefix = strings.TrimSpace(v)
	}

	durations := []struct {
		key   string
		value *time.Duration
		zero  bool // an empty value or 0 turns the feature off
	}{
		{EnvPollInterval, &cfg.PollInterval, false},
		{EnvMaxWait, &cfg.MaxWait, false},
		{EnvRequestTimeout, &cfg.RequestTimeout, false},
		{EnvSyncInterval, &cfg.SyncInterval, true},
		{EnvReservationTTL, &cfg.ReservationTTL, false},
	}
	for _, d := range durations {
		v, ok := get(d.key)
		if !ok {
			continue
		}
		if v == "" {
			if d.zero {
				*d.value = 0
				continue
			}
			return Config{}, fmt.Errorf("%s is empty", d.key)
		}
		parsed, err := parseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", d.key, err)
		}
		*d.value = parsed
	}

	ints := []struct {
		key   string
		value *int
	}{
		{EnvIdleTimeoutMinutes, &cfg.IdleTimeoutMinutes},
		{EnvServerSizeID, &cfg.ServerSizeID},
	}
	for _, i := range ints {
		v, ok := get(i.key)
		if !ok || v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a whole number, got %q", i.key, short(v))
		}
		*i.value = n
	}

	bools := []struct {
		key   string
		value *bool
	}{
		{EnvAutoDestroyOnProcessExit, &cfg.AutoDestroyOnProcessExit},
		{EnvRequireSecureURL, &cfg.RequireSecureURL},
		{EnvAllowReadyDeadlineFallback, &cfg.AllowReadyDeadlineFallback},
		{EnvCapturePlayerIPs, &cfg.CapturePlayerIPs},
	}
	for _, b := range bools {
		v, ok := get(b.key)
		if !ok || v == "" {
			continue
		}
		parsed, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be true or false, got %q", b.key, short(v))
		}
		*b.value = parsed
	}

	if v, ok := get(EnvLaunchArgs); ok && v != "" {
		args, err := parseLaunchArgs(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvLaunchArgs, err)
		}
		cfg.LaunchArgs = args
	}

	return cfg, cfg.Validate()
}

// Validate checks the configuration. Its errors never contain the API key.
func (c Config) Validate() error {
	var problems []string
	if strings.TrimSpace(c.APIKey) == "" {
		problems = append(problems, EnvAPIKey+" is not set: add your SplatterVault organization API key to the Nakama runtime.env")
	}
	if strings.TrimSpace(c.GameKey) == "" {
		problems = append(problems, EnvGameKey+" is not set: use your game's key from the SplatterVault game console")
	}
	if err := checkBaseURL(c.APIBaseURL); err != nil {
		problems = append(problems, err.Error())
	}
	if strings.TrimSpace(c.DefaultArea) == "" {
		problems = append(problems, EnvDefaultArea+" is empty: use an area id such as us-east, a region code such as NYC3, or AUTO")
	}
	if c.PollInterval < 100*time.Millisecond {
		problems = append(problems, EnvPollInterval+" must be at least 100ms")
	}
	if c.MaxWait < time.Second {
		problems = append(problems, EnvMaxWait+" must be at least 1s")
	}
	if c.RequestTimeout < 100*time.Millisecond {
		problems = append(problems, EnvRequestTimeout+" must be at least 100ms")
	}
	if c.IdleTimeoutMinutes != 0 && (c.IdleTimeoutMinutes < 5 || c.IdleTimeoutMinutes > 1440) {
		problems = append(problems, EnvIdleTimeoutMinutes+" must be between 5 and 1440 (or 0 to leave it out)")
	}
	if c.ServerSizeID < 0 {
		problems = append(problems, EnvServerSizeID+" must be a positive server size id")
	}
	if c.SyncInterval < 0 {
		problems = append(problems, EnvSyncInterval+" must not be negative")
	}
	if c.ReservationTTL <= 0 {
		problems = append(problems, EnvReservationTTL+" must be positive")
	}
	if len(problems) > 0 {
		return errors.New("splattervault: invalid configuration: " + strings.Join(problems, "; "))
	}
	return nil
}

// checkBaseURL refuses any URL the API key must not be sent to: not absolute, not https, or http to anything but
// the local machine.
func checkBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return errors.New(EnvAPIURL + " is not an absolute URL: leave it unset for " + DefaultAPIBaseURL)
	}
	if u.User != nil {
		return errors.New(EnvAPIURL + " must not contain user information")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("%s must use https (it is %s://%s): the API key is sent with every request; http is allowed only for localhost", EnvAPIURL, u.Scheme, u.Hostname())
}

// parseDuration takes a Go duration ("2s", "5m") or a plain number of seconds ("300", "0.5").
func parseDuration(v string) (time.Duration, error) {
	if d, err := time.ParseDuration(v); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("must not be negative, got %q", short(v))
		}
		return d, nil
	}
	seconds, err := strconv.ParseFloat(v, 64)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("must be a duration such as 2s or 5m, or a number of seconds, got %q", short(v))
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func parseLaunchArgs(v string) (map[string]string, error) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(v), &raw); err != nil {
		return nil, errors.New(`must be a JSON object such as {"-mode":"ranked"}`)
	}
	args := make(map[string]string, len(raw))
	for flag, value := range raw {
		flag = strings.TrimSpace(flag)
		if flag == "" {
			continue
		}
		args[flag] = stringify(value)
	}
	return args, nil
}

// stringify turns a launch-argument value into the text SplatterVault expects.
func stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

func short(s string) string {
	if len(s) > 40 {
		return cut(s, 40) + "..."
	}
	return s
}
