package whatsapp

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func withTempReadMarks(t *testing.T) {
	t.Helper()
	orig := readMarks
	readMarks = &readMarkStore{path: filepath.Join(t.TempDir(), "marks.json")}
	t.Cleanup(func() { readMarks = orig })
}

func TestReadMarkIsRead(t *testing.T) {
	now := time.Now()
	if (ReadMark{}).IsRead(now) {
		t.Fatal("no information must count as unread")
	}
	m := ReadMark{ReadUntil: now}
	if !m.IsRead(now.Add(-time.Second)) || m.IsRead(now.Add(time.Second)) {
		t.Fatal("read_until boundary wrong")
	}
	m.ManualUnread = true
	if m.IsRead(now.Add(-time.Hour)) {
		t.Fatal("manual unread must win")
	}
}

func TestReadMarksPersistAndOnlyMoveForward(t *testing.T) {
	withTempReadMarks(t)
	dev, chat := "dev@s.whatsapp.net", "1@s.whatsapp.net"
	t1 := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	t2 := t1.Add(30 * time.Minute)
	MarkChatReadUntil(dev, chat, t2)
	MarkChatReadUntil(dev, chat, t1)
	if got := GetReadMark(dev, chat).ReadUntil; !got.Equal(t2) {
		t.Fatalf("read marker went back: %v", got)
	}
	SetChatManualUnread(dev, chat, true)
	// A fresh store reads the same file.
	path := readMarks.path
	readMarks = &readMarkStore{path: path}
	got := GetReadMark(dev, chat)
	if !got.ReadUntil.Equal(t2) || !got.ManualUnread {
		t.Fatalf("not persisted: %+v", got)
	}
	MarkChatReadUntil(dev, chat, t2.Add(time.Minute))
	if GetReadMark(dev, chat).ManualUnread {
		t.Fatal("reading again must clear manual unread")
	}
}

func TestWamacReceiptAndMarkChatAsReadEvents(t *testing.T) {
	withTempReadMarks(t)
	dev := "dev@s.whatsapp.net"
	chat := types.NewJID("5561911112222", types.DefaultUserServer)
	ts := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)

	// Delivery receipts are ignored; read-self moves the marker.
	handleWamacReceipt(t.Context(), &events.Receipt{MessageSource: types.MessageSource{Chat: chat}, Type: types.ReceiptTypeDelivered, Timestamp: ts}, dev, nil)
	if !GetReadMark(dev, chat.String()).ReadUntil.IsZero() {
		t.Fatal("delivery receipt must not mark as read")
	}
	handleWamacReceipt(t.Context(), &events.Receipt{MessageSource: types.MessageSource{Chat: chat}, Type: types.ReceiptTypeReadSelf, Timestamp: ts}, dev, nil)
	if got := GetReadMark(dev, chat.String()).ReadUntil; !got.Equal(ts) {
		t.Fatalf("read-self not recorded: %v", got)
	}
	handleWamacMarkChatAsRead(t.Context(), &events.MarkChatAsRead{JID: chat, Timestamp: ts, Action: &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(false)}}, dev, nil)
	if !GetReadMark(dev, chat.String()).ManualUnread {
		t.Fatal("mark as unread not recorded")
	}
}

func TestWamacPairState(t *testing.T) {
	ResetPairState("wa-mac-test")
	if GetPairState("wa-mac-test").State != "idle" {
		t.Fatal("expected idle")
	}
	MarkPairCodeIssued("wa-mac-test")
	if GetPairState("wa-mac-test").State != "code_issued" {
		t.Fatal("expected code_issued")
	}
	RecordPairError("wa-mac-test", errors.New("bad code").Error())
	st := GetPairState("wa-mac-test")
	if st.State != "failed" || st.Error != "bad code" {
		t.Fatalf("unexpected: %+v", st)
	}
	if GetPairState("unknown-device").State != "idle" {
		t.Fatal("unknown device should be idle")
	}
}

func TestWamacHistorySyncSeedsOnlyFullyReadChats(t *testing.T) {
	withTempReadMarks(t)
	dev := "dev@s.whatsapp.net"
	ts := uint64(time.Now().Add(-time.Hour).Unix())
	evt := &events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: proto.String("5561911112222@s.whatsapp.net"), ConversationTimestamp: proto.Uint64(ts)},
		{ID: proto.String("5561933334444@s.whatsapp.net"), ConversationTimestamp: proto.Uint64(ts), UnreadCount: proto.Uint32(2)},
	}}}
	handleWamacHistorySync(t.Context(), evt, dev, nil)
	if got := GetReadMark(dev, "5561911112222@s.whatsapp.net").ReadUntil; got.Unix() != int64(ts) {
		t.Fatalf("read chat not seeded: %v", got)
	}
	if !GetReadMark(dev, "5561933334444@s.whatsapp.net").ReadUntil.IsZero() {
		t.Fatal("chat with unread messages must stay unknown")
	}
}
