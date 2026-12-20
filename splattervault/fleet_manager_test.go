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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

func TestCreateHappyPath(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config()
	cfg.MatchIDArg = "-matchId"
	cfg.MaxPlayersArg = "-maxPlayers"
	cfg.LaunchArgs = map[string]string{"-mode": "ranked"}
	h := newHarness(t, cfg)

	ctx := context.Background()
	if err := RecordPlayerIP(ctx, h.nk, user1, "198.51.100.10"); err != nil {
		t.Fatal(err)
	}
	if err := RecordPlayerIP(ctx, h.nk, user2, "::ffff:198.51.100.11"); err != nil {
		t.Fatal(err)
	}

	r := h.create(4, []string{user1, user2}, map[string]any{MetaMatchID: "m1", MetaLaunchArgs: map[string]any{"-map": "docks"}})
	if r.status != runtime.CreateSuccess || r.err != nil {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if r.info.Id != "501" || r.info.Status != StatusActive {
		t.Fatalf("instance %+v", r.info)
	}
	if c := r.info.ConnectionInfo; c == nil || c.IpAddress != "203.0.113.7" || c.Port != 7777 || c.DnsName != "" {
		t.Fatalf("connection %+v", r.info.ConnectionInfo)
	}
	data, ok := DataOf(r.info)
	if !ok || data.SessionID != 501 || data.MatchID != "m1" || data.Code != "MK501" || data.URL != "wss://203.0.113.7:7777" || data.Password != "MK501" || data.Region != "NYC3" || data.Ports["query"] != 7778 {
		t.Fatalf("data %+v", data)
	}
	if len(r.sessions) != 2 || r.sessions[0].UserId != user1 || r.sessions[1].UserId != user2 {
		t.Fatalf("sessions %+v", r.sessions)
	}
	if r.metadata[MetaMatchID] != "m1" {
		t.Fatalf("callback metadata %+v", r.metadata)
	}

	creates, lists, stops, deletes := f.snapshot()
	if len(creates) != 1 || lists != 1 || len(stops) != 0 || len(deletes) != 0 {
		t.Fatalf("creates %d lists %d stops %v deletes %v", len(creates), lists, stops, deletes)
	}
	body := creates[0]
	want := map[string]any{
		"gameTypeConfigKey":        testGameKey,
		"region":                   "us-east",
		"friendlyName":             "nk-m1",
		"playerIps":                []any{"198.51.100.10", "198.51.100.11"},
		"environmentVariables":     map[string]any{"-mode": "ranked", "-map": "docks", "-matchId": "m1", "-maxPlayers": "4"},
		"idleTimeoutMinutes":       float64(15),
		"autoDestroyOnProcessExit": true,
	}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("create body\n got %#v\nwant %#v", body, want)
	}

	// Stored, listed and readable.
	list, _, err := h.fm.List(ctx, "", 10, "")
	if err != nil || len(list) != 1 || list[0].Id != "501" {
		t.Fatalf("List: %v %+v", err, list)
	}
	got, err := h.fm.Get(ctx, "501")
	if err != nil || got.Status != StatusActive || got.ConnectionInfo.Port != 7777 {
		t.Fatalf("Get: %v %+v", err, got)
	}
	if h.callbacks.invoked != 1 {
		t.Fatalf("callback invoked %d times", h.callbacks.invoked)
	}
}

func TestCreateUsesHostNameAndSlaveIP(t *testing.T) {
	f := newFakeAPI(t)
	f.host = "s501.sessions.example.test"
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if c := r.info.ConnectionInfo; c.DnsName != "s501.sessions.example.test" || c.IpAddress != "203.0.113.7" {
		t.Fatalf("connection %+v", c)
	}
	// A generated name is never looked up before the create.
	if _, lists, _, _ := f.snapshot(); lists != 0 {
		t.Fatalf("lists %d", lists)
	}
}

func TestCreateTimeoutStopsActiveSession(t *testing.T) {
	f := newFakeAPI(t)
	f.readyAfter = -1
	cfg := f.config()
	cfg.MaxWait = time.Second
	h := newHarness(t, cfg)

	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateTimeout || r.err == nil || r.info != nil || r.metadata != nil {
		t.Fatalf("status %v info %v err %v", r.status, r.info, r.err)
	}
	if !strings.Contains(r.err.Error(), "not ready within 1s") || !strings.Contains(r.err.Error(), "stopped") {
		t.Fatalf("err %v", r.err)
	}
	_, _, stops, deletes := f.snapshot()
	if !reflect.DeepEqual(stops, []int64{501}) || len(deletes) != 0 {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
	if n := h.nk.count(InstanceCollection("")); n != 0 {
		t.Fatalf("%d instances still stored", n)
	}
}

func TestCreateTimeoutDeletesPendingSession(t *testing.T) {
	f := newFakeAPI(t)
	f.activeAfter = -1
	cfg := f.config()
	cfg.MaxWait = time.Second
	h := newHarness(t, cfg)

	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateTimeout || !strings.Contains(r.err.Error(), "deleted while still starting") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	_, _, stops, deletes := f.snapshot()
	if len(stops) != 0 || !reflect.DeepEqual(deletes, []int64{501}) {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
}

func TestCreateSessionEndedBeforeReady(t *testing.T) {
	f := newFakeAPI(t)
	f.readyAfter = -1
	f.endAfter = 2
	f.stopReason = "PROCESS_EXIT"
	h := newHarness(t, f.config())

	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "ended before it was ready (stop reason: PROCESS_EXIT)") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if _, _, stops, deletes := f.snapshot(); len(stops)+len(deletes) != 0 {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
}

func TestCreateRetriesOnceOn429(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, _ *http.Request, _ *fakeSession) bool {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			platformError(w, 429, "The key's starts a minute are used up", "api_key_rate_limit")
			return true
		}
		return false
	}
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 2 {
		t.Fatalf("creates %d", len(creates))
	}
	if !strings.Contains(h.logger.text(), "api_key_rate_limit") {
		t.Fatalf("the refusal was not logged:\n%s", h.logger.text())
	}
}

func TestCreateRefusedTwiceIsAnError(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, _ *http.Request, _ *fakeSession) bool {
		w.Header().Set("Retry-After", "0")
		platformError(w, 503, "Busy", "")
		return true
	}
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "refused twice") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 2 {
		t.Fatalf("creates %d", len(creates))
	}
}

func TestCreateRetryAfterPastDeadlineIsNotRetried(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, _ *http.Request, _ *fakeSession) bool {
		w.Header().Set("Retry-After", "30")
		platformError(w, 429, "Too many sessions", "api_key_concurrency_limit")
		return true
	}
	cfg := f.config()
	cfg.MaxWait = 2 * time.Second
	h := newHarness(t, cfg)
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "api_key_concurrency_limit") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 1 {
		t.Fatalf("creates %d", len(creates))
	}
}

func TestCreateLostAnswerFindsSessionByName(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, _ *http.Request, s *fakeSession) bool {
		// The session is created, but its answer never arrives.
		f.addSession(s)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return true
	}
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, map[string]any{MetaMatchID: "lost-1"})
	if r.status != runtime.CreateSuccess || r.info.Id != "501" {
		t.Fatalf("status %v info %+v err %v", r.status, r.info, r.err)
	}
	creates, lists, _, _ := f.snapshot()
	if len(creates) != 1 || lists < 2 { // the look-up before the create, then the recovery
		t.Fatalf("creates %d lists %d", len(creates), lists)
	}
}

func TestCreateLost502AnswerNotFoundIsAnError(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, _ *http.Request, _ *fakeSession) bool {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(502)
		_, _ = w.Write([]byte("<html>Bad gateway</html>"))
		return true
	}
	cfg := f.config()
	cfg.MaxWait = 2 * time.Second
	h := newHarness(t, cfg)
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "no session named") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 1 {
		t.Fatalf("the create was sent %d times", len(creates))
	}
}

func TestRepeatedCreateOfMatchReusesSession(t *testing.T) {
	f := newFakeAPI(t)
	f.addSession(&fakeSession{ID: 77, Status: StatusActive, FriendlyName: "nk-again", ReadyAfter: 0, Host: "203.0.113.7"})
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, map[string]any{MetaMatchID: "again"})
	if r.status != runtime.CreateSuccess || r.info.Id != "77" {
		t.Fatalf("status %v info %+v err %v", r.status, r.info, r.err)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 0 {
		t.Fatalf("creates %d", len(creates))
	}
}

func TestAPIKeyNeverInErrorsOrLogs(t *testing.T) {
	f := newFakeAPI(t)
	f.onCreate = func(n int, w http.ResponseWriter, r *http.Request, _ *fakeSession) bool {
		// A refusal that echoes the key back.
		platformError(w, 403, "Key "+r.Header.Get("X-API-Key")+" may not start servers for this game", "api_key_game_not_allowed")
		return true
	}
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError {
		t.Fatalf("status %v", r.status)
	}
	if strings.Contains(r.err.Error(), testAPIKey) || !strings.Contains(r.err.Error(), "[redacted]") {
		t.Fatalf("err %v", r.err)
	}

	// The stop reason comes back from outside too.
	f2 := newFakeAPI(t)
	f2.readyAfter = -1
	f2.endAfter = 2
	f2.stopReason = "crashed with " + testAPIKey
	h2 := newHarness(t, f2.config())
	r2 := h2.create(2, []string{"u1"}, nil)
	if r2.status != runtime.CreateError || strings.Contains(r2.err.Error(), testAPIKey) {
		t.Fatalf("status %v err %v", r2.status, r2.err)
	}

	// Configuration errors.
	_, err := ConfigFromEnv(map[string]string{EnvAPIKey: testAPIKey, EnvGameKey: "g", EnvAPIURL: "http://api.example.com/rest"})
	if err == nil || strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("config err %v", err)
	}

	for _, logs := range []string{h.logger.text(), h2.logger.text()} {
		if logs == "" {
			t.Fatal("nothing was logged")
		}
		if strings.Contains(logs, testAPIKey) || strings.Contains(logs, testAPIKey[8:20]) {
			t.Fatalf("the key is in the logs:\n%s", logs)
		}
	}
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(201)
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	cfg := DefaultConfig()
	cfg.APIKey, cfg.GameKey, cfg.APIBaseURL = testAPIKey, testGameKey, redirector.URL+"/rest"
	cfg.PollInterval, cfg.MaxWait, cfg.SyncInterval = 100*time.Millisecond, time.Second, 0
	h := newHarness(t, cfg)
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "307") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if leaked.Load() != 0 {
		t.Fatal("the key was sent to the redirect target")
	}
}

func TestAutoWithoutAddressesFallsBackToDefaultArea(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, map[string]any{MetaRegion: "AUTO"})
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	creates, _, _, _ := f.snapshot()
	if creates[0]["region"] != "us-east" {
		t.Fatalf("region %v", creates[0]["region"])
	}
	if _, has := creates[0]["playerIps"]; has {
		t.Fatalf("playerIps sent: %v", creates[0]["playerIps"])
	}

	cfg := f.config()
	cfg.DefaultArea = "AUTO"
	h2 := newHarness(t, cfg)
	r2 := h2.create(2, []string{"u1"}, nil)
	if r2.status != runtime.CreateError || !strings.Contains(r2.err.Error(), "AUTO needs player addresses") {
		t.Fatalf("status %v err %v", r2.status, r2.err)
	}
}

func TestCreateMetadataAddressesWin(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	_ = RecordPlayerIP(context.Background(), h.nk, user1, "198.51.100.10")
	meta := map[string]any{MetaPlayerIPs: []any{"203.0.113.50", "not-an-ip", "10.1.2.3", "127.0.0.1", "fe80::1"}, MetaRegion: "europe"}
	r := h.create(2, []string{user1}, meta)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	creates, _, _, _ := f.snapshot()
	if !reflect.DeepEqual(creates[0]["playerIps"], []any{"203.0.113.50"}) || creates[0]["region"] != "europe" {
		t.Fatalf("body %v", creates[0])
	}

	// The addresses go to SplatterVault only: never into the stored, indexed and returned metadata.
	stored, _, err := h.fm.store.get(context.Background(), r.info.Id)
	if err != nil {
		t.Fatal(err)
	}
	for where, md := range map[string]map[string]any{"callback": r.metadata, "instance": r.info.Metadata, "stored": stored.Metadata} {
		if _, has := md[MetaPlayerIPs]; has {
			t.Errorf("%s metadata has %s: %v", where, MetaPlayerIPs, md)
		}
		if where != "stored" && md[MetaRegion] != "europe" {
			t.Errorf("%s metadata lost the rest: %v", where, md)
		}
	}
	if _, has := meta[MetaPlayerIPs]; !has {
		t.Error("the caller's metadata map was changed")
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	cb := func(runtime.FmCreateStatus, *runtime.InstanceInfo, []*runtime.SessionInfo, map[string]any, error) {
		t.Error("callback must not run for a refused Create")
	}
	cases := []struct {
		max   int
		users []string
		meta  map[string]any
	}{
		{1, []string{"u1", "u2"}, nil},
		{2, []string{""}, nil},
		{2, []string{"u1"}, map[string]any{MetaRegion: 5}},
		{2, []string{"u1"}, map[string]any{MetaPlayerIPs: "1.2.3.4"}},
		{2, []string{"u1"}, map[string]any{MetaLaunchArgs: []string{"-x"}}},
	}
	for i, c := range cases {
		if _, err := h.fm.Create(context.Background(), c.max, c.users, nil, c.meta, cb); err == nil {
			t.Errorf("case %d: no error", i)
		}
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 0 {
		t.Fatalf("creates %d", len(creates))
	}
}

func TestCreateBeforeInitAndAfterShutdown(t *testing.T) {
	f := newFakeAPI(t)
	fm, err := NewFleetManager(context.Background(), newFakeLogger(), newFakeNK(), f.config())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fm.Create(context.Background(), 2, []string{"u1"}, nil, nil, nil); !errors.Is(err, errNotRunning) {
		t.Fatalf("before Init: %v", err)
	}
	h := newHarness(t, f.config())
	h.fm.Shutdown(context.Background())
	if _, err := h.fm.Create(context.Background(), 2, []string{"u1"}, nil, nil, nil); !errors.Is(err, errNotRunning) {
		t.Fatalf("after Shutdown: %v", err)
	}
}

func TestShutdownEndsWaitingCreate(t *testing.T) {
	f := newFakeAPI(t)
	f.readyAfter = -1
	cfg := f.config()
	cfg.MaxWait = time.Minute
	h := newHarness(t, cfg)
	results := make(chan createResult, 1)
	if _, err := h.fm.Create(context.Background(), 2, []string{"u1"}, nil, nil, func(s runtime.FmCreateStatus, i *runtime.InstanceInfo, ss []*runtime.SessionInfo, m map[string]any, err error) {
		results <- createResult{status: s, err: err}
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.fm.Shutdown(ctx)
	select {
	case r := <-results:
		if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "shutting down") {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
	default:
		t.Fatal("no callback after Shutdown")
	}
	if _, _, stops, _ := f.snapshot(); !reflect.DeepEqual(stops, []int64{501}) {
		t.Fatalf("stops %v", stops)
	}
}

func TestDeleteStopsOrDeletes(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()

	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if err := h.fm.Delete(ctx, r.info.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.fm.Get(ctx, r.info.Id); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}

	f.addSession(&fakeSession{ID: 900, Status: StatusPending, ActiveAfter: -1, ReadyAfter: -1})
	h.storeInstance(900, StatusPending, 2, false)
	if err := h.fm.Delete(ctx, "900"); err != nil {
		t.Fatal(err)
	}
	f.addSession(&fakeSession{ID: 901, Status: StatusNotActive, StopReason: "PROCESS_EXIT"})
	h.storeInstance(901, StatusActive, 2, true)
	if err := h.fm.Delete(ctx, "901"); err != nil {
		t.Fatal(err)
	}
	h.storeInstance(902, StatusActive, 2, true)
	if err := h.fm.Delete(ctx, "902"); err != nil { // unknown to SplatterVault: already gone
		t.Fatal(err)
	}
	_, _, stops, deletes := f.snapshot()
	if !reflect.DeepEqual(stops, []int64{501}) || !reflect.DeepEqual(deletes, []int64{900}) {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
	if n := h.nk.count(InstanceCollection("")); n != 0 {
		t.Fatalf("%d instances still stored", n)
	}
}

func TestDeleteOnlyEndsStoredInstances(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()
	// Another session of the organization (the dashboard's, another fleet's): not this fleet manager's to end.
	f.addSession(&fakeSession{ID: 950, Status: StatusActive, ReadyAfter: 0, Host: "203.0.113.7"})
	f.addSession(&fakeSession{ID: 951, Status: StatusPending, ActiveAfter: -1})
	for _, id := range []string{"950", "951", "952", "abc"} {
		if err := h.fm.Delete(ctx, id); !errors.Is(err, ErrInstanceNotFound) {
			t.Errorf("Delete(%s): %v", id, err)
		}
	}
	if _, _, stops, deletes := f.snapshot(); len(stops)+len(deletes) != 0 {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
	if _, err := h.init.rpcs[RPCDeleteInstance("")](ctx, h.logger, nil, h.nk, `{"id":"950"}`); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("delete RPC of an unknown instance: %v", err)
	}
}

func TestGetForgetsEndedSession(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	f.mu.Lock()
	f.sessions[501].Status = StatusNotActive
	f.sessions[501].StopReason = "IDLE_TIMEOUT"
	f.mu.Unlock()
	if _, err := h.fm.Get(context.Background(), r.info.Id); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("Get: %v", err)
	}
	if n := h.nk.count(InstanceCollection("")); n != 0 {
		t.Fatalf("%d instances stored", n)
	}
}

func TestJoinAndUpdate(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config()
	cfg.ReservationTTL = 500 * time.Millisecond
	h := newHarness(t, cfg)
	ctx := context.Background()
	r := h.create(3, []string{"u1", "u2"}, nil)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	join, err := h.fm.Join(ctx, r.info.Id, []string{"u3"}, nil)
	if err != nil || len(join.SessionInfo) != 1 || join.SessionInfo[0].UserId != "u3" {
		t.Fatalf("Join: %v %+v", err, join)
	}
	if d, _ := DataOf(join.InstanceInfo); d.ReservationsCount != 3 || d.AvailableSeats != 0 {
		t.Fatalf("data %+v", d)
	}
	if _, err := h.fm.Join(ctx, r.info.Id, []string{"u4"}, nil); !errors.Is(err, ErrInstanceFull) {
		t.Fatalf("Join of a full instance: %v", err)
	}
	if _, err := h.fm.Join(ctx, r.info.Id, []string{"u1"}, nil); err != nil {
		t.Fatalf("a user holding a seat could not join again: %v", err)
	}

	// The game server reports its first player. The matched players who have not connected yet keep their seats:
	// the instance stays full rather than give one of them away.
	if err := h.fm.Update(ctx, r.info.Id, 1, map[string]any{"map": "docks", MetadataKey: "overwrite"}); err != nil {
		t.Fatal(err)
	}
	info, _, err := h.fm.store.get(ctx, r.info.Id)
	if err != nil || info.PlayerCount != 1 || info.Metadata["map"] != "docks" {
		t.Fatalf("stored %v %+v", err, info)
	}
	if d, ok := DataOf(info); !ok || d.SessionID != 501 || d.ReservationsCount != 3 || d.AvailableSeats != 0 {
		t.Fatalf("data %+v", d)
	}
	if _, err := h.fm.Join(ctx, r.info.Id, []string{"u5"}, nil); !errors.Is(err, ErrInstanceFull) {
		t.Fatalf("Join after the first player count: %v", err)
	}

	// Once the reservations expire the reported count alone decides.
	time.Sleep(cfg.ReservationTTL + 100*time.Millisecond)
	if err := h.fm.Update(ctx, r.info.Id, 1, nil); err != nil {
		t.Fatal(err)
	}
	info, _, _ = h.fm.store.get(ctx, r.info.Id)
	if d, _ := DataOf(info); d.ReservationsCount != 0 || d.AvailableSeats != 2 {
		t.Fatalf("data after the seats expired %+v", d)
	}
	if _, err := h.fm.Join(ctx, r.info.Id, []string{"u5"}, nil); err != nil {
		t.Fatalf("Join after the seats expired: %v", err)
	}
	if _, err := h.fm.Join(ctx, "nope", []string{"u5"}, nil); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("Join of an unknown instance: %v", err)
	}
}

func TestRPCsAreServerToServerOnly(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	r := h.create(4, []string{"u1"}, nil)
	update := h.init.rpcs[RPCUpdateInstance("")]
	del := h.init.rpcs[RPCDeleteInstance("")]
	if update == nil || del == nil {
		t.Fatalf("rpcs %v", h.init.rpcs)
	}
	userCtx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, "u1")
	if _, err := update(userCtx, h.logger, nil, h.nk, `{"id":"501","player_count":1}`); err == nil {
		t.Fatal("a player could call the update RPC")
	}
	if _, err := update(context.Background(), h.logger, nil, h.nk, `{"id":"501","player_count":2}`); err != nil {
		t.Fatal(err)
	}
	if _, err := del(context.Background(), h.logger, nil, h.nk, `{"id":"`+r.info.Id+`"}`); err != nil {
		t.Fatal(err)
	}
	if _, _, stops, _ := f.snapshot(); !reflect.DeepEqual(stops, []int64{501}) {
		t.Fatalf("stops %v", stops)
	}
}

func TestSyncForgetsEndedSessions(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	r := h.create(2, []string{"u1"}, nil)
	h.fm.syncOnce(context.Background())
	if n := h.nk.count(InstanceCollection("")); n != 1 {
		t.Fatalf("an open session was forgotten: %d stored", n)
	}
	f.mu.Lock()
	f.sessions[501].Status = StatusNotActive
	f.mu.Unlock()
	h.fm.syncOnce(context.Background())
	if n := h.nk.count(InstanceCollection("")); n != 0 {
		t.Fatalf("%d instances stored after %s ended", n, r.info.Id)
	}
}

func TestPlayerIPHooks(t *testing.T) {
	nk := newFakeNK()
	init := newFakeInitializer(nk)
	if err := RegisterPlayerIPHooks(init); err != nil {
		t.Fatal(err)
	}
	if init.hooks != 11 || init.deviceHook == nil {
		t.Fatalf("hooks %d", init.hooks)
	}
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, user3)
	ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_CLIENT_IP, "198.51.100.99")
	if err := init.deviceHook(ctx, newFakeLogger(), nil, nk, &api.Session{}, &api.AuthenticateDeviceRequest{}); err != nil {
		t.Fatal(err)
	}
	// A proxy's private address says nothing about the player: not recorded.
	lan := context.WithValue(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, user4), runtime.RUNTIME_CTX_CLIENT_IP, "192.168.1.20")
	if err := init.deviceHook(lan, newFakeLogger(), nil, nk, &api.Session{}, &api.AuthenticateDeviceRequest{}); err != nil {
		t.Fatal(err)
	}
	// An id that is not a Nakama user id (Nakama would refuse the whole read for it) is skipped, not fatal.
	ips, err := playerIPs(context.Background(), nk, []string{user3, "nobody", user1, user4})
	if err != nil || !reflect.DeepEqual(ips, []string{"198.51.100.99"}) {
		t.Fatalf("ips %v err %v", ips, err)
	}
	if ips, err := playerIPs(context.Background(), nk, []string{"bot-1", ""}); err != nil || len(ips) != 0 {
		t.Fatalf("only invalid ids: ips %v err %v", ips, err)
	}
	objects, _ := nk.StorageRead(context.Background(), []*runtime.StorageRead{{Collection: PlayerIPCollection, Key: PlayerIPKey, UserID: user3}})
	if objects[0].PermissionRead != 0 || objects[0].PermissionWrite != 0 {
		t.Fatalf("the address is readable or writable by clients: %+v", objects[0])
	}
}

func TestRegionFromLatencies(t *testing.T) {
	got := regionFromLatencies([]runtime.FleetUserLatencies{
		{UserId: "a", RegionIdentifier: "us-east", LatencyInMilliseconds: 30},
		{UserId: "b", RegionIdentifier: "us-east", LatencyInMilliseconds: 90},
		{UserId: "a", RegionIdentifier: "europe", LatencyInMilliseconds: 100},
		{UserId: "b", RegionIdentifier: "europe", LatencyInMilliseconds: 40},
		{UserId: "a", RegionIdentifier: "oceania", LatencyInMilliseconds: 5},
	})
	if got != "us-east" { // two users each; us-east averages 60 ms, europe 70 ms
		t.Fatalf("got %q", got)
	}
	if regionFromLatencies(nil) != "" {
		t.Fatal("no latencies, no region")
	}
}

func TestConfigFromEnv(t *testing.T) {
	cfg, err := ConfigFromEnv(map[string]string{
		EnvAPIKey: " " + testAPIKey + " ", EnvGameKey: testGameKey,
		EnvMaxWait: "120", EnvPollInterval: "500ms", EnvSyncInterval: "",
		EnvLaunchArgs: `{"-mode":"ranked","-bots":4,"-hardcore":true}`, EnvIdleTimeoutMinutes: "30",
		EnvAutoDestroyOnProcessExit: "false", EnvAPIURL: "http://127.0.0.1:8787/rest",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != testAPIKey || cfg.MaxWait != 120*time.Second || cfg.PollInterval != 500*time.Millisecond || cfg.SyncInterval != 0 ||
		cfg.IdleTimeoutMinutes != 30 || cfg.AutoDestroyOnProcessExit || cfg.DefaultArea != "us-east" ||
		!reflect.DeepEqual(cfg.LaunchArgs, map[string]string{"-mode": "ranked", "-bots": "4", "-hardcore": "true"}) {
		t.Fatalf("cfg %+v", cfg)
	}

	bad := []map[string]string{
		{EnvGameKey: "g"},
		{EnvAPIKey: "k"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvAPIURL: "http://splattervault.com/rest"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvAPIURL: "https://user:pass@splattervault.com/rest"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvAPIURL: "splattervault.com/rest"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvMaxWait: "soon"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvIdleTimeoutMinutes: "2"},
		{EnvAPIKey: "k", EnvGameKey: "g", EnvLaunchArgs: "[1]"},
	}
	for i, env := range bad {
		if _, err := ConfigFromEnv(env); err == nil {
			t.Errorf("case %d: accepted %v", i, env)
		}
	}
	for _, ok := range []string{"http://localhost:3000/rest", "http://[::1]:3000/rest", DefaultAPIBaseURL} {
		if err := checkBaseURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

func TestReadyRules(t *testing.T) {
	port := 7777
	yes := true
	past := time.Now().Add(-time.Minute)
	base := func() *ServerSession {
		return &ServerSession{ID: 1, Status: StatusActive, hasReadyField: true, Connection: &SessionConnection{Host: "203.0.113.7", PrimaryPort: &port}}
	}
	s := base()
	if s.IsReadyForPlayers(time.Now(), false, false) {
		t.Fatal("ready without ready=true")
	}
	s.ReadyDeadlineAt = &past
	if s.IsReadyForPlayers(time.Now(), false, false) || !s.IsReadyForPlayers(time.Now(), true, false) {
		t.Fatal("deadline fallback")
	}
	s = base()
	s.Ready = &yes
	if !s.IsReadyForPlayers(time.Now(), false, false) || s.IsReadyForPlayers(time.Now(), false, true) {
		t.Fatal("secure url rule")
	}
	s.Connection.PrimaryPort = nil
	if s.IsReadyForPlayers(time.Now(), false, false) {
		t.Fatal("ready without a port")
	}
	s = base()
	s.Ready = &yes
	s.Status = StatusPending
	if s.IsReadyForPlayers(time.Now(), true, false) {
		t.Fatal("ready while Pending")
	}
}

// wait takes the create's callback result, or fails after 20 s.
func wait(t *testing.T, results <-chan createResult) createResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("no callback within 20s")
	}
	return createResult{}
}

func TestReadyWriteKeepsChangesMadeWhileStarting(t *testing.T) {
	f := newFakeAPI(t)
	f.readyAfter = 8
	h := newHarness(t, f.config())
	ctx := context.Background()
	results := h.createAsync(4, []string{"u1", "u2"}, map[string]any{MetaMatchID: "keep"})
	h.waitFor("the starting instance", func() bool { return h.nk.count(InstanceCollection("")) == 1 })

	// The game server reports in while the create still waits for its game to be ready.
	if err := h.fm.Update(ctx, "501", 1, map[string]any{"map": "docks"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.fm.Join(ctx, "501", []string{"u3"}, nil); !errors.Is(err, ErrInstanceNotReady) {
		t.Fatalf("Join before ready: %v", err)
	}

	r := wait(t, results)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	stored, _, err := h.fm.store.get(ctx, "501")
	if err != nil {
		t.Fatal(err)
	}
	for where, info := range map[string]*runtime.InstanceInfo{"callback": r.info, "stored": stored} {
		d, _ := DataOf(info)
		if info.Status != StatusActive || info.PlayerCount != 1 || info.Metadata["map"] != "docks" || info.ConnectionInfo == nil ||
			d.ReadyAt == nil || d.Code != "MK501" || d.MatchID != "keep" || len(d.Reservations) != 2 {
			t.Errorf("%s instance %+v data %+v", where, info, d)
		}
	}
}

func TestRepeatedCreateKeepsTheStoredInstance(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()
	if r := h.create(4, []string{"u1", "u2"}, map[string]any{MetaMatchID: "again"}); r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if err := h.fm.Update(ctx, "501", 2, map[string]any{"map": "docks"}); err != nil {
		t.Fatal(err)
	}
	r := h.create(4, []string{"u1", "u2"}, map[string]any{MetaMatchID: "again"})
	if r.status != runtime.CreateSuccess || r.info.Id != "501" || r.info.PlayerCount != 2 || r.info.Metadata["map"] != "docks" {
		t.Fatalf("status %v err %v info %+v", r.status, r.err, r.info)
	}
	stored, _, _ := h.fm.store.get(ctx, "501")
	if stored.PlayerCount != 2 || stored.Metadata["map"] != "docks" {
		t.Fatalf("stored %+v", stored)
	}
	if creates, _, _, _ := f.snapshot(); len(creates) != 1 {
		t.Fatalf("creates %d", len(creates))
	}
}

func TestRepeatedCreateNeverEndsTheSessionItFound(t *testing.T) {
	f := newFakeAPI(t)
	// An earlier Create of the match started it; its game is not ready (yet) when this create gives up.
	f.addSession(&fakeSession{ID: 77, Status: StatusActive, FriendlyName: "nk-again", ReadyAfter: -1, Host: "203.0.113.7"})
	cfg := f.config()
	cfg.MaxWait = time.Second
	h := newHarness(t, cfg)
	r := h.create(2, []string{"u1"}, map[string]any{MetaMatchID: "again"})
	if r.status != runtime.CreateTimeout || !strings.Contains(r.err.Error(), "left running") || !strings.Contains(r.err.Error(), "earlier Create") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if creates, _, stops, deletes := f.snapshot(); len(creates)+len(stops)+len(deletes) != 0 {
		t.Fatalf("creates %d stops %v deletes %v", len(creates), stops, deletes)
	}
	if n := h.nk.count(InstanceCollection("")); n != 1 {
		t.Fatalf("%d instances stored", n)
	}

	// Shutting down while waiting leaves it running too.
	f2 := newFakeAPI(t)
	f2.addSession(&fakeSession{ID: 78, Status: StatusActive, FriendlyName: "nk-again", ReadyAfter: -1, Host: "203.0.113.7"})
	cfg2 := f2.config()
	cfg2.MaxWait = time.Minute
	h2 := newHarness(t, cfg2)
	results := h2.createAsync(2, []string{"u1"}, map[string]any{MetaMatchID: "again"})
	h2.waitFor("the found instance", func() bool { return h2.nk.count(InstanceCollection("")) == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h2.fm.Shutdown(ctx)
	if r := wait(t, results); r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "left running") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if _, _, stops, deletes := f2.snapshot(); len(stops)+len(deletes) != 0 {
		t.Fatalf("stops %v deletes %v", stops, deletes)
	}
}

func TestGetShowsActiveOnlyOnceTheGameIsReady(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()
	f.addSession(&fakeSession{ID: 700, Status: StatusActive, ReadyAfter: -1, Host: "203.0.113.7"})
	h.storeInstance(700, StatusPending, 4, false)

	got, err := h.fm.Get(ctx, "700")
	if err != nil || got.Status != StatusPending || got.ConnectionInfo != nil {
		t.Fatalf("Get before ready: %v %+v", err, got)
	}
	if d, _ := DataOf(got); d.Code != "" || d.Password != "" || d.Host != "" {
		t.Fatalf("connection data before ready: %+v", d)
	}
	if _, err := h.fm.Join(ctx, "700", []string{"u1"}, nil); !errors.Is(err, ErrInstanceNotReady) {
		t.Fatalf("Join before ready: %v", err)
	}
	if list, _, err := h.fm.List(ctx, "+value.status:Active", 10, ""); err != nil || len(list) != 0 {
		t.Fatalf("List of Active before ready: %v %d", err, len(list))
	}

	f.mu.Lock()
	f.sessions[700].ReadyAfter = 0
	f.mu.Unlock()
	got, err = h.fm.Get(ctx, "700")
	if err != nil || got.Status != StatusActive || got.ConnectionInfo == nil || got.ConnectionInfo.Port != 7777 {
		t.Fatalf("Get once ready: %v %+v", err, got)
	}
	if d, _ := DataOf(got); d.Code != "MK700" {
		t.Fatalf("data once ready %+v", d)
	}
	if list, _, err := h.fm.List(ctx, "+value.status:Active +value.metadata.splattervault.available_seats:>=2", 10, ""); err != nil || len(list) != 1 {
		t.Fatalf("List once ready: %v %d", err, len(list))
	}

	// An instance Create handed out stays Active (ready_at), whatever SplatterVault's ready flag says now.
	f.addSession(&fakeSession{ID: 701, Status: StatusActive, ReadyAfter: -1, Host: "203.0.113.7"})
	h.storeInstance(701, StatusActive, 4, true)
	if got, err := h.fm.Get(ctx, "701"); err != nil || got.Status != StatusActive || got.ConnectionInfo == nil {
		t.Fatalf("Get of a handed-out instance: %v %+v", err, got)
	}
}

func TestSyncReadsOnlyTheSessionIDs(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()
	if r := h.create(2, []string{"u1"}, nil); r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	stored := func() []string {
		all, _ := h.fm.store.all(ctx)
		var ids []string
		for _, st := range all {
			ids = append(ids, st.info.Id)
		}
		return ids
	}

	// A row whose other fields no longer decode still names an open session.
	f.listRow = func(row map[string]any) { row["status"] = 12; row["connection"] = "elsewhere" }
	h.storeInstance(600, StatusActive, 2, true) // no such session: forgotten
	h.fm.syncOnce(ctx)
	if ids := stored(); !reflect.DeepEqual(ids, []string{"501"}) {
		t.Fatalf("after the sync: %v", ids)
	}

	// A row without a usable id could be any instance: nothing is forgotten this time.
	f.listRow = func(row map[string]any) { delete(row, "id") }
	h.storeInstance(601, StatusActive, 2, true)
	h.fm.syncOnce(ctx)
	if ids := stored(); !reflect.DeepEqual(ids, []string{"501", "601"}) {
		t.Fatalf("after a sync with an id-less row: %v", ids)
	}
	if !strings.Contains(h.logger.text(), "no readable id") {
		t.Fatalf("not logged:\n%s", h.logger.text())
	}

	f.listRow = nil
	h.fm.syncOnce(ctx)
	if ids := stored(); !reflect.DeepEqual(ids, []string{"501"}) {
		t.Fatalf("after a clean sync: %v", ids)
	}
}

func TestCutKeepsWholeCharacters(t *testing.T) {
	if got := cut("aé", 2); got != "a" {
		t.Fatalf("cut %q", got)
	}
	if got := cut("日本", 4); got != "日" {
		t.Fatalf("cut %q", got)
	}
	long := strings.Repeat("é", 400)
	for _, got := range []string{shorten(long), short(long), cut(long, 255)} {
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8: %q", got)
		}
	}

	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	matchID := "x" + strings.Repeat("試合", 60) // 361 bytes: the cut lands inside a character
	r := h.create(2, []string{"u1"}, map[string]any{MetaMatchID: matchID})
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	creates, _, _, _ := f.snapshot()
	name, _ := creates[0]["friendlyName"].(string)
	if !utf8.ValidString(name) || len(name) > MaxFriendlyNameLength || len(name) < MaxFriendlyNameLength-3 || !strings.HasPrefix(name, "nk-x試合") {
		t.Fatalf("friendlyName %q (%d bytes)", name, len(name))
	}
	if d, _ := DataOf(r.info); d.FriendlyName != name || d.MatchID != matchID {
		t.Fatalf("data %+v", d)
	}
}

func TestReadyDeadlineFallbackWaitsPastMaxWait(t *testing.T) {
	f := newFakeAPI(t)
	f.readyAfter = -1                   // the game never says it is ready
	f.readyDeadlineIn = 2 * time.Second // SplatterVault's deadline falls after Create's MaxWait
	cfg := f.config()
	cfg.MaxWait = time.Second
	cfg.AllowReadyDeadlineFallback = true
	h := newHarness(t, cfg)
	start := time.Now()
	r := h.create(2, []string{"u1"}, nil)
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if waited := time.Since(start); waited < 2*time.Second {
		t.Fatalf("handed out after %s, before the ready deadline", waited)
	}

	// Without the fallback the same server times out at MaxWait.
	f2 := newFakeAPI(t)
	f2.readyAfter, f2.readyDeadlineIn = -1, 2*time.Second
	cfg2 := f2.config()
	cfg2.MaxWait = time.Second
	h2 := newHarness(t, cfg2)
	if r := h2.create(2, []string{"u1"}, nil); r.status != runtime.CreateTimeout || !strings.Contains(r.err.Error(), "not ready within 1s") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
}

func TestReadyWaitDeadline(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config()
	cfg.AllowReadyDeadlineFallback = true
	h := newHarness(t, cfg)
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	plan := &createPlan{createdAt: t0, deadline: t0.Add(cfg.MaxWait)}
	at := func(d time.Duration) *ServerSession {
		deadline := plan.deadline.Add(d)
		return &ServerSession{Status: StatusActive, ReadyDeadlineAt: &deadline}
	}
	cases := []struct {
		name string
		last *ServerSession
		want time.Time
	}{
		{"not read yet", nil, plan.deadline},
		{"no deadline yet", &ServerSession{Status: StatusPending}, plan.deadline},
		{"deadline before MaxWait", at(-time.Second), plan.deadline},
		{"deadline after MaxWait", at(5 * time.Minute), plan.deadline.Add(5*time.Minute + cfg.PollInterval)},
		{"capped", at(time.Hour), plan.deadline.Add(maxReadyDeadlineWait)},
	}
	for _, c := range cases {
		if got := h.fm.readyWaitDeadline(plan, c.last); !got.Equal(c.want) {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	h.fm.cfg.AllowReadyDeadlineFallback = false
	if got := h.fm.readyWaitDeadline(plan, at(5*time.Minute)); !got.Equal(plan.deadline) {
		t.Errorf("fallback off: %s", got)
	}
}

func TestRPCsAcceptTheMatchID(t *testing.T) {
	f := newFakeAPI(t)
	h := newHarness(t, f.config())
	ctx := context.Background()
	update := h.init.rpcs[RPCUpdateInstance("")]
	del := h.init.rpcs[RPCDeleteInstance("")]

	odd := `docks "final" \ 2`
	r1 := h.create(4, []string{"u1"}, map[string]any{MetaMatchID: odd})
	r2 := h.create(4, []string{"u2"}, nil) // the game server gets the callback id as its match id
	d2, _ := DataOf(r2.info)
	if r1.status != runtime.CreateSuccess || r2.status != runtime.CreateSuccess || d2.MatchID == "" {
		t.Fatalf("creates %v %v data %+v", r1.err, r2.err, d2)
	}
	payload := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b)
	}

	if _, err := update(ctx, h.logger, nil, h.nk, payload(map[string]any{"match_id": odd, "player_count": 2})); err != nil {
		t.Fatal(err)
	}
	if info, _, _ := h.fm.store.get(ctx, r1.info.Id); info.PlayerCount != 2 {
		t.Fatalf("stored %+v", info)
	}
	// One escaped word, never a quoted phrase: Nakama indexes strings as keywords, which a phrase never matches.
	h.nk.mu.Lock()
	sent := h.nk.queries[len(h.nk.queries)-1]
	h.nk.mu.Unlock()
	if want := `+value.metadata.splattervault.match_id:docks\ \"final\"\ \\\ 2`; sent != want {
		t.Fatalf("query\n got %s\nwant %s", sent, want)
	}
	if _, err := update(ctx, h.logger, nil, h.nk, payload(map[string]any{"match_id": "nope", "player_count": 1})); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown match id: %v", err)
	}
	if _, err := update(ctx, h.logger, nil, h.nk, `{"player_count":1}`); err == nil || !strings.Contains(err.Error(), "match_id") {
		t.Fatalf("no id: %v", err)
	}

	// A match id the index does not find (Nakama indexes one that looks like a date as a date): found by its session name.
	h.nk.mu.Lock()
	h.nk.indexMisses = true
	h.nk.mu.Unlock()
	if _, err := update(ctx, h.logger, nil, h.nk, payload(map[string]any{"match_id": odd, "player_count": 3})); err != nil {
		t.Fatal(err)
	}
	if info, _, _ := h.fm.store.get(ctx, r1.info.Id); info.PlayerCount != 3 {
		t.Fatalf("stored %+v", info)
	}
	h.nk.mu.Lock()
	h.nk.indexMisses = false
	h.nk.mu.Unlock()

	if _, err := del(ctx, h.logger, nil, h.nk, payload(map[string]any{"match_id": d2.MatchID})); err != nil {
		t.Fatal(err)
	}
	if _, _, stops, _ := f.snapshot(); !reflect.DeepEqual(stops, []int64{502}) {
		t.Fatalf("stops %v", stops)
	}
	if _, err := h.fm.Get(ctx, r2.info.Id); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("Get after the delete RPC: %v", err)
	}
}
