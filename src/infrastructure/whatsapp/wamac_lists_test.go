package whatsapp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func withTempLists(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lists.json")
	restore := UseWamacListsFile(path)
	t.Cleanup(restore)
	return path
}

func customType() *waSyncAction.LabelEditAction_ListType {
	v := waSyncAction.LabelEditAction_CUSTOM
	return &v
}

func TestWamacListsFromEventsAndPersistence(t *testing.T) {
	path := withTempLists(t)
	dev := "5561900000000@s.whatsapp.net"
	ts := time.Unix(1_800_000_000, 0)

	handleWamacLabelEdit(&events.LabelEdit{LabelID: "100", Timestamp: ts, Action: &waSyncAction.LabelEditAction{
		Name: proto.String("Work"), Type: customType(), IsActive: proto.Bool(true),
	}}, dev)
	handleWamacLabelEdit(&events.LabelEdit{LabelID: "7", Timestamp: ts, Action: &waSyncAction.LabelEditAction{
		Name: proto.String("Old"), Deleted: proto.Bool(true),
	}}, dev)
	ana := types.NewJID("5561911112222", types.DefaultUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)
	ctx := context.Background()
	for _, jid := range []types.JID{ana, group} {
		handleWamacLabelChat(ctx, &events.LabelAssociationChat{JID: jid, LabelID: "100", Timestamp: ts,
			Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(true)}}, dev, nil)
	}
	handleWamacLabelChat(ctx, &events.LabelAssociationChat{JID: group, LabelID: "100", Timestamp: ts.Add(time.Minute),
		Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(false)}}, dev, nil)

	lists, synced := GetWamacLists(dev)
	if !synced.IsZero() {
		t.Fatalf("never synced, got %v", synced)
	}
	if len(lists) != 2 || lists[0].ID != "7" || lists[1].ID != "100" {
		t.Fatalf("unexpected lists (want numeric order): %+v", lists)
	}
	if !lists[0].Deleted || lists[0].Name != "Old" {
		t.Fatalf("deleted list not kept: %+v", lists[0])
	}
	work := lists[1]
	if work.Name != "Work" || work.Type != "CUSTOM" || work.Deleted || !work.Active {
		t.Fatalf("unexpected list: %+v", work)
	}
	if len(work.JIDs) != 1 || work.JIDs[0] != ana.String() {
		t.Fatalf("unexpected members: %v", work.JIDs)
	}
	if !work.UpdatedAt.Equal(ts.Add(time.Minute).UTC()) {
		t.Fatalf("updated_at should follow the newest event: %v", work.UpdatedAt)
	}

	// The copy returned is detached from the store.
	lists[1].JIDs[0] = "changed"

	// A new store on the same file sees the same state (persistence).
	MarkWamacListsSynced(dev, ts)
	wamacLists = &wamacListStore{path: path}
	again, synced := GetWamacLists(dev)
	if len(again) != 2 || again[1].JIDs[0] != ana.String() || !synced.Equal(ts.UTC()) {
		t.Fatalf("state not persisted: %+v %v", again, synced)
	}
	if other, _ := GetWamacLists("someone-else"); len(other) != 0 {
		t.Fatalf("lists leaked across devices: %+v", other)
	}
}

func TestWamacListRenameKeepsMembersAndDeleteFlag(t *testing.T) {
	withTempLists(t)
	dev := "dev@s.whatsapp.net"
	ApplyWamacLabelEdit(dev, "100", &waSyncAction.LabelEditAction{Name: proto.String("A")}, time.Time{})
	ApplyWamacLabelChat(dev, "100", []string{"1@s.whatsapp.net", "1@lid"}, true, time.Time{})
	ApplyWamacLabelEdit(dev, "100", &waSyncAction.LabelEditAction{Name: proto.String("B")}, time.Time{})
	lists, _ := GetWamacLists(dev)
	if lists[0].Name != "B" || len(lists[0].JIDs) != 2 || lists[0].Deleted {
		t.Fatalf("rename lost data: %+v", lists[0])
	}
	ApplyWamacLabelChat(dev, "100", []string{"1@s.whatsapp.net", "1@lid"}, false, time.Time{})
	ApplyWamacLabelEdit(dev, "100", &waSyncAction.LabelEditAction{Name: proto.String("B"), Deleted: proto.Bool(true)}, time.Time{})
	lists, _ = GetWamacLists(dev)
	if !lists[0].Deleted || len(lists[0].JIDs) != 0 {
		t.Fatalf("unexpected after delete: %+v", lists[0])
	}
}

func TestHandleWamacEventRoutesLabelEvents(t *testing.T) {
	withTempLists(t)
	instance := NewDeviceInstance("slot", nil, nil)
	handleWamacEvent(context.Background(), instance, &events.LabelEdit{LabelID: "100",
		Action: &waSyncAction.LabelEditAction{Name: proto.String("Trip")}})
	// Without a logged-in JID the device id is empty and nothing is stored.
	if lists, _ := GetWamacLists(""); len(lists) != 0 {
		t.Fatalf("stored without a device id: %+v", lists)
	}
}

func TestResyncWamacListsWithoutClientIsNoop(t *testing.T) {
	withTempLists(t)
	if err := ResyncWamacLists(context.Background(), nil, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, synced := GetWamacLists("dev"); !synced.IsZero() {
		t.Fatal("a resync without a client must not mark the device as synced")
	}
}
