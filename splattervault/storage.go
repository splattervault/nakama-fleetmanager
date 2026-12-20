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
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// MetadataKey is the InstanceInfo.Metadata key the fleet manager owns. Update never overwrites it.
const MetadataKey = "splattervault"

// PlayerIPCollection is the storage collection of the players' recorded addresses (one object per user, key
// PlayerIPKey, readable and writable by the server only).
const (
	PlayerIPCollection = "splattervault_player_ip"
	PlayerIPKey        = "ip"
)

var (
	// ErrInstanceNotFound is returned when no instance with the id is stored (it never existed, or it ended).
	ErrInstanceNotFound = errors.New("splattervault: instance not found")
	// ErrInstanceFull is returned by Join when the instance has no free seat for every user.
	ErrInstanceFull = errors.New("splattervault: not enough free seats")
	// ErrInstanceNotReady is returned by Join for an instance that is not Active.
	ErrInstanceNotReady = errors.New("splattervault: instance is not active")

	errUnchanged = errors.New("unchanged")
)

// InstanceCollection is the storage collection of the fleet manager registered under namespace.
func InstanceCollection(namespace string) string {
	return namespaced(namespace, "instances")
}

// InstanceIndex is the storage index (over InstanceCollection) that List queries.
func InstanceIndex(namespace string) string {
	return namespaced(namespace, "instances_idx")
}

func namespaced(namespace, name string) string {
	if namespace == "" {
		return "splattervault_" + name
	}
	return strings.ToLower("splattervault_" + namespace + "_" + name)
}

// InstanceData is what the fleet manager keeps in InstanceInfo.Metadata["splattervault"]. Instances are listed by
// the index over these fields too, e.g. "+value.metadata.splattervault.region:NYC3".
type InstanceData struct {
	SessionID int64 `json:"session_id"`
	// MatchID is Create's match_id (the callback id when it had none): what SPLATTERVAULT_MATCH_ID_ARG gives the game
	// server, so its RPCs can name the instance by it.
	MatchID       string `json:"match_id,omitempty"`
	FriendlyName  string `json:"friendly_name,omitempty"`
	RequestedArea string `json:"requested_area,omitempty"`
	Region        string `json:"region,omitempty"`
	Host          string `json:"host,omitempty"`
	// URL is the browser games' wss:// address (connection.url), when the session has one.
	URL string `json:"url,omitempty"`
	// Code is the session's join code.
	Code string `json:"code,omitempty"`
	// Password is the password players type to join, when the game has one.
	Password string `json:"password,omitempty"`
	// Ports are the game's named ports (connection.ports), such as "game" or "query".
	Ports      map[string]int `json:"ports,omitempty"`
	MaxPlayers int            `json:"max_players"`
	// Reservations are the users holding a seat (Create's users and Join's), with when they were reserved.
	Reservations      map[string]time.Time `json:"reservations,omitempty"`
	ReservationsCount int                  `json:"reservations_count"`
	AvailableSeats    int                  `json:"available_seats"`
	ReadyAt           *time.Time           `json:"ready_at,omitempty"`
}

type instanceStore struct {
	nk         runtime.NakamaModule
	collection string
	index      string
}

func newInstanceStore(nk runtime.NakamaModule, namespace string) *instanceStore {
	return &instanceStore{nk: nk, collection: InstanceCollection(namespace), index: InstanceIndex(namespace)}
}

// DataOf returns a copy of the fleet manager's data of an instance (Metadata["splattervault"]): the SplatterVault
// session id, region, join code, password, wss:// url and named ports.
func DataOf(info *runtime.InstanceInfo) (*InstanceData, bool) {
	if info == nil {
		return nil, false
	}
	d, err := instanceData(info)
	return d, err == nil
}

func instanceData(info *runtime.InstanceInfo) (*InstanceData, error) {
	raw, ok := info.Metadata[MetadataKey]
	if !ok {
		return nil, fmt.Errorf("instance %s has no %q metadata", info.Id, MetadataKey)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var d InstanceData
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// sync recomputes the derived fields and puts data back into the instance.
func setInstanceData(info *runtime.InstanceInfo, d *InstanceData, now time.Time, ttl time.Duration) {
	for user, at := range d.Reservations {
		if now.Sub(at) > ttl {
			delete(d.Reservations, user)
		}
	}
	d.ReservationsCount = len(d.Reservations)
	if d.MaxPlayers > 0 {
		d.AvailableSeats = max(d.MaxPlayers-info.PlayerCount-d.ReservationsCount, 0)
	} else {
		d.AvailableSeats = -1
	}
	if info.Metadata == nil {
		info.Metadata = map[string]any{}
	}
	info.Metadata[MetadataKey] = d
}

func (s *instanceStore) write(ctx context.Context, info *runtime.InstanceInfo, version string) error {
	value, err := json.Marshal(info)
	if err != nil {
		return err
	}
	_, err = s.nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection:      s.collection,
		Key:             info.Id,
		Value:           string(value),
		Version:         version,
		PermissionRead:  0,
		PermissionWrite: 0,
	}})
	return err
}

func (s *instanceStore) get(ctx context.Context, id string) (*runtime.InstanceInfo, string, error) {
	objects, err := s.nk.StorageRead(ctx, []*runtime.StorageRead{{Collection: s.collection, Key: id}})
	if err != nil {
		return nil, "", err
	}
	if len(objects) == 0 {
		return nil, "", ErrInstanceNotFound
	}
	var info runtime.InstanceInfo
	if err := json.Unmarshal([]byte(objects[0].Value), &info); err != nil {
		return nil, "", err
	}
	return &info, objects[0].Version, nil
}

// mutate reads the instance, applies fn and writes it back at the version it was read, again on a concurrent write.
// fn returning errUnchanged skips the write.
func (s *instanceStore) mutate(ctx context.Context, id string, fn func(info *runtime.InstanceInfo) error) (*runtime.InstanceInfo, error) {
	for attempt := 0; ; attempt++ {
		info, version, err := s.get(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := fn(info); err != nil {
			if errors.Is(err, errUnchanged) {
				return info, nil
			}
			return nil, err
		}
		err = s.write(ctx, info, version)
		if err == nil {
			return info, nil
		}
		if !errors.Is(err, runtime.ErrStorageRejectedVersion) || attempt >= 5 {
			return nil, err
		}
	}
}

func (s *instanceStore) delete(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	deletes := make([]*runtime.StorageDelete, 0, len(ids))
	for _, id := range ids {
		deletes = append(deletes, &runtime.StorageDelete{Collection: s.collection, Key: id})
	}
	return s.nk.StorageDelete(ctx, deletes)
}

// storedInstance is an instance with when its storage object was first written.
type storedInstance struct {
	info     *runtime.InstanceInfo
	storedAt time.Time
}

// all lists every stored instance.
func (s *instanceStore) all(ctx context.Context) ([]storedInstance, error) {
	var result []storedInstance
	cursor := ""
	for {
		objects, next, err := s.nk.StorageList(ctx, "", "", s.collection, 1000, cursor)
		if err != nil {
			return nil, err
		}
		for _, o := range objects {
			var info runtime.InstanceInfo
			if err := json.Unmarshal([]byte(o.Value), &info); err == nil {
				result = append(result, storedInstance{info: &info, storedAt: o.GetCreateTime().AsTime()})
			}
		}
		if next == "" || len(objects) == 0 {
			return result, nil
		}
		cursor = next
	}
}

// playerIPRecord is the value of a player's PlayerIPCollection object.
type playerIPRecord struct {
	IP        string    `json:"ip"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RecordPlayerIP stores userID's public address for the region choice of the servers it is matched into. It is
// stored with server-only permissions (never shown to other players); call it from your own hooks if you cannot use
// RegisterPlayerIPHooks. Anything but a public IP address (a loopback, private or link-local one included) is ignored.
func RecordPlayerIP(ctx context.Context, nk runtime.NakamaModule, userID, ip string) error {
	ip = publicIP(ip)
	if userID == "" || ip == "" {
		return nil
	}
	value, err := json.Marshal(playerIPRecord{IP: ip, UpdatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	_, err = nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection:      PlayerIPCollection,
		Key:             PlayerIPKey,
		UserID:          userID,
		Value:           string(value),
		PermissionRead:  0,
		PermissionWrite: 0,
	}})
	return err
}

// playerIPs reads the recorded addresses of userIDs, in their order. Users with none are skipped, and so are ids
// that are not Nakama user ids (UUIDs): Nakama refuses the whole read for one of them.
func playerIPs(ctx context.Context, nk runtime.NakamaModule, userIDs []string) ([]string, error) {
	reads := make([]*runtime.StorageRead, 0, len(userIDs))
	for _, id := range userIDs {
		if isUUID(id) {
			reads = append(reads, &runtime.StorageRead{Collection: PlayerIPCollection, Key: PlayerIPKey, UserID: id})
		}
	}
	if len(reads) == 0 {
		return nil, nil
	}
	objects, err := nk.StorageRead(ctx, reads)
	if err != nil {
		return nil, err
	}
	byUser := make(map[string]string, len(objects))
	for _, o := range objects {
		var r playerIPRecord
		if json.Unmarshal([]byte(o.Value), &r) == nil {
			if ip := publicIP(r.IP); ip != "" {
				byUser[o.UserId] = ip
			}
		}
	}
	ips := make([]string, 0, len(byUser))
	for _, id := range userIDs {
		if ip, ok := byUser[id]; ok {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

// isUUID is true for a UUID in its usual text form (8-4-4-4-12 hex digits), the form of Nakama user ids.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// instanceIDByMatch is the id of the stored instance of a match id (InstanceData.MatchID), for the game servers'
// RPCs: SPLATTERVAULT_MATCH_ID_ARG gives them the match id, not the session id. The storage index finds it; when it
// does not (a match id that looks like a date is indexed as one, one written /like this/ reads as a regexp), the
// session named after the match does. The newest session wins when a match had more than one.
func (fm *FleetManager) instanceIDByMatch(ctx context.Context, matchID string) (string, error) {
	matchID = strings.TrimSpace(matchID)
	if matchID == "" {
		return "", ErrInstanceNotFound
	}
	query := "+value.metadata." + MetadataKey + ".match_id:" + escapeQueryTerm(matchID)
	objects, _, err := fm.nk.StorageIndexList(ctx, "", fm.store.index, query, 10, nil, "")
	if err != nil {
		return "", err
	}
	var best int64
	for _, o := range objects.GetObjects() {
		var info runtime.InstanceInfo
		if unmarshalInstance(o.Value, &info) != nil {
			continue
		}
		if d, err := instanceData(&info); err == nil && d.MatchID == matchID && d.SessionID > best {
			best = d.SessionID
		}
	}
	if best == 0 {
		found, _ := fm.findOpenSession(ctx, cut(fm.cfg.FriendlyNamePrefix+matchID, MaxFriendlyNameLength))
		if found == nil {
			return "", ErrInstanceNotFound
		}
		best = found.ID
	}
	id := strconv.FormatInt(best, 10)
	if _, _, err := fm.store.get(ctx, id); err != nil {
		return "", err
	}
	return id, nil
}

// escapeQueryTerm escapes every character the storage index query syntax reserves, so a match id is searched as one
// whole word. A quoted phrase would not do: Nakama indexes strings as keywords, which a phrase query never matches.
// * and ? still act as wildcards: the caller checks the match id of what comes back.
func escapeQueryTerm(text string) string {
	var b strings.Builder
	for _, r := range text {
		if strings.ContainsRune(`+-=&|><!(){}[]^"~*?:\/ `, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
