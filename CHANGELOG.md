# Changelog

## 0.1.0 - 2026-12-21

First release, for Nakama 3.43.1 (`github.com/heroiclabs/nakama-common v1.50.0`, Go 1.27.5).

- Fleet Manager (`runtime.FleetManagerInitializer`) that starts a SplatterVault credit session per match, waits until
  the game server on it is ready, and hands its address and port to Nakama.
- One server per match: a Create with a `match_id` reuses the open session already started for that match.
- Player notifications: 7301 with the server address when it is ready, 7302 when it was not ready in time, 7303 when
  it could not be started.
- Server-to-server RPCs `splattervault_update_instance` and `splattervault_delete_instance` (Nakama `http_key`), by
  session id or match id.
- End-to-end test in a real Nakama 3.43.1 with the SplatterVault API mock: two players matchmake and get the same
  server, then the update and delete RPCs run and the session ends.
