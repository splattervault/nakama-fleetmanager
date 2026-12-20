# SplatterVault Fleet Manager for Nakama

A [Nakama](https://heroiclabs.com/nakama/) Fleet Manager plugin for [SplatterVault](https://splattervault.com)
dedicated game servers. When the Nakama matchmaker (or your own code) asks for a server, the plugin starts a
SplatterVault server for the match, waits until your game on it says it is ready, and hands its address and port to
Nakama, which tells the players where to connect.

It implements Nakama's [session-based multiplayer](https://heroiclabs.com/docs/nakama/concepts/multiplayer/session-based/)
Fleet Manager interface (`runtime.FleetManagerInitializer`), like the Amazon GameLift, Edgegap and i3D.net plugins.

- Targets **Nakama 3.43.1** (`github.com/heroiclabs/nakama-common v1.50.0`). Nakama loads Go plugins only when they are
  built with exactly the same Go version and dependency versions as the server: Go **1.27.5** for 3.43.1.
- Every server is a SplatterVault **credit session** billed to the organization of the API key, the same session the
  SplatterVault dashboard, SDKs and Unity Matchmaker module start.

## How it works

```
Nakama matchmaker ── MatchmakerMatched hook ── fm.Create(maxPlayers, userIds, metadata, callback)
                                                    │  returns at once (callback_id, friendly_name, match_id)
                                                    ▼
          POST /rest/credits/sessions  (X-API-Key: your org key; game key, area, the players' IPs, launch args)
                                                    │
          GET  /rest/game-sessions/{id}?slim=true   every SPLATTERVAULT_POLL_INTERVAL (2 s)
                 until status Active, ready == true and connection has a host and a port
                                                    │
          ready ──► callback(CreateSuccess, InstanceInfo{ConnectionInfo{IpAddress, DnsName, Port}, Metadata})
          not ready within SPLATTERVAULT_MAX_WAIT (300 s) ──► stop it (Active) or delete it (still starting),
                                                              callback(CreateTimeout)
                                                              (a session an earlier Create of the match started is
                                                              left running)
          refused / ended before ready ──► callback(CreateError)
```

Behaviour carried over from the SplatterVault Unity Matchmaker module:

- **Never two servers for one match.** With a `match_id` in the metadata (the sample derives one from the matchmaker
  tickets), Create first looks for an open session named `<prefix><match_id>` and reuses it, keeping its stored
  instance (player count, metadata, seats). A Create that only found the session never ends it, even when it gives
  up: the earlier Create may have handed it to players. A create whose answer was lost (timeout, dropped connection,
  500/502/504) is **never sent again**: the plugin looks the session up by its name instead (after 1, 2 and 4 seconds).
- **One retry** of a create refused with 408, 429 or 503, after `Retry-After` (1 s when absent), unless that wait
  runs past the deadline.
- **Clean-up past the deadline**: an Active session is stopped, one still starting is deleted (its start time is not
  billed), and a session that changed status in between is read again.
- **The API key is never logged** and never put in an error: text that comes back from the API is redacted before it
  is logged or handed to a callback, the key goes only in the `X-API-Key` header, redirects are never followed, and the
  base URL must be https (http only for localhost).

The instances are kept in Nakama storage (a system-owned collection with a storage index), as the Edgegap plugin
does, so `Get`, `List`, `Join`, `Update` and `Delete` work across a Nakama cluster.

## 1. Set up SplatterVault

1. **Your game** in the SplatterVault game console: a build uploaded and its launch arguments declared.
2. **A Game Ready event pattern.** In the game console, open your game's **Event Tracking** tab, switch to
   **Manual Editor**, click **Add Pattern**, pick the event type `GAME_READY`, leave it **Enabled**, and give it a
   regular expression that matches the line your server prints once players can join. Check it against a real log
   with the test panel under the editor, then **Save**. The plugin hands a server out only after SplatterVault saw
   that line (`ready == true`). Use this pattern, not the "Ready Pattern (regex)" field of the Configuration tab's
   Process Configuration: that field alone does not tell SplatterVault the game is ready, and some servers never see
   it. Without a Game Ready pattern, whether a server counts as ready before players join depends on how it was
   started, so creates can time out (unless you turn on `SPLATTERVAULT_ALLOW_READY_DEADLINE_FALLBACK`, see
   [CONFIGURATION.md](CONFIGURATION.md)).
3. **The port.** If your game uses room ports, put `{{port}}` or `{{slavePort}}` in a launch argument and listen on
   it: that is the port players get (`connection.primaryPort`). Otherwise players get the game's configured "game" port.
4. **An organization API key** (`sv_org_...`) for Nakama, with only these permissions:
   - **Create sessions**
   - **Stop own sessions only** (used to stop, or delete while still starting, a server that was not ready in time,
     and by `Delete`)

   Limit it to this game, and if you can, to your Nakama servers' addresses and a concurrency or start-rate limit.
   The organization needs credits.
5. **Optional launch arguments** the plugin fills in (`SPLATTERVAULT_MATCH_ID_ARG`, `SPLATTERVAULT_MAX_PLAYERS_ARG`,
   `SPLATTERVAULT_LAUNCH_ARGS`) must be declared on the game's Arguments tab: SplatterVault ignores undeclared flags.

## 2. Build the plugin

The plugin must be built with Nakama's own toolchain. The simplest way is Heroic Labs' plugin builder image, which
the [Dockerfile](Dockerfile) in this repository uses (`heroiclabs/nakama-pluginbuilder:3.43.1`, then
`heroiclabs/nakama:3.43.1` with the plugin in `/nakama/data/modules`):

```sh
docker build -t my-nakama .
```

Without Docker, install exactly Go 1.27.5 (`go install golang.org/dl/go1.27.5@latest && go1.27.5 download`) and
build with the same flags as your Nakama binary (the official release images are built with `-trimpath`):

```sh
go1.27.5 build -trimpath -buildmode=plugin -o ./backend.so
cp backend.so /path/to/nakama/data/modules/
```

To use the fleet manager from your own module instead of the sample, add the package and register it yourself:

```sh
go get github.com/splattervault/nakama-fleetmanager@latest
```

```go
import "github.com/splattervault/nakama-fleetmanager/splattervault"

func InitModule(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, initializer runtime.Initializer) error {
    env := ctx.Value(runtime.RUNTIME_CTX_ENV).(map[string]string)
    cfg, err := splattervault.ConfigFromEnv(env)
    if err != nil {
        return err
    }
    fm, err := splattervault.NewFleetManager(ctx, logger, nk, cfg)
    if err != nil {
        return err
    }
    if err := initializer.RegisterFleetManager(fm); err != nil { // or RegisterFleetManagerByName("splattervault", fm)
        return err
    }
    // Nakama keeps one shutdown hook: call fm.Shutdown from yours if you have one.
    if err := initializer.RegisterShutdown(func(ctx context.Context, _ runtime.Logger, _ *sql.DB, _ runtime.NakamaModule) {
        fm.Shutdown(ctx)
    }); err != nil {
        return err
    }
    // Records each player's public address at sign-in (see "Player addresses" below).
    return splattervault.RegisterPlayerIPHooks(initializer)
}
```

## 3. Configure Nakama

Put the settings in the Nakama config file (`runtime.env`) or on the command line (`--runtime.env`):

```yaml
runtime:
  env:
    - "SPLATTERVAULT_API_KEY=sv_org_..."
    - "SPLATTERVAULT_GAME_KEY=org_YourGame_..."
    - "SPLATTERVAULT_DEFAULT_AREA=us-east"
```

Every setting is in [CONFIGURATION.md](CONFIGURATION.md). Treat the config file as a secret: anyone with the key can
start and stop your servers and spend your credits. **Nakama's console shows `runtime.env` values unredacted on its
Configuration page** (it redacts only its own secrets), so give console access only to people who may see the key.

**Set `shutdown_grace_sec` above 0** (for example `shutdown_grace_sec: 30` at the top level of the config file, or
`--shutdown_grace_sec 30`). Nakama runs the runtime shutdown hook only then, and its default is 0. Without it, a
Nakama that stops while creates are still waiting abandons them: their servers keep running until their idle timeout
(`SPLATTERVAULT_IDLE_TIMEOUT_MINUTES`) and their players are never told. With it, `Shutdown` ends those servers and
every waiting create's callback fires.

## 4. Starting servers

The sample `main.go` registers a `MatchmakerMatched` hook that calls `Create` for every match:

```go
metadata := map[string]any{"match_id": matchIDFor(tickets)} // optional: "region", "player_ips", "launch_args"
nk.GetFleetManager().Create(ctx, len(entries), userIDs, nil, metadata, callback)
```

- `maxPlayers` is the instance's seat count (for `Join`); `userIds` are the players the server is for.
- `latencies` (`FleetUserLatencies`) are optional: when given, the region most players reported (then the lowest
  average latency) is used. `RegionIdentifier` must be a SplatterVault area id or region code.
- The region is, in order: metadata `region`, the latencies, `SPLATTERVAULT_DEFAULT_AREA`. Players who matchmade with
  the same `region` string property get a server there in the sample.

The callback gets:

| Status | `InstanceInfo` | `SessionInfo` | `err` |
|---|---|---|---|
| `CreateSuccess` | `Id` = SplatterVault session id, `Status` `Active`, `ConnectionInfo` (`IpAddress`, `DnsName` when the host is a name, `Port`), `Metadata` = your metadata plus `splattervault` (see below) | one per user (`UserId`; SplatterVault has no per-player tokens) | nil |
| `CreateTimeout` | nil | nil | why, and whether the session was stopped or deleted (or left running, when an earlier Create of the match started it) |
| `CreateError` | nil | nil | why (refused, ended before ready, ...) |

`splattervault.DataOf(info)` reads `Metadata["splattervault"]`: `session_id`, `match_id`, `region` (where it runs),
`requested_area`, `host`, `url` (browser games' `wss://` address), `code` (join code), `password` (when the game has
one), `ports` (the game's named ports), `max_players`, `reservations`, `available_seats` (`-1` when `maxPlayers` was 0:
no seat limit), `ready_at`.

## 5. Clients: getting the address

In the sample, each matched player gets a persistent in-app notification with subject `splattervault_server`: a
player online gets it at once, and one who was reconnecting while the server started still gets it (on reconnect, or
by listing notifications). It is stored in Nakama and only that player can read it (it can hold the server's
password).

| Code | Meaning | Content |
|---|---|---|
| `7301` | Ready | `match_id`, `instance_id`, `session_id`, `host` (IP, else host name), `ip`, `dns_name`, `port`, `region`, and when present `url`, `code`, `password` |
| `7302` | Not ready in time | `match_id` |
| `7303` | Could not be started | `match_id` |

For example with the Nakama Unity client:

```csharp
socket.ReceivedNotification += n =>
{
    if (n.Code != 7301) return;
    var c = JsonParser.FromJson<Dictionary<string, object>>(n.Content);
    Connect((string)c["host"], Convert.ToInt32(c["port"]));   // browser games: (string)c["url"]
};
await socket.AddMatchmakerAsync("*", 2, 2, new Dictionary<string, string> { { "region", "us-east" } });
```

Change `matchmakerMatched` in `main.go` to deliver it your own way (a stream, a party message, storage).

## 6. Game servers (optional)

Your game server does not need to know about Nakama. If it should report its player count (so `List` sorts by it
and `Join` counts it) or end its own session, it can call two server-to-server RPCs with Nakama's `http_key` (they
refuse calls made with a player session). Name the instance by its match id or by its session id:

```sh
curl "https://nakama.example.com/v2/rpc/splattervault_update_instance?http_key=$HTTP_KEY&unwrap" \
  -d '{"match_id":"3f9a...","player_count":3,"metadata":{"map":"docks"}}'
curl "https://nakama.example.com/v2/rpc/splattervault_delete_instance?http_key=$HTTP_KEY&unwrap" -d '{"match_id":"3f9a..."}'
```

- `match_id` is what `SPLATTERVAULT_MATCH_ID_ARG` gives your server: the launch argument you name there receives
  Create's `match_id` (the callback id when Create had none).
- `id` is the SplatterVault session id. To give it to your server, declare a launch argument on the game's
  Arguments tab whose value is `{{gameSessionId}}`.

Both are looked up in the stored instances: an id that is not one of this Nakama's instances gets "instance not
found", and is never ended.

**The `http_key` is a server secret.** It lets its holder call every server-to-server RPC of that Nakama (yours and
any other module's), not only these two. Give it to your game servers only (an environment variable or a launch
argument, never a client build), and rotate it (`runtime.http_key` in the Nakama config) if it leaks.

With `SPLATTERVAULT_AUTO_DESTROY_ON_PROCESS_EXIT` (on by default) the session also ends when your server process
exits, and `SPLATTERVAULT_IDLE_TIMEOUT_MINUTES` (15) stops a server nobody joined.

## Player addresses

SplatterVault starts a server in an area (such as `us-east`) in the region nearest the players when it gets their
addresses (`playerIps`, never stored by SplatterVault). Without them it uses the Nakama server's address.

`RegisterPlayerIPHooks` registers after-hooks on every authenticate route and on session refresh that record each
player's address in Nakama storage (collection `splattervault_player_ip`, readable and writable by the server only:
other players never see it, unlike account metadata). `Create` reads the matched players' addresses from there.
Nakama keeps one after-hook per route, so if your module has its own after-authenticate hooks, call
`splattervault.CapturePlayerIP(ctx, logger, nk)` from them instead and set
`SPLATTERVAULT_CAPTURE_PLAYER_IPS=false`. Behind a load balancer Nakama must see the players' real addresses
(`X-Forwarded-For`). Metadata `player_ips` overrides the recorded ones; it is sent to SplatterVault with the create and
taken out of the instance's metadata, so it is never stored with the instance, indexed or returned by `Get`, `List` or
the callback. Player addresses are personal data: say so in your privacy policy.

## Fleet Manager methods

| Method | What it does |
|---|---|
| `Create` | Above. Returns `callback_id`, `friendly_name`, `match_id` at once; the callback fires exactly once. |
| `Get` | The stored instance, refreshed from `GET /game-sessions/{id}`. It shows `Active` (with its address, join code and password) only once its game is ready for players, by the same rule Create waits for; until then `Pending`. An ended session is forgotten (`ErrInstanceNotFound`). |
| `List` | Storage index query over the instances, fewest players first then newest, e.g. `+value.status:Active +value.metadata.splattervault.available_seats:>=2`. An instance with no seat limit (`maxPlayers` 0) has `available_seats` -1, so it never matches such a query. |
| `Join` | Reserves a seat per user on an Active instance for `SPLATTERVAULT_RESERVATION_TTL` (60 s); `ErrInstanceNotReady` while its game is not ready, `ErrInstanceFull` when they do not fit. |
| `Update` | Sets the player count and merges metadata (the `splattervault` key is kept). Seats reserved by Create or `Join` stay held until they expire, so a matched player who has not connected yet keeps theirs; a player who did connect counts twice until then (fewer free seats shown, never too many). |
| `Delete` | Stops the session (Active) or deletes it (still starting) and forgets the instance. Only a stored instance: any other id gets `ErrInstanceNotFound` and nothing is ended. Already ended is not an error. |

A background check (`SPLATTERVAULT_SYNC_INTERVAL`, 60 s) forgets instances whose session is no longer open
(`GET /credits/sessions?status=Pending,Active`).

## Development

```sh
go vet ./...
go test ./...            # unit tests (httptest fake of the API) + integration tests against tools/sdk-mock (needs node)
bash e2e/run.sh          # in a real Nakama (Docker): two players matchmake and both get the server's address
go build -trimpath -buildmode=plugin -o backend.so .
```

`tools/sdk-mock` is the shared SplatterVault SDK mock (the same files ship in every SplatterVault SDK repository; see
its README). The integration tests start it on a free port; `SPLATTERVAULT_SKIP_MOCK=1` skips them.

## License

Apache License 2.0, see [LICENSE](LICENSE).
