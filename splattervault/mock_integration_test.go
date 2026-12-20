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

// Integration tests against the shared SplatterVault SDK mock (tools/sdk-mock/server.mjs, Node 18+). They are
// skipped when node is not installed or SPLATTERVAULT_SKIP_MOCK=1. SPLATTERVAULT_SDK_MOCK points at another copy.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

const mockGameKey = "org_SvMockGame_1763164800000_5eed0001"

type sdkMock struct {
	t    *testing.T
	base string // http://127.0.0.1:<port>
}

func startSDKMock(t *testing.T) *sdkMock {
	t.Helper()
	if os.Getenv("SPLATTERVAULT_SKIP_MOCK") == "1" {
		t.Skip("SPLATTERVAULT_SKIP_MOCK=1")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := os.Getenv("SPLATTERVAULT_SDK_MOCK")
	if script == "" {
		script = filepath.Join("..", "tools", "sdk-mock", "server.mjs")
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("no SDK mock at %s", script)
	}

	cmd := exec.Command(node, script, "--port", "0", "--host", "127.0.0.1", "--quiet", "--exit-on-stdin-close")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
		}
	})

	listening := regexp.MustCompile(`listening on (http://[^ ]+)/rest`)
	found := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if m := listening.FindStringSubmatch(scanner.Text()); m != nil {
				found <- m[1]
			}
		}
	}()
	select {
	case base := <-found:
		return &sdkMock{t: t, base: base}
	case <-time.After(15 * time.Second):
		t.Fatal("the SDK mock did not start")
	}
	return nil
}

func (m *sdkMock) control(method, path string, body any) map[string]any {
	m.t.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, m.base+path, reader)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		m.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		m.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
	}
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

func (m *sdkMock) config() Config {
	cfg := DefaultConfig()
	cfg.APIKey = "sv_org_MOCKKEY_never_logged_0123456789abcdef"
	cfg.GameKey = mockGameKey
	cfg.APIBaseURL = m.base + "/rest"
	cfg.PollInterval = 100 * time.Millisecond
	cfg.MaxWait = 3 * time.Second
	cfg.SyncInterval = 0
	return cfg
}

// sessions is GET /__mock/sessions: every session with the create body as sent.
func (m *sdkMock) sessions() []map[string]any {
	out := m.control(http.MethodGet, "/__mock/sessions", nil)
	var list []map[string]any
	for _, s := range out["sessions"].([]any) {
		list = append(list, s.(map[string]any))
	}
	return list
}

func TestSDKMock(t *testing.T) {
	mock := startSDKMock(t)

	t.Run("ready server, then Delete stops it", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		cfg := mock.config()
		cfg.MatchIDArg = "-matchId"
		h := newHarness(t, cfg)
		ctx := context.Background()
		_ = RecordPlayerIP(ctx, h.nk, user1, "203.0.113.20")
		_ = RecordPlayerIP(ctx, h.nk, user2, "203.0.113.21")

		r := h.create(2, []string{user1, user2}, map[string]any{MetaMatchID: "mock-1"})
		if r.status != runtime.CreateSuccess || r.err != nil {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
		data, _ := DataOf(r.info)
		if r.info.ConnectionInfo == nil || !strings.HasPrefix(r.info.ConnectionInfo.IpAddress, "203.0.113.") || r.info.ConnectionInfo.Port != 8100 ||
			data.Code == "" || data.Password != data.Code || data.Ports["game"] != 8100 || data.Region != "NYC3" {
			t.Fatalf("instance %+v data %+v", r.info.ConnectionInfo, data)
		}

		sessions := mock.sessions()
		if len(sessions) != 1 {
			t.Fatalf("%d sessions", len(sessions))
		}
		req := sessions[0]["request"].(map[string]any)
		if req["gameTypeConfigKey"] != mockGameKey || req["region"] != "us-east" || req["friendlyName"] != "nk-mock-1" ||
			!reflect.DeepEqual(req["playerIps"], []any{"203.0.113.20", "203.0.113.21"}) ||
			!reflect.DeepEqual(req["environmentVariables"], map[string]any{"-matchId": "mock-1"}) {
			t.Fatalf("create request %v", req)
		}

		if err := h.fm.Delete(ctx, r.info.Id); err != nil {
			t.Fatal(err)
		}
		if s := mock.sessions()[0]; s["status"] != StatusNotActive || s["stopReason"] != "USER_REQUESTED" {
			t.Fatalf("after Delete: %v %v", s["status"], s["stopReason"])
		}
		assertKeyNotLogged(t, h, cfg.APIKey)
	})

	t.Run("never ready: timeout stops the session", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/sessions/config", map[string]any{"readyAfterPolls": nil})
		cfg := mock.config()
		cfg.MaxWait = time.Second
		h := newHarness(t, cfg)
		r := h.create(2, []string{"u1"}, nil)
		if r.status != runtime.CreateTimeout || !strings.Contains(r.err.Error(), "stopped") {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
		if s := mock.sessions()[0]; s["status"] != StatusNotActive {
			t.Fatalf("session %v", s["status"])
		}
	})

	t.Run("still starting at the deadline: deleted", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/sessions/config", map[string]any{"activeAfterPolls": nil, "readyAfterPolls": nil})
		cfg := mock.config()
		cfg.MaxWait = time.Second
		h := newHarness(t, cfg)
		r := h.create(2, []string{"u1"}, nil)
		if r.status != runtime.CreateTimeout || !strings.Contains(r.err.Error(), "deleted while still starting") {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
	})

	t.Run("429 is asked once more", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/fault", map[string]any{"match": "/credits/sessions", "method": "POST", "status": 429, "code": "api_key_rate_limit", "retryAfter": 0})
		h := newHarness(t, mock.config())
		r := h.create(2, []string{"u1"}, nil)
		if r.status != runtime.CreateSuccess {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
		if n := len(mock.sessions()); n != 1 {
			t.Fatalf("%d sessions", n)
		}
	})

	t.Run("lost create answer: found by name", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/fault", map[string]any{"match": "/credits/sessions", "method": "POST", "after": true, "drop": true})
		h := newHarness(t, mock.config())
		r := h.create(2, []string{"u1"}, map[string]any{MetaMatchID: "lost"})
		if r.status != runtime.CreateSuccess {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
		if n := len(mock.sessions()); n != 1 {
			t.Fatalf("%d sessions: the create was sent again", n)
		}
	})

	t.Run("ended before ready", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/sessions/config", map[string]any{"readyAfterPolls": nil, "endAfterPolls": 2, "stopReason": "PROCESS_EXIT"})
		h := newHarness(t, mock.config())
		r := h.create(2, []string{"u1"}, nil)
		if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "PROCESS_EXIT") {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
	})

	t.Run("Active before its game is ready: Get shows Pending, Join refuses", func(t *testing.T) {
		mock.control(http.MethodPost, "/__mock/reset", map[string]any{})
		mock.control(http.MethodPost, "/__mock/sessions/config", map[string]any{"readyAfterPolls": nil})
		cfg := mock.config()
		cfg.MaxWait = 2 * time.Second
		h := newHarness(t, cfg)
		results := h.createAsync(2, []string{"u1"}, nil)
		h.waitFor("an Active session", func() bool {
			s := mock.sessions()
			return len(s) == 1 && s[0]["status"] == StatusActive
		})
		ctx := context.Background()
		all, err := h.fm.store.all(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("stored %v %d", err, len(all))
		}
		id := all[0].info.Id
		got, err := h.fm.Get(ctx, id)
		if err != nil || got.Status != StatusPending || got.ConnectionInfo != nil {
			t.Fatalf("Get: %v %+v", err, got)
		}
		if _, err := h.fm.Join(ctx, id, []string{"u2"}, nil); !errors.Is(err, ErrInstanceNotReady) {
			t.Fatalf("Join: %v", err)
		}
		if r := wait(t, results); r.status != runtime.CreateTimeout {
			t.Fatalf("status %v err %v", r.status, r.err)
		}
	})

	t.Run("the key is sent only as X-API-Key", func(t *testing.T) {
		out := mock.control(http.MethodGet, "/__mock/requests?path=/credits", nil)
		b, _ := json.Marshal(out)
		if strings.Contains(string(b), "MOCKKEY") {
			t.Fatal("the key is in a request path, query or body")
		}
	})
}

func assertKeyNotLogged(t *testing.T, h *harness, key string) {
	t.Helper()
	if strings.Contains(h.logger.text(), key) {
		t.Fatalf("the key is in the logs:\n%s", h.logger.text())
	}
}
