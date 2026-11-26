package whatsapp

// wa-mac companion helpers: pairing progress, a per-chat read marker and the
// event hooks for the chat lists (see wamac_lists.go).
//
// GOWA keeps the messages it receives but not whether the owner already read
// them on the phone. The read marker records, per chat, the newest moment the
// owner is known to have read up to (read-self receipts, "mark as read/unread"
// app-state actions and the unread counters of the history sync). It never
// sends receipts and never marks anything as read on WhatsApp.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ---------------------------------------------------------------- pairing

// PairState describes the last pairing attempt of a device slot.
type PairState struct {
	State     string    `json:"state"` // idle, code_issued, paired, failed
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

var (
	pairMu     sync.Mutex
	pairStates = map[string]PairState{}
)

func setPairState(deviceID string, st PairState) {
	if deviceID == "" {
		return
	}
	st.UpdatedAt = time.Now().UTC()
	pairMu.Lock()
	pairStates[deviceID] = st
	pairMu.Unlock()
}

// ResetPairState forgets the previous attempt before a new pairing request.
func ResetPairState(deviceID string) { setPairState(deviceID, PairState{State: "idle"}) }

// MarkPairCodeIssued records that a pairing code was handed out.
func MarkPairCodeIssued(deviceID string) { setPairState(deviceID, PairState{State: "code_issued"}) }

// RecordPairError records a failed pairing (bad code, rejected on the phone...).
func RecordPairError(deviceID, msg string) {
	setPairState(deviceID, PairState{State: "failed", Error: msg})
}

// GetPairState returns the last known pairing state of a device slot.
func GetPairState(deviceID string) PairState {
	pairMu.Lock()
	defer pairMu.Unlock()
	if st, ok := pairStates[deviceID]; ok {
		return st
	}
	return PairState{State: "idle"}
}

func handleWamacPairSuccess(instance *DeviceInstance) {
	if instance != nil {
		setPairState(instance.ID(), PairState{State: "paired"})
	}
}

func handleWamacPairError(instance *DeviceInstance, evt *events.PairError) {
	if instance == nil || evt == nil {
		return
	}
	msg := "pairing failed"
	if evt.Error != nil {
		msg = evt.Error.Error()
	}
	RecordPairError(instance.ID(), msg)
}

// ---------------------------------------------------------------- read marks

// ReadMark is what is known about the owner's reading of one chat.
type ReadMark struct {
	ReadUntil    time.Time `json:"read_until"`
	ManualUnread bool      `json:"manual_unread,omitempty"`
}

// IsRead tells whether a message with this timestamp counts as read. Without
// any information the message counts as unread.
func (m ReadMark) IsRead(ts time.Time) bool {
	if m.ManualUnread || m.ReadUntil.IsZero() {
		return false
	}
	return !ts.After(m.ReadUntil)
}

type readMarkStore struct {
	mu     sync.Mutex
	loaded bool
	path   string
	marks  map[string]map[string]ReadMark // storage device id -> chat jid -> mark
}

var readMarks = &readMarkStore{}

func (s *readMarkStore) file() string {
	if s.path != "" {
		return s.path
	}
	return filepath.Join(config.PathStorages, "wamac_read_marks.json")
}

// UseReadMarksFile points the read-marker store at another file (tests).
func UseReadMarksFile(path string) func() {
	orig := readMarks
	readMarks = &readMarkStore{path: path}
	return func() { readMarks = orig }
}

func (s *readMarkStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.marks = map[string]map[string]ReadMark{}
	data, err := os.ReadFile(s.file())
	if err != nil {
		return
	}
	_ = json.Unmarshal(data, &s.marks)
	if s.marks == nil {
		s.marks = map[string]map[string]ReadMark{}
	}
}

func (s *readMarkStore) saveLocked() {
	data, err := json.Marshal(s.marks)
	if err != nil {
		return
	}
	tmp := s.file() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		logrus.Warnf("wa-mac: could not save read marks: %v", err)
		return
	}
	_ = os.Rename(tmp, s.file())
}

func (s *readMarkStore) update(deviceID, chatJID string, fn func(ReadMark) ReadMark) {
	if deviceID == "" || chatJID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	chats := s.marks[deviceID]
	if chats == nil {
		chats = map[string]ReadMark{}
		s.marks[deviceID] = chats
	}
	before := chats[chatJID]
	after := fn(before)
	if after == before {
		return
	}
	chats[chatJID] = after
	s.saveLocked()
}

// updateMany applies fn to several chats and saves once.
func (s *readMarkStore) updateMany(deviceID string, chats []string, fn func(ReadMark, string) ReadMark) {
	if deviceID == "" || len(chats) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	byChat := s.marks[deviceID]
	if byChat == nil {
		byChat = map[string]ReadMark{}
		s.marks[deviceID] = byChat
	}
	changed := false
	for _, chat := range chats {
		if chat == "" {
			continue
		}
		before := byChat[chat]
		after := fn(before, chat)
		if after != before {
			byChat[chat] = after
			changed = true
		}
	}
	if changed {
		s.saveLocked()
	}
}

func (s *readMarkStore) get(deviceID, chatJID string) ReadMark {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return s.marks[deviceID][chatJID]
}

// GetReadMark returns the read marker of a chat for a storage device id.
func GetReadMark(deviceID, chatJID string) ReadMark { return readMarks.get(deviceID, chatJID) }

// MarkChatReadUntil moves the read marker forward (it never goes back).
func MarkChatReadUntil(deviceID, chatJID string, until time.Time) {
	readMarks.update(deviceID, chatJID, func(m ReadMark) ReadMark {
		if until.After(m.ReadUntil) {
			m.ReadUntil = until.UTC()
		}
		m.ManualUnread = false
		return m
	})
}

// SetChatManualUnread records a "mark as unread" (or its undo).
func SetChatManualUnread(deviceID, chatJID string, unread bool) {
	readMarks.update(deviceID, chatJID, func(m ReadMark) ReadMark {
		m.ManualUnread = unread
		return m
	})
}

func wamacChatKeys(ctx context.Context, jid types.JID, client *whatsmeow.Client) []string {
	if jid.IsEmpty() {
		return nil
	}
	raw := jid.ToNonAD()
	keys := []string{raw.String()}
	if raw.Server == types.HiddenUserServer && client != nil {
		if norm := NormalizeJIDFromLID(ctx, raw, client).ToNonAD(); norm.String() != raw.String() {
			keys = append(keys, norm.String())
		}
	}
	return keys
}

func handleWamacReceipt(ctx context.Context, evt *events.Receipt, deviceID string, client *whatsmeow.Client) {
	if evt == nil || evt.Type != types.ReceiptTypeReadSelf {
		return
	}
	ts := evt.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	for _, key := range wamacChatKeys(ctx, evt.Chat, client) {
		MarkChatReadUntil(deviceID, key, ts)
	}
}

func handleWamacMarkChatAsRead(ctx context.Context, evt *events.MarkChatAsRead, deviceID string, client *whatsmeow.Client) {
	if evt == nil || evt.Action == nil {
		return
	}
	ts := evt.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	for _, key := range wamacChatKeys(ctx, evt.JID, client) {
		if evt.Action.GetRead() {
			MarkChatReadUntil(deviceID, key, ts)
		} else {
			SetChatManualUnread(deviceID, key, true)
		}
	}
}

func handleWamacHistorySync(ctx context.Context, evt *events.HistorySync, deviceID string, client *whatsmeow.Client) {
	if evt == nil || evt.Data == nil {
		return
	}
	until := map[string]time.Time{}
	var keys []string
	for _, conv := range evt.Data.GetConversations() {
		if conv.GetUnreadCount() != 0 || conv.GetMarkedAsUnread() {
			continue // unknown position: leave it counted as unread
		}
		ts := conv.GetConversationTimestamp()
		if ts == 0 {
			continue
		}
		jid, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		for _, key := range wamacChatKeys(ctx, jid, client) {
			if _, seen := until[key]; !seen {
				keys = append(keys, key)
			}
			until[key] = time.Unix(int64(ts), 0).UTC()
		}
	}
	// One write for the whole batch: a history sync carries many chats.
	readMarks.updateMany(deviceID, keys, func(m ReadMark, chat string) ReadMark {
		if t := until[chat]; t.After(m.ReadUntil) {
			m.ReadUntil = t
		}
		return m
	})
}

// handleWamacEvent is called from the main event handler for every event.
func handleWamacEvent(ctx context.Context, instance *DeviceInstance, rawEvt any) {
	if instance == nil {
		return
	}
	client := instance.GetClient()
	deviceID := instance.JID()
	switch evt := rawEvt.(type) {
	case *events.PairSuccess:
		handleWamacPairSuccess(instance)
	case *events.PairError:
		handleWamacPairError(instance, evt)
	case *events.Receipt:
		handleWamacReceipt(ctx, evt, deviceID, client)
	case *events.MarkChatAsRead:
		handleWamacMarkChatAsRead(ctx, evt, deviceID, client)
	case *events.HistorySync:
		handleWamacHistorySync(ctx, evt, deviceID, client)
	case *events.LabelEdit:
		handleWamacLabelEdit(evt, deviceID)
	case *events.LabelAssociationChat:
		handleWamacLabelChat(ctx, evt, deviceID, client)
	case *events.Connected:
		resyncWamacListsOnce(instance)
	}
}
