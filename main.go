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

// Command main is a sample Nakama Go runtime module: it registers the SplatterVault fleet manager and starts a
// SplatterVault server for every match the Nakama matchmaker makes. Build it as a plugin:
//
//	go build -trimpath -buildmode=plugin -o ./backend.so
//
// Copy it into your own module and change matchmakerMatched to suit your game.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/splattervault/nakama-fleetmanager/splattervault"
)

// Notification codes the sample sends to the matched players (positive: Nakama reserves codes <= 0).
const (
	NotificationServerReady   = 7301
	NotificationServerTimeout = 7302
	NotificationServerFailed  = 7303

	notificationSubject = "splattervault_server"
)

// InitModule is called by Nakama when it loads the plugin.
//
//goland:noinspection GoUnusedExportedFunction
func InitModule(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, initializer runtime.Initializer) error {
	start := time.Now()

	env, ok := ctx.Value(runtime.RUNTIME_CTX_ENV).(map[string]string)
	if !ok {
		return errors.New("expects the runtime env in the context")
	}
	cfg, err := splattervault.ConfigFromEnv(env)
	if err != nil {
		// The error never contains the API key.
		logger.WithField("error", err.Error()).Error("SplatterVault fleet manager configuration is invalid")
		return err
	}

	fm, err := splattervault.NewFleetManager(ctx, logger, nk, cfg)
	if err != nil {
		return err
	}
	if err := initializer.RegisterFleetManager(fm); err != nil {
		logger.WithField("error", err.Error()).Error("Could not register the SplatterVault fleet manager")
		return err
	}
	// Nakama keeps a single shutdown hook: if you register your own, call fm.Shutdown(ctx) from it.
	if err := initializer.RegisterShutdown(func(ctx context.Context, _ runtime.Logger, _ *sql.DB, _ runtime.NakamaModule) {
		fm.Shutdown(ctx)
	}); err != nil {
		return err
	}

	if cfg.CapturePlayerIPs {
		// Records each player's public address when they sign in, so servers start in the region nearest the
		// matched players. This takes Nakama's after-authenticate hooks: if your module has its own, call
		// splattervault.CapturePlayerIP from them instead.
		if err := splattervault.RegisterPlayerIPHooks(initializer); err != nil {
			return err
		}
	}

	if err := initializer.RegisterMatchmakerMatched(matchmakerMatched); err != nil {
		return err
	}

	logger.Info("SplatterVault fleet manager module loaded in %s", time.Since(start).Round(time.Millisecond))
	return nil
}

// matchmakerMatched starts a SplatterVault server for the matched players and tells them where it is with an
// in-app notification once the game on it says it is ready. Returning "" lets Nakama hand the players their
// matchmaker token as usual; the game server, not Nakama, hosts the match.
func matchmakerMatched(ctx context.Context, logger runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, entries []runtime.MatchmakerEntry) (string, error) {
	userIDs := make([]string, 0, len(entries))
	tickets := make([]string, 0, len(entries))
	for _, e := range entries {
		userIDs = append(userIDs, e.GetPresence().GetUserId())
		tickets = append(tickets, e.GetTicket())
	}

	metadata := map[string]any{
		// A stable id: a repeated Create of this match finds its server instead of starting a second one.
		splattervault.MetaMatchID: matchIDFor(tickets),
	}
	// Players who matchmade with the same "region" string property (an area id such as us-east, or a region code)
	// get a server there; otherwise SPLATTERVAULT_DEFAULT_AREA applies.
	if region := commonStringProperty(entries, "region"); region != "" {
		metadata[splattervault.MetaRegion] = region
	}

	// The callback runs after this hook has returned: keep the values, drop the cancellation.
	notifyCtx := context.WithoutCancel(ctx)
	matchID := metadata[splattervault.MetaMatchID].(string)
	callback := func(status runtime.FmCreateStatus, info *runtime.InstanceInfo, _ []*runtime.SessionInfo, _ map[string]any, createErr error) {
		switch status {
		case runtime.CreateSuccess:
			content := serverReadyContent(matchID, info)
			notify(notifyCtx, logger, nk, userIDs, NotificationServerReady, content)
		case runtime.CreateTimeout:
			logger.WithField("match_id", matchID).WithField("error", errText(createErr)).Warn("SplatterVault server was not ready in time")
			notify(notifyCtx, logger, nk, userIDs, NotificationServerTimeout, map[string]any{"match_id": matchID})
		default:
			logger.WithField("match_id", matchID).WithField("error", errText(createErr)).Error("SplatterVault server could not be started")
			notify(notifyCtx, logger, nk, userIDs, NotificationServerFailed, map[string]any{"match_id": matchID})
		}
	}

	if _, err := nk.GetFleetManager().Create(ctx, len(entries), userIDs, nil, metadata, callback); err != nil {
		logger.WithField("match_id", matchID).WithField("error", err.Error()).Error("SplatterVault fleet manager refused the create")
		notify(notifyCtx, logger, nk, userIDs, NotificationServerFailed, map[string]any{"match_id": matchID})
	}
	return "", nil
}

// serverReadyContent is what the players get: the address and port to connect to, and for browser games the
// wss:// url; the join code and password when the game uses them.
func serverReadyContent(matchID string, info *runtime.InstanceInfo) map[string]any {
	content := map[string]any{
		"match_id":    matchID,
		"instance_id": info.Id,
	}
	if c := info.ConnectionInfo; c != nil {
		content["ip"] = c.IpAddress
		content["dns_name"] = c.DnsName
		content["port"] = c.Port
		host := c.IpAddress
		if host == "" {
			host = c.DnsName
		}
		content["host"] = host
	}
	if data, ok := splattervault.DataOf(info); ok {
		content["session_id"] = data.SessionID
		content["region"] = data.Region
		if data.URL != "" {
			content["url"] = data.URL
		}
		if data.Code != "" {
			content["code"] = data.Code
		}
		if data.Password != "" {
			content["password"] = data.Password
		}
	}
	return content
}

// notify sends a persistent notification: a player who was offline or reconnecting while the server started still
// gets it (when the socket is back, or by listing notifications).
func notify(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, userIDs []string, code int, content map[string]any) {
	for _, userID := range userIDs {
		if err := nk.NotificationSend(ctx, userID, notificationSubject, content, code, "", true); err != nil {
			logger.WithField("user_id", userID).WithField("error", err.Error()).Warn("Could not send the SplatterVault server notification")
		}
	}
}

// matchIDFor is a short stable id for the match: the hash of its sorted matchmaker tickets.
func matchIDFor(tickets []string) string {
	sorted := append([]string(nil), tickets...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	return hex.EncodeToString(sum[:12])
}

// commonStringProperty is the string property every entry has with the same value, or "".
func commonStringProperty(entries []runtime.MatchmakerEntry, key string) string {
	value := ""
	for i, e := range entries {
		v, _ := e.GetProperties()[key].(string)
		v = strings.TrimSpace(v)
		if v == "" || (i > 0 && v != value) {
			return ""
		}
		value = v
	}
	return value
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// main is never called: Nakama loads the plugin and calls InitModule. It lets `go build ./...` and `go vet` work.
func main() {}
