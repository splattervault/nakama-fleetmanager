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
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeNK is the part of runtime.NakamaModule the fleet manager uses: storage (with version checks), the storage
// index (the objects of the indexed collection that match the query, see matchesQuery) and metrics.
type fakeNK struct {
	runtime.NakamaModule

	mu       sync.Mutex
	objects  map[string]*api.StorageObject
	version  int
	indexes  map[string]string // index name -> collection
	counters map[string]int64
	queries  []string
	// indexMisses makes every index query find nothing (as a match id Nakama indexed as a date would).
	indexMisses bool
}

func newFakeNK() *fakeNK {
	return &fakeNK{objects: map[string]*api.StorageObject{}, indexes: map[string]string{}, counters: map[string]int64{}}
}

func objKey(collection, userID, key string) string { return collection + "|" + userID + "|" + key }

func (n *fakeNK) StorageRead(_ context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	// As Nakama: one user id that is not a UUID fails the whole read.
	for _, r := range reads {
		if r.UserID != "" && !isUUID(r.UserID) {
			return nil, errors.New("expects an empty or valid user id")
		}
	}
	var out []*api.StorageObject
	for _, r := range reads {
		if o, ok := n.objects[objKey(r.Collection, r.UserID, r.Key)]; ok {
			out = append(out, proto.Clone(o).(*api.StorageObject))
		}
	}
	return out, nil
}

func (n *fakeNK) StorageWrite(_ context.Context, writes []*runtime.StorageWrite) ([]*api.StorageObjectAck, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, w := range writes {
		existing, ok := n.objects[objKey(w.Collection, w.UserID, w.Key)]
		if w.Version == "*" && ok {
			return nil, runtime.ErrStorageRejectedVersion
		}
		if w.Version != "" && w.Version != "*" && (!ok || existing.Version != w.Version) {
			return nil, runtime.ErrStorageRejectedVersion
		}
	}
	acks := make([]*api.StorageObjectAck, 0, len(writes))
	for _, w := range writes {
		n.version++
		k := objKey(w.Collection, w.UserID, w.Key)
		created := timestamppb.Now()
		if existing, ok := n.objects[k]; ok {
			created = existing.CreateTime
		}
		n.objects[k] = &api.StorageObject{
			Collection: w.Collection, Key: w.Key, UserId: w.UserID, Value: w.Value,
			Version: strconv.Itoa(n.version), PermissionRead: int32(w.PermissionRead), PermissionWrite: int32(w.PermissionWrite),
			CreateTime: created, UpdateTime: timestamppb.Now(),
		}
		acks = append(acks, &api.StorageObjectAck{Collection: w.Collection, Key: w.Key, Version: strconv.Itoa(n.version)})
	}
	return acks, nil
}

func (n *fakeNK) StorageDelete(_ context.Context, deletes []*runtime.StorageDelete) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, d := range deletes {
		delete(n.objects, objKey(d.Collection, d.UserID, d.Key))
	}
	return nil
}

func (n *fakeNK) collection(collection, userID string) []*api.StorageObject {
	var out []*api.StorageObject
	for _, o := range n.objects {
		if o.Collection == collection && (userID == "" || o.UserId == userID) {
			out = append(out, proto.Clone(o).(*api.StorageObject))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (n *fakeNK) StorageList(_ context.Context, _, userID, collection string, _ int, _ string) ([]*api.StorageObject, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.collection(collection, userID), "", nil
}

func (n *fakeNK) StorageIndexList(_ context.Context, _, indexName, query string, limit int, _ []string, _ string) (*api.StorageObjects, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.queries = append(n.queries, query)
	collection, ok := n.indexes[indexName]
	if !ok {
		return nil, "", fmt.Errorf("no index %q", indexName)
	}
	var objects []*api.StorageObject
	for _, o := range n.collection(collection, "") {
		match, err := matchesQuery(o.Value, query)
		if err != nil {
			return nil, "", err
		}
		if match && (!n.indexMisses || query == "") {
			objects = append(objects, o)
		}
	}
	if len(objects) > limit {
		objects = objects[:limit]
	}
	return &api.StorageObjects{Objects: objects}, "", nil
}

// matchesQuery evaluates the storage index queries the tests send: "" or "*" (everything), and required terms
// +value.<path>:<word> (reserved characters escaped with \) and +value.<path>:>=<number>. Anything else is an error,
// so a test notices a query the fake cannot judge. A quoted phrase is an error too: Nakama indexes strings as keywords,
// and a phrase query never matches one.
func matchesQuery(value, query string) (bool, error) {
	query = strings.TrimSpace(query)
	if query == "" || query == "*" {
		return true, nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(value), &doc); err != nil {
		return false, err
	}
	for i := 0; i < len(query); {
		if query[i] == ' ' {
			i++
			continue
		}
		if !strings.HasPrefix(query[i:], "+value.") {
			return false, fmt.Errorf("fake index: unsupported query %q", query)
		}
		i += len("+value.")
		colon := strings.IndexByte(query[i:], ':')
		if colon < 0 {
			return false, fmt.Errorf("fake index: unsupported query %q", query)
		}
		path := strings.Split(query[i:i+colon], ".")
		i += colon + 1
		if strings.HasPrefix(query[i:], `"`) {
			return false, fmt.Errorf("fake index: a phrase never matches a keyword field: %q", query)
		}
		atLeast := strings.HasPrefix(query[i:], ">=")
		if atLeast {
			i += 2
		}
		var b strings.Builder
		for ; i < len(query) && query[i] != ' '; i++ {
			if query[i] == '\\' && i+1 < len(query) {
				i++
			}
			b.WriteByte(query[i])
		}
		want := b.String()
		var got any = doc
		for _, key := range path {
			m, ok := got.(map[string]any)
			if !ok {
				return false, nil
			}
			got = m[key]
		}
		switch g := got.(type) {
		case string:
			if atLeast || g != want {
				return false, nil
			}
		case float64:
			w, err := strconv.ParseFloat(want, 64)
			if err != nil || (atLeast && g < w) || (!atLeast && g != w) {
				return false, nil
			}
		default:
			return false, nil
		}
	}
	return true, nil
}

func (n *fakeNK) MetricsCounterAdd(name string, tags map[string]string, delta int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.counters[name+"/"+tags["result"]] += delta
}

func (n *fakeNK) MetricsTimerRecord(string, map[string]string, time.Duration) {}
func (n *fakeNK) MetricsGaugeSet(string, map[string]string, float64)          {}

func (n *fakeNK) count(collection string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.collection(collection, ""))
}

// fakeInitializer records the storage index, the RPCs and the after-hooks.
type fakeInitializer struct {
	runtime.Initializer
	nk         *fakeNK
	rpcs       map[string]func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, string) (string, error)
	hooks      int
	deviceHook func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, *api.Session, *api.AuthenticateDeviceRequest) error
}

func newFakeInitializer(nk *fakeNK) *fakeInitializer {
	return &fakeInitializer{nk: nk, rpcs: map[string]func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, string) (string, error){}}
}

func (i *fakeInitializer) RegisterStorageIndex(name, collection, _ string, _ []string, _ []string, _ int, _ bool) error {
	i.nk.mu.Lock()
	defer i.nk.mu.Unlock()
	i.nk.indexes[name] = collection
	return nil
}

func (i *fakeInitializer) RegisterRpc(id string, fn func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, string) (string, error)) error {
	i.rpcs[id] = fn
	return nil
}

type afterFn[T any] = func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, *api.Session, T) error

func (i *fakeInitializer) RegisterAfterAuthenticateDevice(fn func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, *api.Session, *api.AuthenticateDeviceRequest) error) error {
	i.hooks++
	i.deviceHook = fn
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateCustom(afterFn[*api.AuthenticateCustomRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateEmail(afterFn[*api.AuthenticateEmailRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateApple(afterFn[*api.AuthenticateAppleRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateFacebook(afterFn[*api.AuthenticateFacebookRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateFacebookInstantGame(afterFn[*api.AuthenticateFacebookInstantGameRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateGameCenter(afterFn[*api.AuthenticateGameCenterRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateGoogle(afterFn[*api.AuthenticateGoogleRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticateSteam(afterFn[*api.AuthenticateSteamRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterAuthenticate(afterFn[*api.AuthenticateRequest]) error {
	i.hooks++
	return nil
}
func (i *fakeInitializer) RegisterAfterSessionRefresh(afterFn[*api.SessionRefreshRequest]) error {
	i.hooks++
	return nil
}

// createResult is one callback invocation.
type createResult struct {
	status   runtime.FmCreateStatus
	info     *runtime.InstanceInfo
	sessions []*runtime.SessionInfo
	metadata map[string]any
	err      error
}

// fakeCallbacks is a runtime.FmCallbackHandler that reports every invocation on a channel.
type fakeCallbacks struct {
	mu      sync.Mutex
	next    int
	fns     map[string]runtime.FmCreateCallbackFn
	invoked int
}

func newFakeCallbacks() *fakeCallbacks {
	return &fakeCallbacks{fns: map[string]runtime.FmCreateCallbackFn{}}
}

func (c *fakeCallbacks) GenerateCallbackId() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	return fmt.Sprintf("cb-%04d", c.next)
}

func (c *fakeCallbacks) SetCallback(id string, fn runtime.FmCreateCallbackFn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fns[id] = fn
}

func (c *fakeCallbacks) InvokeCallback(id string, status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, metadata map[string]any, err error) {
	c.mu.Lock()
	fn := c.fns[id]
	delete(c.fns, id)
	c.invoked++
	c.mu.Unlock()
	if fn != nil {
		fn(status, info, sessions, metadata, err)
	}
}

// fakeLogger keeps every line (message and fields) so tests can search them.
type fakeLogger struct {
	sink   *logSink
	fields map[string]any
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func newFakeLogger() *fakeLogger { return &fakeLogger{sink: &logSink{}, fields: map[string]any{}} }

func (l *fakeLogger) log(level, format string, v ...any) {
	keys := make([]string, 0, len(l.fields))
	for k := range l.fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(level + " " + fmt.Sprintf(format, v...))
	for _, k := range keys {
		fmt.Fprintf(&b, " %s=%v", k, l.fields[k])
	}
	l.sink.mu.Lock()
	l.sink.lines = append(l.sink.lines, b.String())
	l.sink.mu.Unlock()
}

func (l *fakeLogger) Debug(format string, v ...any) { l.log("DEBUG", format, v...) }
func (l *fakeLogger) Info(format string, v ...any)  { l.log("INFO", format, v...) }
func (l *fakeLogger) Warn(format string, v ...any)  { l.log("WARN", format, v...) }
func (l *fakeLogger) Error(format string, v ...any) { l.log("ERROR", format, v...) }
func (l *fakeLogger) WithField(key string, v any) runtime.Logger {
	return l.WithFields(map[string]any{key: v})
}
func (l *fakeLogger) WithFields(fields map[string]any) runtime.Logger {
	merged := make(map[string]any, len(l.fields)+len(fields))
	for k, v := range l.fields {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	return &fakeLogger{sink: l.sink, fields: merged}
}
func (l *fakeLogger) Fields() map[string]any { return l.fields }

func (l *fakeLogger) text() string {
	l.sink.mu.Lock()
	defer l.sink.mu.Unlock()
	return strings.Join(l.sink.lines, "\n")
}

// harness is a fleet manager wired to the fakes.
type harness struct {
	t         *testing.T
	fm        *FleetManager
	nk        *fakeNK
	init      *fakeInitializer
	callbacks *fakeCallbacks
	logger    *fakeLogger
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	nk := newFakeNK()
	logger := newFakeLogger()
	fm, err := NewFleetManager(context.Background(), logger, nk, cfg)
	if err != nil {
		t.Fatalf("NewFleetManager: %v", err)
	}
	init := newFakeInitializer(nk)
	callbacks := newFakeCallbacks()
	if err := fm.Init(init, nk, callbacks, ""); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fm.Shutdown(ctx)
	})
	return &harness{t: t, fm: fm, nk: nk, init: init, callbacks: callbacks, logger: logger}
}

// Nakama user ids (UUIDs) for the tests: the players' recorded addresses are read only for those.
const (
	user1 = "11111111-1111-4111-8111-111111111111"
	user2 = "22222222-2222-4222-8222-222222222222"
	user3 = "33333333-3333-4333-8333-333333333333"
	user4 = "44444444-4444-4444-8444-444444444444"
)

// storeInstance stores an instance as a create would have, for a session the test made itself.
func (h *harness) storeInstance(id int64, status string, maxPlayers int, ready bool) {
	h.t.Helper()
	info := &runtime.InstanceInfo{Id: strconv.FormatInt(id, 10), CreateTime: time.Now().UTC(), Status: status, Metadata: map[string]any{}}
	data := &InstanceData{SessionID: id, MatchID: "m" + info.Id, MaxPlayers: maxPlayers}
	if ready {
		now := time.Now().UTC()
		data.ReadyAt = &now
	}
	setInstanceData(info, data, time.Now(), time.Minute)
	if err := h.fm.store.write(context.Background(), info, ""); err != nil {
		h.t.Fatal(err)
	}
}

// createAsync calls Create and returns the channel its callback reports on.
func (h *harness) createAsync(maxPlayers int, users []string, metadata map[string]any) <-chan createResult {
	h.t.Helper()
	results := make(chan createResult, 2)
	_, err := h.fm.Create(context.Background(), maxPlayers, users, nil, metadata, func(status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, md map[string]any, err error) {
		results <- createResult{status, info, sessions, md, err}
	})
	if err != nil {
		h.t.Fatalf("Create: %v", err)
	}
	return results
}

// waitFor polls cond for up to 10 s.
func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// create calls Create and waits for the callback.
func (h *harness) create(maxPlayers int, users []string, metadata map[string]any) createResult {
	h.t.Helper()
	results := make(chan createResult, 2)
	_, err := h.fm.Create(context.Background(), maxPlayers, users, nil, metadata, func(status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, md map[string]any, err error) {
		results <- createResult{status, info, sessions, md, err}
	})
	if err != nil {
		h.t.Fatalf("Create: %v", err)
	}
	select {
	case r := <-results:
		// Exactly one callback.
		select {
		case extra := <-results:
			h.t.Fatalf("callback invoked twice: %+v", extra)
		case <-time.After(50 * time.Millisecond):
		}
		return r
	case <-time.After(20 * time.Second):
		h.t.Fatal("no callback within 20s")
	}
	return createResult{}
}
