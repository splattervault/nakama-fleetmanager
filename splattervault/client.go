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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	apiKeyHeader   = "X-API-Key"
	maxMessageLen  = 300
	maxBodyBytes   = 4 << 20
	redactedMarker = "[redacted]"
)

// createSessionRequest is the body of POST /credits/sessions.
type createSessionRequest struct {
	GameTypeConfigKey        string            `json:"gameTypeConfigKey"`
	Region                   string            `json:"region,omitempty"`
	FriendlyName             string            `json:"friendlyName,omitempty"`
	PlayerIPs                []string          `json:"playerIps,omitempty"`
	EnvironmentVariables     map[string]string `json:"environmentVariables,omitempty"`
	ServerSizeID             int               `json:"serverSizeId,omitempty"`
	Channel                  string            `json:"channel,omitempty"`
	IdleTimeoutMinutes       int               `json:"idleTimeoutMinutes,omitempty"`
	AutoDestroyOnProcessExit bool              `json:"autoDestroyOnProcessExit"`
}

// outcome is how a SplatterVault request ended.
type outcome int

const (
	// outcomeOK is a 2xx answer.
	outcomeOK outcome = iota
	// outcomeHTTPError is a non-2xx answer.
	outcomeHTTPError
	// outcomeNoAnswer is a timeout or a network failure: a write may or may not have happened.
	outcomeNoAnswer
)

// apiResult is the result of one request. It never carries the API key.
type apiResult struct {
	outcome    outcome
	status     int
	message    string
	code       string
	retryAfter *time.Duration
	body       []byte
}

func (r apiResult) ok() bool { return r.outcome == outcomeOK }

// transient: worth asking again later (no answer, 408, 429 or 5xx).
func (r apiResult) transient() bool {
	return r.outcome == outcomeNoAnswer || (r.outcome == outcomeHTTPError && (r.status == 408 || r.status == 429 || r.status >= 500))
}

// retryableRefusal: a refusal that carried nothing out and may pass (408, 429, 503); a create can be sent once more.
func (r apiResult) retryableRefusal() bool {
	return r.outcome == outcomeHTTPError && (r.status == 408 || r.status == 429 || r.status == 503)
}

// outcomeUnknown: a write that may have been carried out (no answer, 500, 502, 504).
func (r apiResult) outcomeUnknown() bool {
	return r.outcome == outcomeNoAnswer || (r.outcome == outcomeHTTPError && (r.status == 500 || r.status == 502 || r.status == 504))
}

// describe is a one-line text for logs and errors; it never contains the key (the message was redacted when read).
func (r apiResult) describe() string {
	switch r.outcome {
	case outcomeNoAnswer:
		if r.message == "" {
			return "SplatterVault: no answer"
		}
		return "SplatterVault: " + r.message
	case outcomeOK:
		return fmt.Sprintf("SplatterVault %d: the answer could not be read", r.status)
	default:
		if r.code != "" {
			return fmt.Sprintf("SplatterVault %d (%s): %s", r.status, r.code, r.message)
		}
		return fmt.Sprintf("SplatterVault %d: %s", r.status, r.message)
	}
}

// client makes the SplatterVault calls with an organization API key in the X-API-Key header.
type client struct {
	http    *http.Client
	baseURL string
	apiKey  string
}

func newClient(baseURL, apiKey string, timeout time.Duration) *client {
	return &client{
		http: &http.Client{
			Timeout: timeout,
			// Never follow a redirect: the API key must only ever go to the configured API.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:  apiKey,
	}
}

// createSession is POST /credits/sessions: 201 with the new session.
func (c *client) createSession(ctx context.Context, body *createSessionRequest) (*ServerSession, apiResult) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, apiResult{outcome: outcomeNoAnswer, message: "could not encode the request"}
	}
	res := c.send(ctx, http.MethodPost, "/credits/sessions", payload)
	return readSession(res)
}

// listOpenSessions is GET /credits/sessions?status=Pending,Active. No organizationId is sent: an organization key
// then lists its own sessions, which needs no permission beyond Create sessions.
func (c *client) listOpenSessions(ctx context.Context) ([]ServerSession, apiResult) {
	res := c.send(ctx, http.MethodGet, "/credits/sessions?status="+url.QueryEscape(StatusPending+","+StatusActive), nil)
	if !res.ok() {
		return nil, res
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(res.body, &rows); err != nil {
		return nil, res
	}
	sessions := make([]ServerSession, 0, len(rows))
	for _, row := range rows {
		// One unreadable row must not hide the others.
		var s ServerSession
		if err := json.Unmarshal(row, &s); err == nil && s.ID > 0 {
			sessions = append(sessions, s)
		}
	}
	return sessions, res
}

// listOpenSessionIDs is the ids of the open sessions (the same GET /credits/sessions), for the sync. Only "id" is read
// from each row: a row whose other fields do not decode still names an open session, and the sync must not forget
// it. complete is false when a row has no usable id; the caller then cannot tell which sessions are open.
func (c *client) listOpenSessionIDs(ctx context.Context) (ids []int64, complete bool, res apiResult) {
	res = c.send(ctx, http.MethodGet, "/credits/sessions?status="+url.QueryEscape(StatusPending+","+StatusActive), nil)
	if !res.ok() {
		return nil, false, res
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(res.body, &rows); err != nil {
		return nil, false, res
	}
	ids = make([]int64, 0, len(rows))
	complete = true
	for _, raw := range rows {
		var row struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(raw, &row); err != nil || row.ID <= 0 {
			complete = false
			continue
		}
		ids = append(ids, row.ID)
	}
	return ids, complete, res
}

// getSession is GET /game-sessions/{id}?slim=true.
func (c *client) getSession(ctx context.Context, id int64) (*ServerSession, apiResult) {
	res := c.send(ctx, http.MethodGet, "/game-sessions/"+strconv.FormatInt(id, 10)+"?slim=true", nil)
	return readSession(res)
}

// stopSession is POST /credits/sessions/{id}/stop: only an Active session can be stopped (400 otherwise).
func (c *client) stopSession(ctx context.Context, id int64) apiResult {
	return c.send(ctx, http.MethodPost, "/credits/sessions/"+strconv.FormatInt(id, 10)+"/stop", []byte("{}"))
}

// deleteSession is DELETE /subscriptions/sessions/{id}: removes a session that is still Pending or Scheduled (any
// session type) and its server; 400 once it is Active.
func (c *client) deleteSession(ctx context.Context, id int64) apiResult {
	return c.send(ctx, http.MethodDelete, "/subscriptions/sessions/"+strconv.FormatInt(id, 10), nil)
}

func readSession(res apiResult) (*ServerSession, apiResult) {
	if !res.ok() || len(bytes.TrimSpace(res.body)) == 0 {
		return nil, res
	}
	var s ServerSession
	if err := json.Unmarshal(res.body, &s); err != nil {
		return nil, res
	}
	return &s, res
}

func (c *client) send(ctx context.Context, method, path string, body []byte) apiResult {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return apiResult{outcome: outcomeNoAnswer, message: "could not build the request"}
	}
	req.Header.Set(apiKeyHeader, c.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "splattervault-nakama-fleetmanager")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// The error text names the URL, never the header; it is still not passed on, only what kind of failure it was.
		var timeout interface{ Timeout() bool }
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (errors.As(err, &timeout) && timeout.Timeout()) {
			return apiResult{outcome: outcomeNoAnswer, message: "no answer in time"}
		}
		return apiResult{outcome: outcomeNoAnswer, message: "could not reach SplatterVault"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// The request was carried out but its answer was lost.
			return apiResult{outcome: outcomeNoAnswer, message: "the answer was cut off"}
		}
		data = nil
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return apiResult{outcome: outcomeOK, status: resp.StatusCode, body: data}
	}
	message, code := c.readError(resp, data)
	return apiResult{
		outcome:    outcomeHTTPError,
		status:     resp.StatusCode,
		message:    message,
		code:       code,
		retryAfter: readRetryAfter(resp),
	}
}

// readError takes the API's PlatformError message (or the raw text, or the status text) and removes the key from it
// before it is cut, so no part of the key survives at the cut.
func (c *client) readError(resp *http.Response, data []byte) (string, string) {
	var e struct {
		Message string `json:"message"`
		Error   any    `json:"error"`
		Code    string `json:"code"`
	}
	var text, code string
	if json.Unmarshal(data, &e) == nil {
		text = e.Message
		if text == "" {
			if s, ok := e.Error.(string); ok {
				text = s
			}
		}
		code = e.Code
	}
	if strings.TrimSpace(text) == "" {
		trimmed := strings.TrimSpace(string(data))
		if trimmed != "" && !strings.HasPrefix(trimmed, "<") {
			text = trimmed
		} else if resp.Status != "" {
			text = resp.Status
		} else {
			text = "HTTP " + strconv.Itoa(resp.StatusCode)
		}
	}
	text = shorten(c.redact(text))
	if code != "" {
		code = shorten(c.redact(code))
	}
	return text, code
}

func (c *client) redact(text string) string {
	return redactSecret(text, c.apiKey)
}

// redactSecret removes secret from text, then the text is safe to log.
func redactSecret(text, secret string) string {
	if secret == "" || text == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, redactedMarker)
}

func shorten(text string) string {
	text = strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(text))
	if len(text) <= maxMessageLen {
		return text
	}
	return cut(text, maxMessageLen) + "..."
}

func readRetryAfter(resp *http.Response) *time.Duration {
	h := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if h == "" {
		return nil
	}
	if secs, err := strconv.ParseFloat(h, 64); err == nil {
		d := time.Duration(max(secs, 0) * float64(time.Second))
		return &d
	}
	if at, err := http.ParseTime(h); err == nil {
		d := max(time.Until(at), 0)
		return &d
	}
	return nil
}
