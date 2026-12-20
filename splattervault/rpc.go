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
	"strings"

	"github.com/heroiclabs/nakama-common/runtime"
)

// gRPC status codes used by the RPC errors.
const (
	codeInvalidArgument  = 3
	codeNotFound         = 5
	codePermissionDenied = 7
	codeInternal         = 13
)

// RPCUpdateInstance is the id of the server-to-server RPC a game server calls to report its player count:
// {"id": "<session id>" or "match_id": "<match id>", "player_count": 3, "metadata": {...}}. Call it with the Nakama
// http_key, never a user session.
func RPCUpdateInstance(namespace string) string { return namespaced(namespace, "update_instance") }

// RPCDeleteInstance is the id of the server-to-server RPC a game server calls when its match is over: {"id": "<session
// id>"} or {"match_id": "<match id>"}. It ends the SplatterVault session (the server stops) and forgets the instance.
func RPCDeleteInstance(namespace string) string { return namespaced(namespace, "delete_instance") }

// instanceRef names an instance by its session id or by its match id (what SPLATTERVAULT_MATCH_ID_ARG gives the game
// server).
type instanceRef struct {
	ID      string `json:"id"`
	MatchID string `json:"match_id"`
}

type updateInstanceRequest struct {
	instanceRef
	PlayerCount int            `json:"player_count"`
	Metadata    map[string]any `json:"metadata"`
}

type deleteInstanceRequest struct {
	instanceRef
}

func (r instanceRef) named() bool {
	return strings.TrimSpace(r.ID) != "" || strings.TrimSpace(r.MatchID) != ""
}

// resolve is the session id of the instance the request names; the id wins when both are given.
func (fm *FleetManager) resolve(ctx context.Context, r instanceRef) (string, error) {
	if id := strings.TrimSpace(r.ID); id != "" {
		return id, nil
	}
	return fm.instanceIDByMatch(ctx, r.MatchID)
}

func serverToServer(ctx context.Context) error {
	if userID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string); userID != "" {
		return runtime.NewError("server authentication required", codePermissionDenied)
	}
	return nil
}

func (fm *FleetManager) rpcUpdateInstance(ctx context.Context, logger runtime.Logger, _ *sql.DB, _ runtime.NakamaModule, payload string) (string, error) {
	if err := serverToServer(ctx); err != nil {
		return "", err
	}
	var req updateInstanceRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil || !req.named() || req.PlayerCount < 0 {
		return "", runtime.NewError(`expects {"id": "<session id>" or "match_id": "<match id>", "player_count": <n>, "metadata": {...}}`, codeInvalidArgument)
	}
	id, err := fm.resolve(ctx, req.instanceRef)
	if err == nil {
		err = fm.Update(ctx, id, req.PlayerCount, req.Metadata)
	}
	if err != nil {
		if errors.Is(err, ErrInstanceNotFound) {
			return "", runtime.NewError("instance not found", codeNotFound)
		}
		fm.logger.WithField("session_id", id).WithField("error", err.Error()).Error("Could not update the SplatterVault instance")
		return "", runtime.NewError("could not update the instance", codeInternal)
	}
	return "{}", nil
}

func (fm *FleetManager) rpcDeleteInstance(ctx context.Context, logger runtime.Logger, _ *sql.DB, _ runtime.NakamaModule, payload string) (string, error) {
	if err := serverToServer(ctx); err != nil {
		return "", err
	}
	var req deleteInstanceRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil || !req.named() {
		return "", runtime.NewError(`expects {"id": "<session id>"} or {"match_id": "<match id>"}`, codeInvalidArgument)
	}
	id, err := fm.resolve(ctx, req.instanceRef)
	if err == nil {
		err = fm.Delete(ctx, id)
	}
	if err != nil {
		if errors.Is(err, ErrInstanceNotFound) {
			return "", runtime.NewError("instance not found", codeNotFound)
		}
		fm.logger.WithField("session_id", id).WithField("error", err.Error()).Error("Could not delete the SplatterVault instance")
		return "", runtime.NewError("could not delete the instance", codeInternal)
	}
	return "{}", nil
}

func unmarshalInstance(value string, info *runtime.InstanceInfo) error {
	if err := json.Unmarshal([]byte(value), info); err != nil {
		return fmt.Errorf("splattervault: unreadable stored instance: %w", err)
	}
	return nil
}
