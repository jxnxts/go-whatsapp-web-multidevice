package whatsapp

// wa-mac companion: the chat lists (labels) of the account.
//
// WhatsApp Desktop for Mac does not receive lists from a linked device, so the
// companion keeps its own copy. It is fed by the app-state events this device
// gets (LabelEdit and LabelAssociationChat), including the echo of the patches
// it sends itself. Lists created before pairing only arrive in a full sync of
// the "regular" app-state collection, which whatsmeow does not turn into events
// by default; ResyncWamacLists runs that sync with events enabled.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types/events"
)

// WamacList is one chat list as returned by GET /wa-mac/lists.
type WamacList struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Type       string    `json:"type,omitempty"`
	Color      int32     `json:"color"`
	OrderIndex int32     `json:"order_index"`
	Active     bool      `json:"active"`
	Deleted    bool      `json:"deleted"`
	JIDs       []string  `json:"jids"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type wamacDeviceLists struct {
	Lists    map[string]*WamacList `json:"lists"`
	SyncedAt time.Time             `json:"synced_at,omitempty"`
}

type wamacListStore struct {
	mu      sync.Mutex
	loaded  bool
	path    string
	devices map[string]*wamacDeviceLists // storage device id -> lists
}

var wamacLists = &wamacListStore{}

func (s *wamacListStore) file() string {
	if s.path != "" {
		return s.path
	}
	return filepath.Join(config.PathStorages, "wamac_lists.json")
}

// UseWamacListsFile points the list store at another file (tests).
func UseWamacListsFile(path string) func() {
	orig := wamacLists
	wamacLists = &wamacListStore{path: path}
	return func() { wamacLists = orig }
}

func (s *wamacListStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.devices = map[string]*wamacDeviceLists{}
	data, err := os.ReadFile(s.file())
	if err != nil {
		return
	}
	_ = json.Unmarshal(data, &s.devices)
	if s.devices == nil {
		s.devices = map[string]*wamacDeviceLists{}
	}
}

func (s *wamacListStore) saveLocked() {
	data, err := json.Marshal(s.devices)
	if err != nil {
		return
	}
	tmp := s.file() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		logrus.Warnf("wa-mac: could not save lists: %v", err)
		return
	}
	_ = os.Rename(tmp, s.file())
}

func (s *wamacListStore) deviceLocked(deviceID string) *wamacDeviceLists {
	dev := s.devices[deviceID]
	if dev == nil {
		dev = &wamacDeviceLists{Lists: map[string]*WamacList{}}
		s.devices[deviceID] = dev
	}
	if dev.Lists == nil {
		dev.Lists = map[string]*WamacList{}
	}
	return dev
}

func (s *wamacListStore) listLocked(deviceID, labelID string) *WamacList {
	dev := s.deviceLocked(deviceID)
	l := dev.Lists[labelID]
	if l == nil {
		l = &WamacList{ID: labelID, Active: true, JIDs: []string{}}
		dev.Lists[labelID] = l
	}
	return l
}

func newer(ts, current time.Time) time.Time {
	if ts.IsZero() {
		ts = time.Now()
	}
	ts = ts.UTC()
	if ts.After(current) {
		return ts
	}
	return current
}

// ApplyWamacLabelEdit records a list created, renamed or deleted on any device.
func ApplyWamacLabelEdit(deviceID, labelID string, action *waSyncAction.LabelEditAction, ts time.Time) {
	if deviceID == "" || labelID == "" || action == nil {
		return
	}
	s := wamacLists
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	l := s.listLocked(deviceID, labelID)
	if action.Name != nil {
		l.Name = action.GetName()
	}
	if action.Color != nil {
		l.Color = action.GetColor()
	}
	if action.OrderIndex != nil {
		l.OrderIndex = action.GetOrderIndex()
	}
	if action.Type != nil {
		l.Type = action.GetType().String()
	}
	if action.IsActive != nil {
		l.Active = action.GetIsActive()
	}
	l.Deleted = action.GetDeleted()
	l.UpdatedAt = newer(ts, l.UpdatedAt)
	s.saveLocked()
}

// ApplyWamacLabelChat records a chat added to (labeled) or removed from a list.
// keys are the forms of the chat JID to store (the raw JID and, for a LID, the
// phone JID when it is known).
func ApplyWamacLabelChat(deviceID, labelID string, keys []string, labeled bool, ts time.Time) {
	if deviceID == "" || labelID == "" || len(keys) == 0 {
		return
	}
	s := wamacLists
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	l := s.listLocked(deviceID, labelID)
	set := map[string]bool{}
	for _, j := range l.JIDs {
		set[j] = true
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		if labeled {
			set[k] = true
		} else {
			delete(set, k)
		}
	}
	l.JIDs = l.JIDs[:0]
	for j := range set {
		l.JIDs = append(l.JIDs, j)
	}
	sort.Strings(l.JIDs)
	l.UpdatedAt = newer(ts, l.UpdatedAt)
	s.saveLocked()
}

// MarkWamacListsSynced records the end of a full list sync for a device.
func MarkWamacListsSynced(deviceID string, at time.Time) {
	if deviceID == "" {
		return
	}
	s := wamacLists
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	s.deviceLocked(deviceID).SyncedAt = at.UTC()
	s.saveLocked()
}

func labelIDLess(a, b string) bool {
	na, errA := strconv.Atoi(a)
	nb, errB := strconv.Atoi(b)
	if errA == nil && errB == nil {
		return na < nb
	}
	if (errA == nil) != (errB == nil) {
		return errA == nil
	}
	return a < b
}

// GetWamacLists returns a copy of the lists known for a device, by id, and the
// time of the last full sync (zero if it never ran).
func GetWamacLists(deviceID string) ([]WamacList, time.Time) {
	s := wamacLists
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	dev := s.devices[deviceID]
	if dev == nil {
		return []WamacList{}, time.Time{}
	}
	out := make([]WamacList, 0, len(dev.Lists))
	for _, l := range dev.Lists {
		cp := *l
		cp.JIDs = append([]string{}, l.JIDs...)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return labelIDLess(out[i].ID, out[j].ID) })
	return out, dev.SyncedAt
}

func handleWamacLabelEdit(evt *events.LabelEdit, deviceID string) {
	if evt == nil {
		return
	}
	ApplyWamacLabelEdit(deviceID, evt.LabelID, evt.Action, evt.Timestamp)
}

func handleWamacLabelChat(ctx context.Context, evt *events.LabelAssociationChat, deviceID string, client *whatsmeow.Client) {
	if evt == nil || evt.Action == nil {
		return
	}
	ApplyWamacLabelChat(deviceID, evt.LabelID, wamacChatKeys(ctx, evt.JID, client), evt.Action.GetLabeled(), evt.Timestamp)
}

var wamacResyncMu sync.Mutex

// ResyncWamacLists re-fetches the whole "regular" app-state collection, where
// lists and their chats live, with events enabled so the store sees every list
// that already exists. It returns once the sync and its events are done.
func ResyncWamacLists(ctx context.Context, client *whatsmeow.Client, deviceID string) error {
	if client == nil {
		return nil
	}
	wamacResyncMu.Lock()
	defer wamacResyncMu.Unlock()
	prev := client.EmitAppStateEventsOnFullSync
	client.EmitAppStateEventsOnFullSync = true
	defer func() { client.EmitAppStateEventsOnFullSync = prev }()
	if err := client.FetchAppState(ctx, appstate.WAPatchRegular, true, false); err != nil {
		return err
	}
	MarkWamacListsSynced(deviceID, time.Now())
	return nil
}

// resyncWamacListsOnce runs the first full list sync of a device in the
// background after it connects; later changes arrive as events.
func resyncWamacListsOnce(instance *DeviceInstance) {
	if instance == nil {
		return
	}
	client := instance.GetClient()
	deviceID := instance.JID()
	if client == nil || deviceID == "" {
		return
	}
	if _, synced := GetWamacLists(deviceID); !synced.IsZero() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := ResyncWamacLists(ctx, client, deviceID); err != nil {
			logrus.Warnf("wa-mac: list resync failed: %v", err)
		}
	}()
}
