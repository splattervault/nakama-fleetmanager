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

// Package splattervault is a Nakama Fleet Manager for SplatterVault: Create starts a SplatterVault server (a
// credit session billed to the organization of the API key) for a match, waits until its game says it is ready,
// and hands its address to the callback.
package splattervault

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/heroiclabs/nakama-common/runtime"
)

// Create metadata keys the fleet manager reads (all optional).
const (
	// MetaMatchID names the session ("<prefix><match_id>") and goes to the MatchIDArg launch argument. With a stable
	// match id a repeated Create finds the session an earlier one started instead of starting a second server.
	MetaMatchID = "match_id"
	// MetaRegion is an area id (us-east, europe, ...), a region code (NYC3) or AUTO; it wins over latencies and
	// the default area.
	MetaRegion = "region"
	// MetaPlayerIPs ([]string) are the players' public addresses, used instead of the recorded ones (anything but a
	// public IP is dropped).
	MetaPlayerIPs = "player_ips"
	// MetaLaunchArgs (map[string]string or map[string]any) are launch-argument values for this server, keyed by flag.
	MetaLaunchArgs = "launch_args"
)

// Keys of the map Create returns.
const (
	CreateKeyCallbackID   = "callback_id"
	CreateKeyFriendlyName = "friendly_name"
	CreateKeyMatchID      = "match_id"
)

var _ runtime.FleetManagerInitializer = (*FleetManager)(nil)

// errNotRunning is returned by Create before Init or after Shutdown.
var errNotRunning = errors.New("splattervault: fleet manager is not running")

// FleetManager is the SplatterVault runtime.FleetManagerInitializer. Make it with NewFleetManager and register it
// with initializer.RegisterFleetManager (or RegisterFleetManagerByName).
type FleetManager struct {
	cfg    Config
	logger runtime.Logger
	client *client

	mu          sync.Mutex
	initialized bool
	stopping    bool
	nk          runtime.NakamaModule
	callbacks   runtime.FmCallbackHandler
	namespace   string
	store       *instanceStore

	ctx    context.Context
	cancel context.CancelFunc
	ops    sync.WaitGroup

	gameMu   sync.Mutex
	gameID   int64
	gameName string
}

// NewFleetManager validates cfg and makes the fleet manager. ctx is the InitModule context: the fleet manager's
// background work lives until Shutdown, not until ctx ends.
func NewFleetManager(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, cfg Config) (*FleetManager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		return nil, errors.New("splattervault: logger is required")
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.GameKey = strings.TrimSpace(cfg.GameKey)
	cfg.LaunchArgs = maps.Clone(cfg.LaunchArgs)
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &FleetManager{
		cfg:    cfg,
		logger: &redactingLogger{inner: logger, secret: cfg.APIKey},
		client: newClient(cfg.APIBaseURL, cfg.APIKey, cfg.RequestTimeout),
		nk:     nk,
		ctx:    lifetime,
		cancel: cancel,
	}, nil
}

// Init is called by Nakama when the fleet manager is registered.
func (fm *FleetManager) Init(initializer runtime.Initializer, nk runtime.NakamaModule, callbackHandler runtime.FmCallbackHandler, namespace string) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if fm.initialized || fm.stopping {
		return errors.New("splattervault: fleet manager already initialized or stopping")
	}
	if nk == nil || callbackHandler == nil {
		return errors.New("splattervault: Init needs the Nakama module and the callback handler")
	}
	fm.nk = nk
	fm.callbacks = callbackHandler
	fm.namespace = namespace
	fm.store = newInstanceStore(nk, namespace)

	if err := initializer.RegisterStorageIndex(fm.store.index, fm.store.collection, "",
		[]string{"id", "create_time", "status", "player_count", "metadata"},
		[]string{"create_time", "player_count"}, 100_000, false); err != nil {
		return err
	}
	if err := initializer.RegisterRpc(RPCUpdateInstance(namespace), fm.rpcUpdateInstance); err != nil {
		return err
	}
	if err := initializer.RegisterRpc(RPCDeleteInstance(namespace), fm.rpcDeleteInstance); err != nil {
		return err
	}

	fm.initialized = true
	if fm.cfg.SyncInterval > 0 {
		fm.ops.Add(1)
		go fm.syncWorker()
	}
	fm.logger.WithField("namespace", namespace).Info("SplatterVault fleet manager initialized")
	return nil
}

// Shutdown stops accepting creates, ends the servers of creates still waiting (best effort) and waits for that
// until ctx is done. Register it with initializer.RegisterShutdown (Nakama keeps a single shutdown hook).
func (fm *FleetManager) Shutdown(ctx context.Context) {
	fm.mu.Lock()
	fm.stopping = true
	fm.cancel()
	fm.mu.Unlock()
	done := make(chan struct{})
	go func() { fm.ops.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// createPlan is everything one Create needs, fixed when Create is called.
type createPlan struct {
	callbackID   string
	hasCallback  bool
	userIDs      []string
	maxPlayers   int
	matchID      string
	stableName   bool
	friendlyName string
	region       string
	metaIPs      []string
	callerIP     string
	launchArgs   map[string]string
	metadata     map[string]any
	createdAt    time.Time
	deadline     time.Time
}

// Create starts a SplatterVault server for userIds and returns at once; callback gets the outcome later:
// CreateSuccess with the instance (ConnectionInfo has the address and port players join on, Metadata["splattervault"]
// the session id, join code, password and wss:// url when there are any), CreateTimeout when the server was not
// ready within MaxWait (the session is then stopped or deleted), or CreateError.
//
// Metadata keys read: match_id, region, player_ips, launch_args (see the Meta* constants). The returned map has
// callback_id, friendly_name and match_id.
func (fm *FleetManager) Create(ctx context.Context, maxPlayers int, userIds []string, latencies []runtime.FleetUserLatencies, metadata map[string]any, callback runtime.FmCreateCallbackFn) (map[string]string, error) {
	fm.mu.Lock()
	running := fm.initialized && !fm.stopping && fm.ctx.Err() == nil
	fm.mu.Unlock()
	if !running {
		return nil, errNotRunning
	}

	users := make([]string, 0, len(userIds))
	seen := make(map[string]bool, len(userIds))
	for _, id := range userIds {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errors.New("splattervault: userIds must not contain an empty id")
		}
		if !seen[id] {
			seen[id] = true
			users = append(users, id)
		}
	}
	if maxPlayers < 0 {
		return nil, errors.New("splattervault: maxPlayers must not be negative")
	}
	if maxPlayers > 0 && len(users) > maxPlayers {
		return nil, fmt.Errorf("splattervault: %d users do not fit in maxPlayers %d", len(users), maxPlayers)
	}

	plan := &createPlan{
		hasCallback: callback != nil,
		userIDs:     users,
		maxPlayers:  maxPlayers,
		metadata:    maps.Clone(metadata),
		createdAt:   time.Now().UTC(),
	}
	plan.deadline = plan.createdAt.Add(fm.cfg.MaxWait)
	if plan.metadata == nil {
		plan.metadata = map[string]any{}
	}

	var err error
	if plan.matchID, err = metaString(metadata, MetaMatchID); err != nil {
		return nil, err
	}
	if plan.region, err = metaString(metadata, MetaRegion); err != nil {
		return nil, err
	}
	if plan.metaIPs, err = metaIPs(metadata); err != nil {
		return nil, err
	}
	// The addresses are personal data: they go to SplatterVault with the create and nowhere else. The metadata is
	// stored, indexed and handed back by Get, List and the callback, so they are taken out of it.
	delete(plan.metadata, MetaPlayerIPs)
	extraArgs, err := metaLaunchArgs(metadata)
	if err != nil {
		return nil, err
	}
	if plan.region == "" {
		plan.region = regionFromLatencies(latencies)
	}
	if ip, ok := ctx.Value(runtime.RUNTIME_CTX_CLIENT_IP).(string); ok {
		plan.callerIP = publicIP(ip)
	}

	plan.callbackID = fm.callbacks.GenerateCallbackId()
	plan.stableName = plan.matchID != ""
	if plan.matchID == "" {
		plan.matchID = plan.callbackID
	}
	plan.friendlyName = cut(fm.cfg.FriendlyNamePrefix+plan.matchID, MaxFriendlyNameLength)

	plan.launchArgs = maps.Clone(fm.cfg.LaunchArgs)
	if plan.launchArgs == nil {
		plan.launchArgs = map[string]string{}
	}
	maps.Copy(plan.launchArgs, extraArgs)
	if fm.cfg.MatchIDArg != "" {
		plan.launchArgs[fm.cfg.MatchIDArg] = plan.matchID
	}
	if fm.cfg.MaxPlayersArg != "" && maxPlayers > 0 {
		plan.launchArgs[fm.cfg.MaxPlayersArg] = strconv.Itoa(maxPlayers)
	}

	fm.mu.Lock()
	if fm.stopping {
		fm.mu.Unlock()
		return nil, errNotRunning
	}
	if callback != nil {
		fm.callbacks.SetCallback(plan.callbackID, callback)
	}
	fm.ops.Add(1)
	fm.mu.Unlock()

	go fm.run(plan)

	return map[string]string{
		CreateKeyCallbackID:   plan.callbackID,
		CreateKeyFriendlyName: plan.friendlyName,
		CreateKeyMatchID:      plan.matchID,
	}, nil
}

// run is one Create, from the request to the callback. It invokes the callback exactly once.
func (fm *FleetManager) run(plan *createPlan) {
	defer fm.ops.Done()
	log := fm.logger.WithField("match_id", plan.matchID).WithField("friendly_name", plan.friendlyName)
	finished := false
	finish := func(status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, err error) {
		if finished {
			return
		}
		finished = true
		fm.recordOutcome(status, plan)
		if !plan.hasCallback {
			if err != nil {
				log.WithField("error", err.Error()).Error("SplatterVault create failed")
			}
			return
		}
		var meta map[string]any
		if status == runtime.CreateSuccess {
			meta = plan.metadata
		}
		fm.invokeCallback(plan.callbackID, status, info, sessions, meta, err)
	}
	defer func() {
		if r := recover(); r != nil {
			log.Error("SplatterVault create panicked: %v\n%s", r, debug.Stack())
			finish(runtime.CreateError, nil, nil, errors.New("splattervault: internal error while creating the server"))
		}
	}()

	ctx := fm.ctx
	area, ips, err := fm.resolveArea(ctx, plan, log)
	if err != nil {
		log.WithField("error", err.Error()).Error("No SplatterVault server was requested")
		finish(runtime.CreateError, nil, nil, err)
		return
	}

	body := &createSessionRequest{
		GameTypeConfigKey:        fm.cfg.GameKey,
		Region:                   area,
		FriendlyName:             plan.friendlyName,
		PlayerIPs:                ips,
		ServerSizeID:             fm.cfg.ServerSizeID,
		Channel:                  fm.cfg.Channel,
		IdleTimeoutMinutes:       fm.cfg.IdleTimeoutMinutes,
		AutoDestroyOnProcessExit: fm.cfg.AutoDestroyOnProcessExit,
	}
	if len(plan.launchArgs) > 0 {
		body.EnvironmentVariables = plan.launchArgs
	}

	session, created, err := fm.startSession(ctx, plan, body, log)
	if err != nil {
		finish(runtime.CreateError, nil, nil, err)
		return
	}
	id := strconv.FormatInt(session.ID, 10)
	log = log.WithField("session_id", id)

	info := &runtime.InstanceInfo{
		Id:         id,
		CreateTime: plan.createdAt,
		Metadata:   maps.Clone(plan.metadata),
	}
	applySession(info, session, false)
	data := &InstanceData{
		SessionID:     session.ID,
		MatchID:       plan.matchID,
		FriendlyName:  plan.friendlyName,
		RequestedArea: area,
		Region:        session.Region,
		MaxPlayers:    plan.maxPlayers,
		Reservations:  map[string]time.Time{},
	}
	for _, u := range plan.userIDs {
		data.Reservations[u] = plan.createdAt
	}
	setInstanceData(info, data, time.Now(), fm.cfg.MaxWait+fm.cfg.ReservationTTL)
	if err := fm.storeStarting(ctx, info, plan); err != nil {
		log.WithField("error", err.Error()).Warn("Could not store the SplatterVault instance; the server still starts")
	}

	ready, status, err := fm.waitUntilReady(ctx, plan, session.ID, log)
	if err != nil {
		if !created {
			// An earlier Create of this match started the session and may have handed it to players: ending it here
			// would take their server away. It stops itself when idle, or the earlier create's own clean-up ends it.
			log.WithField("error", err.Error()).Warn("SplatterVault server not handed out; it was left running (an earlier Create of this match started it)")
			finish(status, nil, nil, fmt.Errorf("%w; it was left running: an earlier Create of this match started it and may have handed it to players", err))
			return
		}
		outcome := fm.cleanUp(session.ID, ready, log)
		log.WithField("error", err.Error()).Warn("SplatterVault server not handed out; %s", outcome)
		finish(status, nil, nil, fmt.Errorf("%w; %s", err, outcome))
		return
	}

	// The ready write goes onto the stored record: a game server's Update or a Join made while the server was starting
	// (player count, metadata, seats) is kept. Only what this create learned is applied.
	now := time.Now().UTC()
	markReady := func(cur *runtime.InstanceInfo) error {
		d, err := instanceData(cur)
		if err != nil {
			return err
		}
		applySession(cur, ready, true)
		if ready.Region != "" {
			d.Region = ready.Region
		}
		d.ReadyAt = &now
		if d.Reservations == nil {
			d.Reservations = map[string]time.Time{}
		}
		for _, u := range plan.userIDs {
			d.Reservations[u] = now
		}
		fillConnectionData(d, ready)
		setInstanceData(cur, d, now, fm.cfg.ReservationTTL)
		return nil
	}
	stored, err := fm.store.mutate(ctx, id, markReady)
	if errors.Is(err, ErrInstanceNotFound) {
		// The first write failed: store the instance as this create knows it, unless one was stored meanwhile.
		stored, err = info, markReady(info)
		if err == nil {
			err = fm.store.write(ctx, info, "*")
		}
	}
	if err != nil {
		log.WithField("error", err.Error()).Warn("Could not store the ready SplatterVault instance")
		if stored == nil {
			stored = info
			_ = markReady(info)
		}
	}
	fm.nk.MetricsTimerRecord("splattervault_ready_time", map[string]string{"namespace": fm.namespace}, now.Sub(plan.createdAt))
	log.WithField("region", ready.Region).Info("SplatterVault server ready in %s", now.Sub(plan.createdAt).Round(time.Millisecond))

	var sessions []*runtime.SessionInfo
	for _, u := range plan.userIDs {
		sessions = append(sessions, &runtime.SessionInfo{UserId: u})
	}
	out := cloneInstance(stored)
	if d, ok := DataOf(stored); ok {
		out.Metadata[MetadataKey] = d
	}
	finish(runtime.CreateSuccess, out, sessions, nil)
}

// storeStarting stores the instance of a session the create just started or found. A repeated Create of the same
// match finds the instance an earlier one stored (maybe ready, with players and seats): that record is kept and only
// this create's users get a seat on it.
func (fm *FleetManager) storeStarting(ctx context.Context, info *runtime.InstanceInfo, plan *createPlan) error {
	err := fm.store.write(ctx, info, "*")
	if !errors.Is(err, runtime.ErrStorageRejectedVersion) {
		return err
	}
	_, err = fm.store.mutate(ctx, info.Id, func(cur *runtime.InstanceInfo) error {
		d, err := instanceData(cur)
		if err != nil {
			return err
		}
		if d.Reservations == nil {
			d.Reservations = map[string]time.Time{}
		}
		for _, u := range plan.userIDs {
			d.Reservations[u] = plan.createdAt
		}
		setInstanceData(cur, d, time.Now(), fm.cfg.MaxWait+fm.cfg.ReservationTTL)
		return nil
	})
	return err
}

// resolveArea picks where the server starts and the player addresses sent with it.
func (fm *FleetManager) resolveArea(ctx context.Context, plan *createPlan, log runtime.Logger) (string, []string, error) {
	ips := plan.metaIPs
	if len(ips) == 0 && len(plan.userIDs) > 0 {
		stored, err := playerIPs(ctx, fm.nk, plan.userIDs)
		if err != nil {
			log.WithField("error", err.Error()).Warn("Could not read the players' recorded addresses")
		}
		ips = stored
	}
	if len(ips) == 0 && plan.callerIP != "" {
		ips = []string{plan.callerIP}
	}
	if len(ips) > MaxPlayerIPs {
		ips = ips[:MaxPlayerIPs]
	}

	area := strings.TrimSpace(plan.region)
	if area == "" {
		area = strings.TrimSpace(fm.cfg.DefaultArea)
	}
	if strings.EqualFold(area, "AUTO") && len(ips) == 0 {
		fallback := strings.TrimSpace(fm.cfg.DefaultArea)
		if fallback == "" || strings.EqualFold(fallback, "AUTO") {
			return "", nil, errors.New("splattervault: region AUTO needs player addresses and this match has none; set " + EnvDefaultArea + " to an area id (such as us-east) or a region code, or record the players' addresses")
		}
		log.WithField("area", fallback).Warn("Region AUTO needs player addresses and this match has none; using the default area")
		area = fallback
	}
	if len(ips) == 0 && isAreaID(area) {
		log.WithField("area", area).Warn("No player addresses for this match: SplatterVault picks the region inside the area from this Nakama server's address, not the players'")
	}
	return area, ips, nil
}

// startSession creates the session, or finds the one an earlier create started. created is false for a session found
// open before anything was sent: this create must never end that one. Errors are for the callback.
func (fm *FleetManager) startSession(ctx context.Context, plan *createPlan, body *createSessionRequest, log runtime.Logger) (*ServerSession, bool, error) {
	// A repeated Create of the same match takes the session the earlier one started rather than start a second
	// server. Only a caller's match id is stable; a generated name was never used before.
	if plan.stableName {
		found, res := fm.findOpenSession(ctx, plan.friendlyName)
		if found != nil {
			log.WithField("session_id", found.ID).Info("A SplatterVault session already exists for this match; using it")
			return found, false, nil
		}
		if !res.ok() {
			log.WithField("problem", res.describe()).Warn("Could not check for an existing SplatterVault session of this match; starting one")
		}
	}

	created, res := fm.client.createSession(ctx, body)
	if res.retryableRefusal() {
		wait := time.Second
		if res.retryAfter != nil {
			wait = *res.retryAfter
		}
		if time.Now().Add(wait).After(plan.deadline) {
			return nil, false, fmt.Errorf("splattervault: %s; no server was started (SplatterVault asked to wait %s, past the %s limit)", res.describe(), wait.Round(time.Second), fm.cfg.MaxWait)
		}
		log.WithField("problem", res.describe()).Warn("SplatterVault refused the create for now; asking once more in %s", wait)
		if err := sleepCtx(ctx, wait); err != nil {
			return nil, false, errors.New("splattervault: the fleet manager is shutting down; no server was started")
		}
		created, res = fm.client.createSession(ctx, body)
		if res.retryableRefusal() {
			return nil, false, fmt.Errorf("splattervault: %s; no server was started (refused twice, try again later)", res.describe())
		}
	}

	if res.ok() && created != nil && created.ID > 0 {
		fm.learn(created)
		log.WithField("session_id", created.ID).WithField("area", body.Region).WithField("player_ips", len(body.PlayerIPs)).Info("SplatterVault session created")
		return created, true, nil
	}

	if res.ok() || res.outcomeUnknown() {
		// The create may have started a server. Never send it again (that would start a second one): look for the
		// session by its name instead.
		log.WithField("problem", res.describe()).Warn("SplatterVault create got no usable answer; looking for the session by name")
		// A session found now is the one this create started: a generated name is new, and a match's name was looked
		// up before the create was sent.
		found, err := fm.recover(ctx, plan, log)
		return found, found != nil, err
	}
	return nil, false, fmt.Errorf("splattervault: create refused: %s", res.describe())
}

// recover looks for the session of a create whose answer was lost: after 1 s, 2 s and 4 s (it may still be committing).
func (fm *FleetManager) recover(ctx context.Context, plan *createPlan, log runtime.Logger) (*ServerSession, error) {
	idle := ""
	if fm.cfg.IdleTimeoutMinutes > 0 {
		idle = fmt.Sprintf(" If it started, it stops itself after %d minutes without players.", fm.cfg.IdleTimeoutMinutes)
	}
	last := apiResult{outcome: outcomeNoAnswer, message: "no time was left to look for it"}
	for _, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if time.Now().Add(wait).After(plan.deadline) {
			break
		}
		if err := sleepCtx(ctx, wait); err != nil {
			break
		}
		found, res := fm.findOpenSession(ctx, plan.friendlyName)
		if found != nil {
			log.WithField("session_id", found.ID).Info("Found the SplatterVault session after a lost create answer")
			return found, nil
		}
		last = res
		if res.outcome == outcomeHTTPError && (res.status == 401 || res.status == 403) {
			return nil, fmt.Errorf("splattervault: no answer to the create, and this API key may not list sessions to look for it (%s).%s", res.describe(), idle)
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("splattervault: no answer to the create, and the fleet manager is shutting down.%s", idle)
	}
	if last.ok() {
		return nil, fmt.Errorf("splattervault: no answer to the create, and no session named %q was found.%s", plan.friendlyName, idle)
	}
	return nil, fmt.Errorf("splattervault: no answer to the create, and the session could not be looked up (%s).%s", last.describe(), idle)
}

// findOpenSession is the newest Pending or Active session of this game with the name.
func (fm *FleetManager) findOpenSession(ctx context.Context, name string) (*ServerSession, apiResult) {
	sessions, res := fm.client.listOpenSessions(ctx)
	if !res.ok() {
		return nil, res
	}
	var best *ServerSession
	for i := range sessions {
		s := &sessions[i]
		if s.FriendlyName != name || s.IsEnded() || !fm.sameGame(s) {
			continue
		}
		if best == nil || s.ID > best.ID {
			best = s
		}
	}
	if best != nil {
		fm.learn(best)
	}
	return best, res
}

// waitUntilReady polls the session until it is ready for players. On failure the session (last read, may be nil)
// and the status to report come back with the error.
func (fm *FleetManager) waitUntilReady(ctx context.Context, plan *createPlan, id int64, log runtime.Logger) (*ServerSession, runtime.FmCreateStatus, error) {
	var last *ServerSession
	for {
		s, res := fm.client.getSession(ctx, id)
		switch {
		case res.ok() && s != nil:
			last = s
			fm.learn(s)
			if s.IsReadyForPlayers(time.Now(), fm.cfg.AllowReadyDeadlineFallback, fm.cfg.RequireSecureURL) {
				return s, runtime.CreateSuccess, nil
			}
			if s.IsEnded() {
				reason := ""
				if s.StopReason != "" {
					reason = " (stop reason: " + shorten(redactSecret(s.StopReason, fm.cfg.APIKey)) + ")"
				}
				return s, runtime.CreateError, fmt.Errorf("splattervault: session %d ended before it was ready%s", id, reason)
			}
		case res.outcome == outcomeHTTPError && res.status == 404:
			return nil, runtime.CreateError, fmt.Errorf("splattervault: session %d no longer exists", id)
		case !res.ok() && !res.transient():
			return last, runtime.CreateError, fmt.Errorf("splattervault: reading session %d was refused: %s", id, res.describe())
		case !res.ok():
			log.WithField("problem", res.describe()).Warn("Reading the SplatterVault session failed for now; trying again")
		}

		deadline := fm.readyWaitDeadline(plan, last)
		if !time.Now().Add(fm.cfg.PollInterval).Before(deadline) {
			if deadline.After(plan.deadline) {
				return last, runtime.CreateTimeout, fmt.Errorf("splattervault: session %d was not ready by its ready deadline (waited %s)", id, time.Since(plan.createdAt).Round(time.Second))
			}
			return last, runtime.CreateTimeout, fmt.Errorf("splattervault: session %d was not ready within %s", id, fm.cfg.MaxWait)
		}
		if err := sleepCtx(ctx, fm.cfg.PollInterval); err != nil {
			return last, runtime.CreateError, fmt.Errorf("splattervault: the fleet manager is shutting down before session %d was ready", id)
		}
	}
}

// maxReadyDeadlineWait is the most the ready-deadline fallback waits past MaxWait.
const maxReadyDeadlineWait = 15 * time.Minute

// readyWaitDeadline is when waitUntilReady gives up. With AllowReadyDeadlineFallback, a session that reports its ready
// deadline is waited for until one poll past it, even past MaxWait (at most maxReadyDeadlineWait more): SplatterVault
// sets the deadline when the server is up (plus 300 s, more for browser games), so it always falls after Create's own
// MaxWait and the fallback could otherwise never apply.
func (fm *FleetManager) readyWaitDeadline(plan *createPlan, last *ServerSession) time.Time {
	deadline := plan.deadline
	if !fm.cfg.AllowReadyDeadlineFallback || last == nil || last.ReadyDeadlineAt == nil || last.IsEnded() {
		return deadline
	}
	wanted := last.ReadyDeadlineAt.Add(fm.cfg.PollInterval)
	if limit := plan.deadline.Add(maxReadyDeadlineWait); wanted.After(limit) {
		wanted = limit
	}
	if wanted.After(deadline) {
		deadline = wanted
	}
	return deadline
}

// cleanUp ends a session the create gave up on and forgets it. It returns how that went, for the error message.
func (fm *FleetManager) cleanUp(id int64, last *ServerSession, log runtime.Logger) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*fm.cfg.RequestTimeout+time.Second)
	defer cancel()
	if err := fm.store.delete(ctx, strconv.FormatInt(id, 10)); err != nil {
		log.WithField("error", err.Error()).Warn("Could not forget the SplatterVault instance")
	}
	if last != nil && last.IsEnded() {
		return "it had already ended"
	}
	outcome, err := fm.endSession(ctx, id)
	if err != nil {
		idle := ""
		if fm.cfg.IdleTimeoutMinutes > 0 {
			idle = fmt.Sprintf(", so it stops itself after %d minutes without players", fm.cfg.IdleTimeoutMinutes)
		}
		log.WithField("error", err.Error()).Warn("Could not end the SplatterVault session")
		return "it could not be ended (" + err.Error() + ")" + idle
	}
	log.WithField("outcome", outcome).Warn("Ended the SplatterVault session the create gave up on")
	return "it was " + outcome
}

// endSession stops an Active session or deletes one still starting, reading its status first. A session that
// changes status in between is read again. It returns what was done.
func (fm *FleetManager) endSession(ctx context.Context, id int64) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		s, res := fm.client.getSession(ctx, id)
		if res.outcome == outcomeHTTPError && res.status == 404 {
			return "already gone", nil
		}
		if s != nil && s.IsEnded() {
			return "already ended", nil
		}
		if s != nil && s.IsStarting() {
			del := fm.client.deleteSession(ctx, id)
			switch {
			case del.ok():
				return "deleted while still starting", nil
			case del.status == 404:
				return "already gone", nil
			case del.status == 400:
				lastErr = errors.New(del.describe())
				continue // it became Active meanwhile: stop it
			default:
				return "", errors.New(del.describe())
			}
		}
		// Active, or its status could not be read.
		stop := fm.client.stopSession(ctx, id)
		switch {
		case stop.ok():
			return "stopped", nil
		case stop.status == 404:
			return "already gone", nil
		case stop.status == 400 && s == nil:
			// Not Active, and the status is unknown: it may still be starting.
			del := fm.client.deleteSession(ctx, id)
			if del.ok() {
				return "deleted while still starting", nil
			}
			if del.status == 404 {
				return "already gone", nil
			}
			lastErr = errors.New(del.describe())
		case stop.status == 400:
			lastErr = errors.New(stop.describe())
		default:
			return "", errors.New(stop.describe())
		}
	}
	if lastErr == nil {
		lastErr = errors.New("the session did not settle")
	}
	return "", lastErr
}

// Get returns the instance with its status and connection read again from SplatterVault (the stored copy when
// SplatterVault cannot be reached). An instance whose session ended is forgotten and reported as not found.
//
// The instance shows Active (with its address, join code and password) only once its game is ready for players, by
// the same rule Create waits for, or once Create handed it out (ready_at). Until then it shows Pending, so Join and a
// "+value.status:Active" List never hand out a server whose game cannot take players yet.
func (fm *FleetManager) Get(ctx context.Context, id string) (*runtime.InstanceInfo, error) {
	if fm.store == nil {
		return nil, errNotRunning
	}
	stored, _, err := fm.store.get(ctx, id)
	if err != nil {
		return nil, err
	}
	sid, err := parseSessionID(id)
	if err != nil {
		return stored, nil
	}
	s, res := fm.client.getSession(ctx, sid)
	switch {
	case res.outcome == outcomeHTTPError && res.status == 404, s != nil && s.IsEnded():
		if err := fm.store.delete(ctx, id); err != nil {
			fm.logger.WithField("error", err.Error()).Warn("Could not forget the ended SplatterVault instance")
		}
		return nil, ErrInstanceNotFound
	case s == nil:
		return stored, nil
	}
	updated, err := fm.store.mutate(ctx, id, func(info *runtime.InstanceInfo) error {
		data, err := instanceData(info)
		if err != nil {
			return err
		}
		ready := fm.readyForPlayers(data, s)
		applySession(info, s, ready)
		if s.Region != "" {
			data.Region = s.Region
		}
		if ready {
			fillConnectionData(data, s)
		}
		setInstanceData(info, data, time.Now(), fm.cfg.ReservationTTL)
		return nil
	})
	if err != nil {
		fm.logger.WithField("error", err.Error()).Warn("Could not store the refreshed SplatterVault instance")
		data, _ := DataOf(stored)
		applySession(stored, s, fm.readyForPlayers(data, s))
		return stored, nil
	}
	return updated, nil
}

// List lists the stored instances through the storage index. query is a Nakama storage index query over the
// instance fields, e.g. "+value.status:Active +value.metadata.splattervault.available_seats:>=2"; empty lists all.
// An instance with no seat limit (Create's maxPlayers 0) stores available_seats -1, so such a query never matches
// it. Instances come with the fewest players first, then the newest.
func (fm *FleetManager) List(ctx context.Context, query string, limit int, previousCursor string) ([]*runtime.InstanceInfo, string, error) {
	if fm.store == nil {
		return nil, "", errNotRunning
	}
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 10_000)
	objects, cursor, err := fm.nk.StorageIndexList(ctx, "", fm.store.index, query, limit, []string{"value.player_count", "-create_time"}, previousCursor)
	if err != nil {
		return nil, "", err
	}
	result := make([]*runtime.InstanceInfo, 0, len(objects.GetObjects()))
	for _, o := range objects.GetObjects() {
		var info runtime.InstanceInfo
		if err := unmarshalInstance(o.Value, &info); err != nil {
			return nil, "", err
		}
		result = append(result, &info)
	}
	return result, cursor, nil
}

// Join reserves a seat for each user on an Active instance for ReservationTTL (SplatterVault has no per-player
// session tokens: SessionInfo carries the user id only). Users already holding a seat keep it, renewed.
func (fm *FleetManager) Join(ctx context.Context, id string, userIds []string, metadata map[string]string) (*runtime.JoinInfo, error) {
	if fm.store == nil {
		return nil, errNotRunning
	}
	if strings.TrimSpace(id) == "" || len(userIds) == 0 {
		return nil, errors.New("splattervault: Join needs an instance id and at least one user id")
	}
	for _, u := range userIds {
		if strings.TrimSpace(u) == "" {
			return nil, errors.New("splattervault: userIds must not contain an empty id")
		}
	}
	info, err := fm.store.mutate(ctx, id, func(info *runtime.InstanceInfo) error {
		if info.Status != StatusActive {
			return ErrInstanceNotReady
		}
		data, err := instanceData(info)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		setInstanceData(info, data, now, fm.cfg.ReservationTTL) // drops expired seats
		newSeats := 0
		for _, u := range uniq(userIds) {
			if _, held := data.Reservations[u]; !held {
				newSeats++
			}
		}
		if data.MaxPlayers > 0 && info.PlayerCount+len(data.Reservations)+newSeats > data.MaxPlayers {
			return ErrInstanceFull
		}
		if data.Reservations == nil {
			data.Reservations = map[string]time.Time{}
		}
		for _, u := range userIds {
			data.Reservations[u] = now
		}
		setInstanceData(info, data, now, fm.cfg.ReservationTTL)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sessions := make([]*runtime.SessionInfo, 0, len(userIds))
	for _, u := range uniq(userIds) {
		sessions = append(sessions, &runtime.SessionInfo{UserId: u})
	}
	return &runtime.JoinInfo{InstanceInfo: info, SessionInfo: sessions}, nil
}

// Update sets the instance's player count (as the game server reports it) and merges metadata into its metadata; the
// "splattervault" key is the fleet manager's and is kept. Seat reservations that have not expired (ReservationTTL)
// are kept: a matched player who has not connected yet still holds a seat, so Join never gives it away. A player who
// did connect is counted twice until the reservation expires: the instance shows fewer free seats, never too many.
func (fm *FleetManager) Update(ctx context.Context, id string, playerCount int, metadata map[string]any) error {
	if fm.store == nil {
		return errNotRunning
	}
	if playerCount < 0 {
		return errors.New("splattervault: playerCount must not be negative")
	}
	_, err := fm.store.mutate(ctx, id, func(info *runtime.InstanceInfo) error {
		data, err := instanceData(info)
		if err != nil {
			return err
		}
		for k, v := range metadata {
			if k != MetadataKey {
				info.Metadata[k] = v
			}
		}
		info.PlayerCount = playerCount
		setInstanceData(info, data, time.Now(), fm.cfg.ReservationTTL) // drops expired seats only
		return nil
	})
	return err
}

// Delete ends the instance's SplatterVault session (stops it when Active, deletes it while still starting) and
// forgets it. Only a stored instance is ended (ErrInstanceNotFound otherwise): the API key may stop every session of
// the organization, not only this fleet's. A session that already ended is not an error. On an error the instance is
// kept, so Delete can be called again.
func (fm *FleetManager) Delete(ctx context.Context, id string) error {
	if fm.store == nil {
		return errNotRunning
	}
	if _, _, err := fm.store.get(ctx, id); err != nil {
		return err
	}
	sid, err := parseSessionID(id)
	if err != nil {
		return err
	}
	outcome, err := fm.endSession(ctx, sid)
	if err != nil {
		return fmt.Errorf("splattervault: could not end session %d: %w", sid, err)
	}
	fm.logger.WithField("session_id", id).WithField("outcome", outcome).Info("SplatterVault instance deleted")
	return fm.store.delete(ctx, id)
}

// syncWorker forgets the stored instances whose session is no longer open.
func (fm *FleetManager) syncWorker() {
	defer fm.ops.Done()
	t := time.NewTicker(fm.cfg.SyncInterval)
	defer t.Stop()
	for {
		select {
		case <-fm.ctx.Done():
			return
		case <-t.C:
			fm.syncOnce(fm.ctx)
		}
	}
}

func (fm *FleetManager) syncOnce(ctx context.Context) {
	listedAt := time.Now()
	ids, complete, res := fm.client.listOpenSessionIDs(ctx)
	if !res.ok() || ids == nil {
		if ctx.Err() == nil {
			fm.logger.WithField("problem", res.describe()).Warn("Could not list the SplatterVault sessions to sync the instances")
		}
		return
	}
	if !complete {
		// A row without a usable id may be any of the stored instances: forgetting none is safe, the next sync tries again.
		fm.logger.Warn("A SplatterVault session in the list has no readable id; no instance is forgotten this time")
		return
	}
	open := make(map[string]bool, len(ids))
	for _, id := range ids {
		open[strconv.FormatInt(id, 10)] = true
	}
	stored, err := fm.store.all(ctx)
	if err != nil {
		fm.logger.WithField("error", err.Error()).Warn("Could not read the stored SplatterVault instances")
		return
	}
	var gone []string
	for _, st := range stored {
		// An instance stored after the list started may not be in it yet.
		if !open[st.info.Id] && st.storedAt.Before(listedAt) {
			gone = append(gone, st.info.Id)
		}
	}
	if len(gone) > 0 {
		if err := fm.store.delete(ctx, gone...); err != nil {
			fm.logger.WithField("error", err.Error()).Warn("Could not forget the ended SplatterVault instances")
			return
		}
		fm.logger.WithField("count", len(gone)).Debug("Forgot SplatterVault instances whose session ended")
	}
	fm.nk.MetricsGaugeSet("splattervault_instances", map[string]string{"namespace": fm.namespace}, float64(len(stored)-len(gone)))
}

func (fm *FleetManager) invokeCallback(id string, status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, meta map[string]any, err error) {
	defer func() {
		if r := recover(); r != nil {
			fm.logger.Error("The fleet manager create callback panicked: %v\n%s", r, debug.Stack())
		}
	}()
	if err != nil {
		err = errors.New(redactSecret(err.Error(), fm.cfg.APIKey))
	}
	fm.callbacks.InvokeCallback(id, status, info, sessions, meta, err)
}

func (fm *FleetManager) recordOutcome(status runtime.FmCreateStatus, plan *createPlan) {
	result := "error"
	switch status {
	case runtime.CreateSuccess:
		result = "success"
	case runtime.CreateTimeout:
		result = "timeout"
	}
	fm.nk.MetricsCounterAdd("splattervault_create", map[string]string{"namespace": fm.namespace, "result": result}, 1)
}

// learn remembers this game's id from a session: a session carries its game's id, never its game key, so lookups
// by name then take only sessions of this game.
func (fm *FleetManager) learn(s *ServerSession) {
	fm.gameMu.Lock()
	defer fm.gameMu.Unlock()
	if s.GameTypeConfigID != nil && *s.GameTypeConfigID > 0 {
		fm.gameID = *s.GameTypeConfigID
	}
	if s.GameType != "" {
		fm.gameName = s.GameType
	}
}

// sameGame: until a session of this game was seen, the name alone decides (it carries the match id).
func (fm *FleetManager) sameGame(s *ServerSession) bool {
	fm.gameMu.Lock()
	defer fm.gameMu.Unlock()
	if fm.gameID > 0 && s.GameTypeConfigID != nil && *s.GameTypeConfigID > 0 {
		return fm.gameID == *s.GameTypeConfigID
	}
	if fm.gameName != "" && s.GameType != "" {
		return fm.gameName == s.GameType
	}
	return true
}

// readyForPlayers: the instance's game can take players, by the rule Create waits for, or Create already handed it
// out (data.ReadyAt).
func (fm *FleetManager) readyForPlayers(data *InstanceData, s *ServerSession) bool {
	if s.IsEnded() || s.Status != StatusActive {
		return false
	}
	return (data != nil && data.ReadyAt != nil) || s.IsReadyForPlayers(time.Now(), fm.cfg.AllowReadyDeadlineFallback, fm.cfg.RequireSecureURL)
}

// applySession copies the session's status into the instance, and its address once ready. An Active session whose
// game is not ready yet shows Pending: Join and List take Active to mean "players can join".
func applySession(info *runtime.InstanceInfo, s *ServerSession, ready bool) {
	info.Status = s.Status
	if !ready {
		if s.Status == StatusActive {
			info.Status = StatusPending
		}
		return
	}
	c := s.Connection
	if c == nil || c.PrimaryPort == nil || *c.PrimaryPort <= 0 || strings.TrimSpace(c.Host) == "" {
		return
	}
	host := strings.TrimSpace(c.Host)
	conn := &runtime.ConnectionInfo{Port: *c.PrimaryPort}
	if isIPLiteral(host) {
		conn.IpAddress = normalizeIP(host)
	} else {
		conn.DnsName = host
		conn.IpAddress = normalizeIP(s.SlaveIP)
	}
	info.ConnectionInfo = conn
}

func fillConnectionData(d *InstanceData, s *ServerSession) {
	c := s.Connection
	if c == nil {
		return
	}
	d.Host = strings.TrimSpace(c.Host)
	d.URL = c.URL
	d.Code = c.Code
	d.Password = c.Password
	d.Ports = map[string]int{}
	for _, p := range c.Ports {
		if id := strings.TrimSpace(p.ID); id != "" && p.Port != nil && *p.Port > 0 {
			d.Ports[id] = *p.Port
		}
	}
}

// regionFromLatencies picks the region most users reported, then the lowest average latency. RegionIdentifier
// must be a SplatterVault area id or region code.
func regionFromLatencies(latencies []runtime.FleetUserLatencies) string {
	type score struct {
		users map[string]bool
		total float64
		n     int
	}
	scores := map[string]*score{}
	for _, l := range latencies {
		r := strings.TrimSpace(l.RegionIdentifier)
		if r == "" || l.LatencyInMilliseconds < 0 {
			continue
		}
		sc := scores[r]
		if sc == nil {
			sc = &score{users: map[string]bool{}}
			scores[r] = sc
		}
		sc.users[l.UserId] = true
		sc.total += float64(l.LatencyInMilliseconds)
		sc.n++
	}
	regions := make([]string, 0, len(scores))
	for r := range scores {
		regions = append(regions, r)
	}
	sort.Slice(regions, func(i, j int) bool {
		a, b := scores[regions[i]], scores[regions[j]]
		if len(a.users) != len(b.users) {
			return len(a.users) > len(b.users)
		}
		avgA, avgB := a.total/float64(a.n), b.total/float64(b.n)
		if avgA != avgB {
			return avgA < avgB
		}
		return regions[i] < regions[j]
	})
	if len(regions) == 0 {
		return ""
	}
	return regions[0]
}

var knownAreas = map[string]bool{
	"us-east": true, "us-central": true, "us-west": true, "europe": true,
	"southeast-asia": true, "south-asia": true, "oceania": true, "latam": true,
}

func isAreaID(area string) bool {
	a := strings.ToLower(strings.TrimSpace(area))
	return knownAreas[a] || (strings.Contains(a, "-") && a != "auto")
}

func metaString(metadata map[string]any, key string) (string, error) {
	v, ok := metadata[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("splattervault: metadata %q must be a string", key)
	}
	return strings.TrimSpace(s), nil
}

func metaIPs(metadata map[string]any) ([]string, error) {
	v, ok := metadata[MetaPlayerIPs]
	if !ok || v == nil {
		return nil, nil
	}
	var raw []string
	switch t := v.(type) {
	case []string:
		raw = t
	case []any:
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("splattervault: metadata %q must be a list of strings", MetaPlayerIPs)
			}
			raw = append(raw, s)
		}
	default:
		return nil, fmt.Errorf("splattervault: metadata %q must be a list of strings", MetaPlayerIPs)
	}
	ips := make([]string, 0, len(raw))
	for _, s := range raw {
		if ip := publicIP(s); ip != "" {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

func metaLaunchArgs(metadata map[string]any) (map[string]string, error) {
	v, ok := metadata[MetaLaunchArgs]
	if !ok || v == nil {
		return nil, nil
	}
	args := map[string]string{}
	switch t := v.(type) {
	case map[string]string:
		for k, val := range t {
			if k = strings.TrimSpace(k); k != "" {
				args[k] = val
			}
		}
	case map[string]any:
		for k, val := range t {
			if k = strings.TrimSpace(k); k != "" {
				args[k] = stringify(val)
			}
		}
	default:
		return nil, fmt.Errorf("splattervault: metadata %q must be a map of launch-argument flags to values", MetaLaunchArgs)
	}
	return args, nil
}

func parseSessionID(id string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("splattervault: %q is not a SplatterVault session id", short(id))
	}
	return n, nil
}

func cloneInstance(info *runtime.InstanceInfo) *runtime.InstanceInfo {
	c := *info
	if info.ConnectionInfo != nil {
		conn := *info.ConnectionInfo
		c.ConnectionInfo = &conn
	}
	c.Metadata = maps.Clone(info.Metadata)
	return &c
}

func uniq(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// cut keeps at most n bytes of s, ending on a whole character so the result stays valid UTF-8.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
