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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testAPIKey  = "sv_org_TESTKEY_d0n7l34k_7h15_k3y_9f8e7d6c5b4a"
	testGameKey = "org_TestGame_1700000000000_abcd0001"
)

// fakeSession is a session of the fake API. Each GET of it is a poll that may move it on.
type fakeSession struct {
	ID           int64
	Status       string
	FriendlyName string
	Polls        int
	ActiveAfter  int // polls until Active (0: Active on the first poll); -1 never
	ReadyAfter   int // polls until ready; -1 never
	EndAfter     int // polls until it ends with StopReason; 0 never
	StopReason   string
	Host         string
	// ReadyDeadline is the session's readyDeadlineAt, shown once Active (zero: null).
	ReadyDeadline time.Time
}

// fakeAPI is an httptest stand-in for the SplatterVault session routes.
type fakeAPI struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	nextID   int64
	sessions map[int64]*fakeSession
	creates  []map[string]any
	lists    int
	stops    []int64
	deletes  []int64
	badKeys  int

	// onCreate may answer a create itself (returning true); n counts creates from 1.
	onCreate func(n int, w http.ResponseWriter, r *http.Request, s *fakeSession) bool
	// listRow may change each row GET /credits/sessions returns (a row whose shape a later API changed).
	listRow func(row map[string]any)
	// Defaults of new sessions.
	activeAfter, readyAfter, endAfter int
	stopReason, host                  string
	readyDeadlineIn                   time.Duration // readyDeadlineAt = create + this; 0: null
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, nextID: 500, sessions: map[int64]*fakeSession{}, activeAfter: 1, readyAfter: 2, host: "203.0.113.7"}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAPI) url() string { return f.server.URL + "/rest" }

func (f *fakeAPI) config() Config {
	cfg := DefaultConfig()
	cfg.APIKey = testAPIKey
	cfg.GameKey = testGameKey
	cfg.APIBaseURL = f.url()
	cfg.PollInterval = 100 * time.Millisecond
	cfg.MaxWait = 3 * time.Second
	cfg.RequestTimeout = 2 * time.Second
	cfg.SyncInterval = 0
	return cfg
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func platformError(w http.ResponseWriter, status int, message, code string) {
	body := map[string]any{"name": http.StatusText(status), "message": message, "status": status, "errors": []any{}}
	if code != "" {
		body["code"] = code
	}
	writeJSON(w, status, body)
}

func (f *fakeAPI) view(s *fakeSession) map[string]any {
	v := map[string]any{
		"id": s.ID, "status": s.Status, "friendlyName": s.FriendlyName,
		"gameTypeConfigId": 4242, "gameType": "TestGame", "region": "NYC3", "requestedArea": "us-east",
		"ready": false, "readyAt": nil, "stopReason": nil, "slaveIp": nil, "connection": nil,
	}
	if s.StopReason != "" {
		v["stopReason"] = s.StopReason
	}
	if s.Status == StatusActive || (s.Status == StatusNotActive && s.Polls > 0) {
		v["slaveIp"] = "203.0.113.7"
		v["connection"] = map[string]any{
			"host": s.Host, "primaryPort": 7777, "password": "MK" + strconv.FormatInt(s.ID, 10), "code": "MK" + strconv.FormatInt(s.ID, 10),
			"url":   "wss://203.0.113.7:7777",
			"ports": []any{map[string]any{"id": "game", "label": "Game", "port": 7777, "protocol": "udp"}, map[string]any{"id": "query", "label": "Query", "port": 7778}},
		}
	}
	if s.Status == StatusActive && s.ReadyAfter >= 0 && s.Polls >= s.ReadyAfter {
		v["ready"] = true
	}
	if s.Status == StatusActive && !s.ReadyDeadline.IsZero() {
		v["readyDeadlineAt"] = s.ReadyDeadline.UTC().Format(time.RFC3339Nano)
	} else {
		v["readyDeadlineAt"] = nil
	}
	return v
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != testAPIKey {
		f.mu.Lock()
		f.badKeys++
		f.mu.Unlock()
		platformError(w, 401, "Authentication required", "")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/rest")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && path == "/credits/sessions":
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			platformError(w, 400, "bad body", "")
			return
		}
		f.creates = append(f.creates, body)
		f.nextID++
		name, _ := body["friendlyName"].(string)
		s := &fakeSession{ID: f.nextID, Status: StatusPending, FriendlyName: name, ActiveAfter: f.activeAfter, ReadyAfter: f.readyAfter, EndAfter: f.endAfter, StopReason: f.stopReason, Host: f.host}
		if f.readyDeadlineIn > 0 {
			s.ReadyDeadline = time.Now().Add(f.readyDeadlineIn)
		}
		if f.onCreate != nil {
			f.mu.Unlock()
			handled := f.onCreate(len(f.creates), w, r, s)
			f.mu.Lock()
			if handled {
				return
			}
		}
		f.sessions[s.ID] = s
		v := f.view(s)
		delete(v, "connection") // the create answer has no connection key
		writeJSON(w, 201, v)

	case r.Method == http.MethodGet && path == "/credits/sessions":
		f.lists++
		statuses := strings.Split(r.URL.Query().Get("status"), ",")
		var out []map[string]any
		ids := make([]int64, 0, len(f.sessions))
		for id := range f.sessions {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
		for _, id := range ids {
			s := f.sessions[id]
			for _, st := range statuses {
				if st == s.Status {
					row := f.view(s)
					if f.listRow != nil {
						f.listRow(row)
					}
					out = append(out, row)
				}
			}
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, 200, out)

	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "game-sessions":
		s := f.session(parts[1])
		if s == nil {
			platformError(w, 404, "Game session not found", "")
			return
		}
		if s.Status != StatusNotActive {
			s.Polls++
			if s.ActiveAfter >= 0 && s.Polls >= s.ActiveAfter {
				s.Status = StatusActive
			}
			if s.EndAfter > 0 && s.Polls >= s.EndAfter {
				s.Status = StatusNotActive
			}
		}
		writeJSON(w, 200, f.view(s))

	case r.Method == http.MethodPost && len(parts) == 4 && parts[0] == "credits" && parts[3] == "stop":
		s := f.session(parts[2])
		if s == nil {
			platformError(w, 404, "Game session not found", "")
			return
		}
		if s.Status != StatusActive {
			platformError(w, 400, "Can only stop active sessions", "")
			return
		}
		f.stops = append(f.stops, s.ID)
		s.Status = StatusNotActive
		s.StopReason = "USER_REQUESTED"
		writeJSON(w, 200, map[string]any{"session": f.view(s), "totalHours": 0, "totalCost": 0})

	case r.Method == http.MethodDelete && len(parts) == 3 && parts[0] == "subscriptions":
		s := f.session(parts[2])
		if s == nil {
			platformError(w, 404, "Game session not found", "")
			return
		}
		if s.Status != StatusPending && s.Status != StatusScheduled {
			platformError(w, 400, "Can only delete pending or scheduled sessions", "")
			return
		}
		f.deletes = append(f.deletes, s.ID)
		s.Status = StatusNotActive
		writeJSON(w, 200, map[string]any{"message": "Session deleted", "session": f.view(s)})

	default:
		platformError(w, 404, fmt.Sprintf("Resource %q not found", path), "")
	}
}

func (f *fakeAPI) session(id string) *fakeSession {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil
	}
	return f.sessions[n]
}

func (f *fakeAPI) snapshot() (creates []map[string]any, lists int, stops, deletes []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.creates...), f.lists, append([]int64(nil), f.stops...), append([]int64(nil), f.deletes...)
}

// addSession stores a session as if it was created earlier.
func (f *fakeAPI) addSession(s *fakeSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[s.ID] = s
}
