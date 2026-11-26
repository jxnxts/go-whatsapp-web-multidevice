package rest

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/gofiber/fiber/v3"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"google.golang.org/protobuf/proto"
)

func TestBuildWamacLabelEditDefaultsToCustomList(t *testing.T) {
	patch, err := BuildWamacLabelEdit(wamacLabelEditRequest{LabelID: "101", Name: "Family"})
	if err != nil {
		t.Fatal(err)
	}
	if patch.Type != appstate.WAPatchRegular || len(patch.Mutations) != 1 {
		t.Fatalf("unexpected patch: %+v", patch)
	}
	m := patch.Mutations[0]
	if m.Index[0] != appstate.IndexLabelEdit || m.Index[1] != "101" || m.Version != 3 {
		t.Fatalf("unexpected index/version: %v %d", m.Index, m.Version)
	}
	act := m.Value.GetLabelEditAction()
	if act.GetName() != "Family" || act.GetType() != waSyncAction.LabelEditAction_CUSTOM || !act.GetIsActive() || act.GetDeleted() {
		t.Fatalf("unexpected action: %+v", act)
	}
	if act.OrderIndex != nil {
		t.Fatalf("order index should be unset")
	}
}

func TestBuildWamacLabelEditDeleteAndUnknownType(t *testing.T) {
	order := int32(3)
	patch, err := BuildWamacLabelEdit(wamacLabelEditRequest{LabelID: "7", Name: "X", Deleted: true, OrderIndex: &order})
	if err != nil {
		t.Fatal(err)
	}
	act := patch.Mutations[0].Value.GetLabelEditAction()
	if !act.GetDeleted() || act.GetOrderIndex() != 3 {
		t.Fatalf("unexpected action: %+v", act)
	}
	if _, err := BuildWamacLabelEdit(wamacLabelEditRequest{LabelID: "7", Name: "X", Type: "nope"}); err == nil {
		t.Fatal("expected error for unknown type")
	}
}

func newWamacRepo(t *testing.T) domainChatStorage.IChatStorageRepository {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, filepath.Join(t.TempDir(), "chatstorage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := chatstorage.NewStorageRepository(db)
	if err := repo.InitializeSchema(); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestCollectWamacInboxOnlyReceivedAndUnreadFilter(t *testing.T) {
	repo := newWamacRepo(t)
	t.Cleanup(whatsapp.UseReadMarksFile(filepath.Join(t.TempDir(), "marks.json")))
	dev := "5561900000000@s.whatsapp.net"
	now := time.Now().UTC().Truncate(time.Second)
	ana := "5561911112222@s.whatsapp.net"
	grp := "120363000000000000@g.us"
	for _, c := range []*domainChatStorage.Chat{
		{DeviceID: dev, JID: ana, Name: "Ana", LastMessageTime: now},
		{DeviceID: dev, JID: grp, Name: "Grupo", LastMessageTime: now.Add(-time.Minute)},
		{DeviceID: dev, JID: "status@broadcast", Name: "Status", LastMessageTime: now},
	} {
		if err := repo.StoreChat(c); err != nil {
			t.Fatal(err)
		}
	}
	msgs := []*domainChatStorage.Message{
		{ID: "A1", ChatJID: ana, DeviceID: dev, Sender: "5561911112222", Content: "oi", Timestamp: now.Add(-10 * time.Minute)},
		{ID: "A2", ChatJID: ana, DeviceID: dev, Sender: "5561911112222", Content: "tudo bem?", Timestamp: now},
		{ID: "A3", ChatJID: ana, DeviceID: dev, Sender: dev, Content: "meu", Timestamp: now, IsFromMe: true},
		{ID: "G1", ChatJID: grp, DeviceID: dev, Sender: "5561933334444", Content: "bom dia", Timestamp: now.Add(-time.Minute)},
		{ID: "OLD", ChatJID: ana, DeviceID: dev, Sender: "5561911112222", Content: "velha", Timestamp: now.Add(-48 * time.Hour)},
		{ID: "S1", ChatJID: "status@broadcast", DeviceID: dev, Sender: "x", Content: "story", Timestamp: now},
	}
	for _, m := range msgs {
		if err := repo.StoreMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	since := now.Add(-time.Hour)
	out, err := CollectWamacInbox(repo, dev, since, 10, false, func(jid, stored string) string {
		if stored != "" {
			return stored
		}
		return "nome:" + jid
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out {
		ids = append(ids, m.ID)
	}
	if len(ids) != 3 || ids[0] != "A2" || ids[1] != "G1" || ids[2] != "A1" {
		t.Fatalf("unexpected inbox order/content: %v", ids)
	}
	if !out[1].IsGroup || out[1].SenderName != "nome:5561933334444@s.whatsapp.net" {
		t.Fatalf("group sender not resolved: %+v", out[1])
	}

	// Read up to A1 on the phone: only A2 and G1 stay unread.
	whatsapp.MarkChatReadUntil(dev, ana, now.Add(-5*time.Minute))
	out, err = CollectWamacInbox(repo, dev, since, 10, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids = ids[:0]
	for _, m := range out {
		ids = append(ids, m.ID)
	}
	if len(ids) != 2 || ids[0] != "A2" || ids[1] != "G1" {
		t.Fatalf("unexpected unread inbox: %v", ids)
	}

	// Limit is honoured.
	out, _ = CollectWamacInbox(repo, dev, since, 1, false, nil)
	if len(out) != 1 || out[0].ID != "A2" {
		t.Fatalf("limit not applied: %+v", out)
	}
}

func TestWamacListsEndpoint(t *testing.T) {
	restore := whatsapp.UseWamacListsFile(filepath.Join(t.TempDir(), "lists.json"))
	defer restore()
	whatsapp.ApplyWamacLabelEdit("slot", "100", &waSyncAction.LabelEditAction{Name: proto.String("Work")}, time.Time{})
	whatsapp.ApplyWamacLabelChat("slot", "100", []string{"5561911112222@s.whatsapp.net"}, true, time.Time{})
	whatsapp.ApplyWamacLabelEdit("slot", "101", &waSyncAction.LabelEditAction{Name: proto.String("Gone"), Deleted: proto.Bool(true)}, time.Time{})

	device := whatsapp.NewDeviceInstance("slot", nil, nil)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("device", device)
		return c.Next()
	})
	InitRestWamac(app, nil)

	resp, err := app.Test(httptest.NewRequest("GET", "http://example.com/wa-mac/lists", nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		Results WamacListsResult `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	r := body.Results
	if r.Count != 2 || r.SyncedAt != nil {
		t.Fatalf("unexpected result: %+v", r)
	}
	if r.Lists[0].ID != "100" || r.Lists[0].Name != "Work" || r.Lists[0].Deleted || len(r.Lists[0].JIDs) != 1 {
		t.Fatalf("unexpected list: %+v", r.Lists[0])
	}
	if r.Lists[1].ID != "101" || !r.Lists[1].Deleted || r.Lists[1].JIDs == nil {
		t.Fatalf("deleted list should be listed with deleted=true and an empty jids array: %+v", r.Lists[1])
	}
}

func TestBuildWamacListsResultReportsSyncTime(t *testing.T) {
	restore := whatsapp.UseWamacListsFile(filepath.Join(t.TempDir(), "lists.json"))
	defer restore()
	at := time.Unix(1_800_000_000, 0).UTC()
	whatsapp.MarkWamacListsSynced("slot", at)
	r := BuildWamacListsResult("slot")
	if r.Count != 0 || r.SyncedAt == nil || !r.SyncedAt.Equal(at) {
		t.Fatalf("unexpected result: %+v", r)
	}
}
