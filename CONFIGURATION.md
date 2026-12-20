# SplatterVault Fleet Manager configuration

The fleet manager is configured from the Nakama runtime environment: `runtime.env` in the Nakama config file, or
`--runtime.env "KEY=value"` on the command line. `splattervault.ConfigFromEnv` reads it; code can also fill a
`splattervault.Config` (start from `splattervault.DefaultConfig()`) and pass it to `NewFleetManager`, which validates
it. An invalid configuration stops the module from loading, with a message that names the setting (never the key).

Durations take a Go duration (`2s`, `500ms`, `5m`) or a plain number of seconds (`300`).

## Settings

| Variable | Default | What it does |
|---|---|---|
| `SPLATTERVAULT_API_KEY` | (required) | Your SplatterVault organization API key (`sv_org_...`) with **Create sessions** and **Stop own sessions only**. Sent only in the `X-API-Key` header; never logged. |
| `SPLATTERVAULT_GAME_KEY` | (required) | Your game's key from the SplatterVault game console (sent as `gameTypeConfigKey`). |
| `SPLATTERVAULT_DEFAULT_AREA` | `us-east` | Where servers start when Create names no region: an area id (`us-east`, `us-central`, `us-west`, `europe`, `southeast-asia`, `south-asia`, `oceania`; `latam` where SplatterVault enabled it for your game), a region code such as `NYC3`, or `AUTO` (the region nearest the players; needs their addresses). |
| `SPLATTERVAULT_POLL_INTERVAL` | `2s` | Wait between two reads of a starting session (at least 100 ms). |
| `SPLATTERVAULT_MAX_WAIT` | `300s` | How long Create waits for the game to be ready. After it, an Active session is stopped, one still starting is deleted, and the callback gets `CreateTimeout` (a session an earlier Create of the same match started is left running). With `SPLATTERVAULT_ALLOW_READY_DEADLINE_FALLBACK` Create may wait longer, see there. |
| `SPLATTERVAULT_REQUEST_TIMEOUT` | `10s` | Timeout of one SplatterVault request. |
| `SPLATTERVAULT_IDLE_TIMEOUT_MINUTES` | `15` | A server with no players for this many minutes stops itself (5-1440; `0` leaves `idleTimeoutMinutes` out of the request). The safety net for a server nobody joined. |
| `SPLATTERVAULT_AUTO_DESTROY_ON_PROCESS_EXIT` | `true` | The session ends when your game server process exits. |
| `SPLATTERVAULT_SERVER_SIZE_ID` | (game default) | One of the game's server sizes (the ids are on the game's SDK tab in the game console). |
| `SPLATTERVAULT_CHANNEL` | (game default) | A rooms build channel whose build the servers run. |
| `SPLATTERVAULT_LAUNCH_ARGS` | none | Fixed launch-argument values for every server, a JSON object keyed by the exact flag declared on the game's Arguments tab: `{"-mode":"ranked","-bots":4}`. Undeclared flags are ignored by SplatterVault. |
| `SPLATTERVAULT_MATCH_ID_ARG` | none | A launch argument (such as `-matchId`) that receives the match id. Declare it on the Arguments tab first. |
| `SPLATTERVAULT_MAX_PLAYERS_ARG` | none | A launch argument that receives Create's `maxPlayers`. |
| `SPLATTERVAULT_FRIENDLY_NAME_PREFIX` | `nk-` | The session name is this prefix plus the match id (at most 255 characters). It is how a create whose answer was lost, or a repeated create of the same match, finds its session: keep it stable and unique to this Nakama deployment. |
| `SPLATTERVAULT_REQUIRE_SECURE_URL` | `false` | Browser games: wait until the session has its `wss://` address (`connection.url`) before handing it out. |
| `SPLATTERVAULT_ALLOW_READY_DEADLINE_FALLBACK` | `false` | Also hand out a server whose ready deadline has passed although its game never said it was ready (no Game Ready event). SplatterVault sets the deadline once the server is up: 300 s later (up to 600 s for games with browser players). That is always after `SPLATTERVAULT_MAX_WAIT` counted from Create, so with this on, Create waits until one poll past the session's deadline, even past `SPLATTERVAULT_MAX_WAIT`, but never more than 15 minutes past it. Players may then get a server that is not accepting them yet. |
| `SPLATTERVAULT_SYNC_INTERVAL` | `60s` | How often stored instances are checked against SplatterVault's open sessions to forget those that ended. Empty or `0` turns it off. |
| `SPLATTERVAULT_RESERVATION_TTL` | `60s` | How long a `Join` (or Create) seat reservation holds. |
| `SPLATTERVAULT_CAPTURE_PLAYER_IPS` | `true` | The sample `main.go` registers the after-authenticate hooks that record the players' addresses (`RegisterPlayerIPHooks`). Set `false` when your module has its own after-authenticate hooks and calls `CapturePlayerIP` from them. |
| `SPLATTERVAULT_API_URL` | `https://splattervault.com/rest` | The API base. https only; http is allowed only for `localhost`, `127.0.0.1` and `::1` (tests against a local mock). |

## Create metadata

`Create(ctx, maxPlayers, userIds, latencies, metadata, callback)` reads these optional metadata keys; the map is kept
in the instance's metadata and passed back to the callback on success, except `player_ips` (personal data: it is sent
to SplatterVault only, never stored with the instance).

| Key | Type | What it does |
|---|---|---|
| `match_id` | string | Names the session (`<prefix><match_id>`, cut to 255 bytes on a whole character) and goes to `SPLATTERVAULT_MATCH_ID_ARG`. With it, a repeated Create of the same match reuses the open session instead of starting a second server (and never ends that session). Without it, the callback id is used. Either way it is stored as `metadata.splattervault.match_id`, so the server RPCs can name the instance by it. |
| `region` | string | Area id, region code or `AUTO` for this server; wins over `latencies` and the default area. |
| `player_ips` | `[]string` | The players' public addresses (at most 32 are sent), instead of the recorded ones. Taken out of the stored metadata. |
| `launch_args` | `map[string]string` or `map[string]any` | Launch-argument values for this server, on top of `SPLATTERVAULT_LAUNCH_ARGS`. |

Create returns, before the server is up: `callback_id`, `friendly_name` and `match_id`. It returns an error (and never
calls the callback) for invalid input: an empty user id, more users than `maxPlayers`, metadata of the wrong type, or
a fleet manager that is not initialized or is shutting down.

## Server-to-server RPCs

Registered by `Init`, namespaced when the fleet manager is registered with `RegisterFleetManagerByName(name, ...)`
(`splattervault_<name>_update_instance`). They refuse calls made with a player session: call them with the Nakama
`http_key`. That key allows every server-to-server RPC of the Nakama, so keep it on your game servers only and rotate
it if it leaks.

Each names the instance by `"id"` (the SplatterVault session id) or `"match_id"` (Create's match id, what
`SPLATTERVAULT_MATCH_ID_ARG` gives the server); `id` wins when both are given. An instance this Nakama does not store
gets "instance not found".

| RPC | Payload | Effect |
|---|---|---|
| `splattervault_update_instance` | `{"match_id":"<match id>","player_count":3,"metadata":{...}}` or `{"id":"<session id>",...}` | `Update`: sets the player count, merges metadata. |
| `splattervault_delete_instance` | `{"match_id":"<match id>"}` or `{"id":"<session id>"}` | `Delete`: ends the session and forgets the instance. |

## Storage

| Name | What |
|---|---|
| `splattervault_instances` (`splattervault_<name>_instances`) | One system-owned object per instance (key = session id), not readable by clients. |
| `splattervault_instances_idx` | Storage index over it (fields `id`, `create_time`, `status`, `player_count`, `metadata`) used by `List` and by the server RPCs to find an instance by `match_id`. |
| `splattervault_player_ip` / key `ip` | Each player's last recorded address, owned by the player with read and write permission 0 (server only). |

## Metrics

`splattervault_create` (counter, tag `result`: `success`, `timeout`, `error`), `splattervault_ready_time` (timer: from
Create to ready), `splattervault_instances` (gauge, set by the sync).
