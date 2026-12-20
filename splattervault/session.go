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
	"net/netip"
	"strings"
	"time"
)

// SplatterVault session statuses.
const (
	StatusPending   = "Pending"
	StatusScheduled = "Scheduled"
	StatusActive    = "Active"
	StatusNotActive = "Not Active"
)

// ServerSession holds the fields of the API's ServerSession that the fleet manager reads (the answer of
// POST /credits/sessions, GET /credits/sessions and GET /game-sessions/{id}). Other fields are ignored.
type ServerSession struct {
	ID               int64              `json:"id"`
	Status           string             `json:"status"`
	FriendlyName     string             `json:"friendlyName"`
	GameTypeConfigID *int64             `json:"gameTypeConfigId"`
	GameType         string             `json:"gameType"`
	Region           string             `json:"region"`
	RequestedArea    string             `json:"requestedArea"`
	SlaveIP          string             `json:"slaveIp"`
	StopReason       string             `json:"stopReason"`
	Ready            *bool              `json:"ready"`
	ReadyDeadlineAt  *time.Time         `json:"readyDeadlineAt"`
	Connection       *SessionConnection `json:"connection"`

	// hasReadyField is whether the answer had a "ready" field at all (an API from before it has none).
	hasReadyField bool
}

// UnmarshalJSON reads a session and notes whether it had a "ready" field.
func (s *ServerSession) UnmarshalJSON(data []byte) error {
	type plain ServerSession
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*s = ServerSession(p)
	_, s.hasReadyField = fields["ready"]
	return nil
}

// SessionConnection is the API's SessionConnection: how players join the server.
type SessionConnection struct {
	Host        string        `json:"host"`
	PrimaryPort *int          `json:"primaryPort"`
	Ports       []SessionPort `json:"ports"`
	URL         string        `json:"url"`
	Code        string        `json:"code"`
	Password    string        `json:"password"`
}

// SessionPort is one entry of connection.ports.
type SessionPort struct {
	ID       string `json:"id"`
	Port     *int   `json:"port"`
	Protocol string `json:"protocol"`
}

// IsEnded is true once the session is over: status Not Active, or a stop reason is set.
func (s *ServerSession) IsEnded() bool {
	return s.Status == StatusNotActive || s.StopReason != ""
}

// IsStarting is true while the session has not started: Pending or Scheduled (what DELETE accepts).
func (s *ServerSession) IsStarting() bool {
	return !s.IsEnded() && (s.Status == StatusPending || s.Status == StatusScheduled)
}

// IsReadyForPlayers is true when the server can be handed to players: status Active, its game said it is ready
// (ready == true: its Game Ready event pattern matched), and the connection has a host and a port. With
// allowDeadlineFallback a passed readyDeadlineAt (or an answer with no ready field) counts as ready too; with
// requireSecureURL the connection must also have its wss:// url.
func (s *ServerSession) IsReadyForPlayers(now time.Time, allowDeadlineFallback, requireSecureURL bool) bool {
	if s.Status != StatusActive || s.IsEnded() {
		return false
	}
	gameReady := s.Ready != nil && *s.Ready
	if !gameReady && allowDeadlineFallback {
		gameReady = !s.hasReadyField || (s.ReadyDeadlineAt != nil && now.After(*s.ReadyDeadlineAt))
	}
	c := s.Connection
	if !gameReady || c == nil || strings.TrimSpace(c.Host) == "" || c.PrimaryPort == nil || *c.PrimaryPort <= 0 {
		return false
	}
	return !requireSecureURL || c.URL != ""
}

// isIPLiteral is true for an IPv4 or IPv6 address (not a host name).
func isIPLiteral(text string) bool {
	_, err := netip.ParseAddr(strings.TrimSpace(text))
	return err == nil
}

// normalizeIP returns the canonical form of an IP address, or "" when text is not one.
func normalizeIP(text string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(text))
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

// publicIP returns the canonical form of a public IP address, or "" for anything else: not an IP, or a loopback,
// private, link-local, multicast or unspecified address (which says nothing about where a player is: typically a
// proxy or load balancer in front of Nakama).
func publicIP(text string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(text))
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return ""
	}
	return addr.String()
}
