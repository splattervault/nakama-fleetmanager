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

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

// CapturePlayerIP records the address of the user in ctx (a client request: an after-authenticate or after-refresh
// hook, an RPC). Use it from your own hooks when RegisterPlayerIPHooks would replace hooks you already have.
func CapturePlayerIP(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule) {
	userID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	clientIP, _ := ctx.Value(runtime.RUNTIME_CTX_CLIENT_IP).(string)
	if userID == "" || clientIP == "" {
		return
	}
	if err := RecordPlayerIP(ctx, nk, userID, clientIP); err != nil {
		// The address itself is never logged.
		logger.WithField("user_id", userID).WithField("error", err.Error()).Warn("splattervault: could not record the player's address")
	}
}

// RegisterPlayerIPHooks registers after-hooks on every authenticate route and on session refresh that record the
// player's public address (server-only storage, never shown to other players). Create sends the matched players'
// addresses as playerIps, so SplatterVault starts the server in the region of the area nearest them.
//
// Nakama keeps one after-hook per route: this replaces any after-authenticate or after-refresh hook registered
// before it, and a hook you register after it replaces this one. If you have your own, call CapturePlayerIP from
// them instead.
//
// Behind a load balancer Nakama must see the players' real addresses (X-Forwarded-For), or every player records the
// balancer's address.
func RegisterPlayerIPHooks(initializer runtime.Initializer) error {
	hook := func(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule) error {
		CapturePlayerIP(ctx, logger, nk)
		return nil
	}
	registrations := []func() error{
		func() error {
			return initializer.RegisterAfterAuthenticateDevice(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateDeviceRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateCustom(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateCustomRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateEmail(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateEmailRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateApple(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateAppleRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateFacebook(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateFacebookRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateFacebookInstantGame(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateFacebookInstantGameRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateGameCenter(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateGameCenterRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateGoogle(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateGoogleRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticateSteam(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateSteamRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterAuthenticate(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.AuthenticateRequest) error {
				return hook(ctx, l, nk)
			})
		},
		func() error {
			return initializer.RegisterAfterSessionRefresh(func(ctx context.Context, l runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *api.Session, _ *api.SessionRefreshRequest) error {
				return hook(ctx, l, nk)
			})
		},
	}
	for _, register := range registrations {
		if err := register(); err != nil {
			return err
		}
	}
	return nil
}
