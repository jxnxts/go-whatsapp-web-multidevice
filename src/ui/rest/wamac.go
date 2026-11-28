package rest

// Endpoints used by the wa-mac companion (the `wa` CLI on the owner's Mac):
// mute, mark as unread, labels/lists (and the lists this device knows, since
// WhatsApp Desktop for Mac does not show them), pairing progress and a
// read-only inbox of the messages this device received. Nothing here sends
// read receipts.

import (
	"context"
	"sort"
	"strings"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/gofiber/fiber/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	wamacInboxDefaultLimit = 50
	wamacInboxMaxLimit     = 200
	wamacInboxMaxChats     = 300
)

// Wamac holds the wa-mac companion endpoints.
type Wamac struct {
	ChatStorage domainChatStorage.IChatStorageRepository
}

// InitRestWamac registers the wa-mac companion endpoints on a device-scoped router.
func InitRestWamac(app fiber.Router, chatStorage domainChatStorage.IChatStorageRepository) Wamac {
	rest := Wamac{ChatStorage: chatStorage}
	app.Get("/wa-mac/pair-status", rest.PairStatus)
	app.Get("/wa-mac/inbox", rest.Inbox)
	app.Post("/chat/:chat_jid/mute", rest.MuteChat)
	app.Post("/chat/:chat_jid/read", rest.MarkChatRead)
	app.Post("/chat/:chat_jid/label", rest.LabelChat)
	app.Post("/label", rest.EditLabel)
	app.Get("/wa-mac/lists", rest.Lists)
	app.Post("/wa-mac/lists/resync", rest.ResyncLists)
	return rest
}

func wamacBadRequest(c fiber.Ctx, msg string) error {
	return c.Status(fiber.StatusBadRequest).JSON(utils.ResponseData{Status: 400, Code: "BAD_REQUEST", Message: msg})
}

func wamacOK(c fiber.Ctx, msg string, results any) error {
	return c.JSON(utils.ResponseData{Status: 200, Code: "SUCCESS", Message: msg, Results: results})
}

// wamacStorageDeviceID mirrors the usecase rule: after login the storage key is
// the account JID, not the user-facing device alias.
func wamacStorageDeviceID(instance *whatsapp.DeviceInstance, client *whatsmeow.Client) string {
	if instance != nil {
		if jid := instance.JID(); jid != "" {
			return jid
		}
	}
	if client != nil && client.Store != nil && client.Store.ID != nil {
		return client.Store.ID.ToNonAD().String()
	}
	if instance != nil {
		return instance.ID()
	}
	return ""
}

func wamacClient(c fiber.Ctx) (*whatsapp.DeviceInstance, *whatsmeow.Client, context.Context) {
	instance := getDeviceFromCtx(c)
	ctx := whatsapp.ContextWithDevice(c.Context(), instance)
	return instance, whatsapp.ClientFromContext(ctx), ctx
}

func wamacTargetJID(c fiber.Ctx, client *whatsmeow.Client) (types.JID, error) {
	raw, err := chatJIDParam(c)
	if err != nil {
		return types.JID{}, err
	}
	if client == nil {
		return types.JID{}, pkgError.ErrWaCLI
	}
	return utils.ValidateJidWithLogin(client, raw)
}

// ---------------------------------------------------------------- pairing

// PairStatus reports the last pairing attempt plus the live connection state.
func (h *Wamac) PairStatus(c fiber.Ctx) error {
	instance, client, _ := wamacClient(c)
	out := map[string]any{"is_connected": false, "is_logged_in": false}
	if instance != nil {
		out["device_id"] = instance.ID()
		out["jid"] = instance.JID()
		out["pair"] = whatsapp.GetPairState(instance.ID())
	}
	if client != nil {
		out["is_connected"] = client.IsConnected()
		out["is_logged_in"] = client.IsLoggedIn()
	}
	return wamacOK(c, "wa-mac pair status", out)
}

// ---------------------------------------------------------------- mute

type wamacMuteRequest struct {
	Muted           bool  `json:"muted"`
	DurationSeconds int64 `json:"duration_seconds"` // 0 with muted=true: forever
}

// MuteChat mutes or unmutes a chat through an app-state patch.
func (h *Wamac) MuteChat(c fiber.Ctx) error {
	var req wamacMuteRequest
	if err := c.Bind().Body(&req); err != nil {
		return wamacBadRequest(c, "Invalid request body")
	}
	if req.DurationSeconds < 0 {
		return wamacBadRequest(c, "duration_seconds must be >= 0")
	}
	_, client, ctx := wamacClient(c)
	target, err := wamacTargetJID(c, client)
	if err != nil {
		return wamacBadRequest(c, err.Error())
	}
	chat := utils.ResolveAppStateChat(ctx, client, target)
	patch := utils.BuildMutePatch(chat, req.Muted, time.Duration(req.DurationSeconds)*time.Second)
	utils.PanicIfNeeded(client.SendAppState(ctx, patch))
	return wamacOK(c, "Chat mute updated", map[string]any{
		"chat_jid": target.String(), "muted": req.Muted, "duration_seconds": req.DurationSeconds,
	})
}

// ---------------------------------------------------------------- read / unread

type wamacReadRequest struct {
	Read bool `json:"read"`
}

// lastMessageKey finds the newest stored message of chat (stored under its
// phone-number form) and keys it to keyChat, the form the patch is indexed by.
func (h *Wamac) lastMessageKey(deviceID string, chat, keyChat types.JID) (time.Time, *waCommon.MessageKey) {
	if h.ChatStorage == nil || deviceID == "" {
		return time.Now(), nil
	}
	msgs, err := h.ChatStorage.GetMessages(&domainChatStorage.MessageFilter{DeviceID: deviceID, ChatJID: chat.String(), Limit: 1})
	if err != nil || len(msgs) == 0 || msgs[0] == nil {
		return time.Now(), nil
	}
	m := msgs[0]
	key := &waCommon.MessageKey{
		RemoteJID: proto.String(keyChat.String()),
		FromMe:    proto.Bool(m.IsFromMe),
		ID:        proto.String(m.ID),
	}
	if chat.Server == types.GroupServer && !m.IsFromMe && m.Sender != "" {
		sender := m.Sender
		if !strings.Contains(sender, "@") {
			sender += "@" + types.DefaultUserServer
		}
		key.Participant = proto.String(sender)
	}
	return m.Timestamp, key
}

// MarkChatRead marks a chat as read or unread (chat-level flag only; it does
// not send read receipts to the sender).
func (h *Wamac) MarkChatRead(c fiber.Ctx) error {
	var req wamacReadRequest
	if err := c.Bind().Body(&req); err != nil {
		return wamacBadRequest(c, "Invalid request body")
	}
	instance, client, ctx := wamacClient(c)
	target, err := wamacTargetJID(c, client)
	if err != nil {
		return wamacBadRequest(c, err.Error())
	}
	deviceID := wamacStorageDeviceID(instance, client)
	chat := utils.ResolveAppStateChat(ctx, client, target)
	ts, key := h.lastMessageKey(deviceID, target, chat.Primary)
	patch := utils.BuildMarkReadPatch(chat, req.Read, ts, key)
	utils.PanicIfNeeded(client.SendAppState(ctx, patch))
	if req.Read {
		whatsapp.MarkChatReadUntil(deviceID, target.String(), time.Now())
	} else {
		whatsapp.SetChatManualUnread(deviceID, target.String(), true)
	}
	return wamacOK(c, "Chat read state updated", map[string]any{
		"chat_jid": target.String(), "read": req.Read, "has_message_key": key != nil,
	})
}

// ---------------------------------------------------------------- labels / lists

type wamacLabelChatRequest struct {
	LabelID string `json:"label_id"`
	Labeled bool   `json:"labeled"`
}

// LabelChat adds a chat to (or removes it from) a label/list.
func (h *Wamac) LabelChat(c fiber.Ctx) error {
	var req wamacLabelChatRequest
	if err := c.Bind().Body(&req); err != nil {
		return wamacBadRequest(c, "Invalid request body")
	}
	req.LabelID = strings.TrimSpace(req.LabelID)
	if req.LabelID == "" {
		return wamacBadRequest(c, "label_id is required")
	}
	_, client, ctx := wamacClient(c)
	target, err := wamacTargetJID(c, client)
	if err != nil {
		return wamacBadRequest(c, err.Error())
	}
	utils.PanicIfNeeded(client.SendAppState(ctx, appstate.BuildLabelChat(target, req.LabelID, req.Labeled)))
	return wamacOK(c, "Chat label updated", map[string]any{
		"chat_jid": target.String(), "label_id": req.LabelID, "labeled": req.Labeled,
	})
}

type wamacLabelEditRequest struct {
	LabelID    string `json:"label_id"`
	Name       string `json:"name"`
	Color      int32  `json:"color"`
	Type       string `json:"type"` // LabelEditAction.ListType name; default CUSTOM
	OrderIndex *int32 `json:"order_index"`
	Deleted    bool   `json:"deleted"`
	IsActive   *bool  `json:"is_active"`
}

// BuildWamacLabelEdit builds the app-state patch for creating, renaming or
// deleting a label/list. Unlike appstate.BuildLabelEdit it also carries the
// list type (CUSTOM for the "Lists" of personal accounts), order and active flag.
func BuildWamacLabelEdit(req wamacLabelEditRequest) (appstate.PatchInfo, error) {
	typeName := strings.ToUpper(strings.TrimSpace(req.Type))
	if typeName == "" {
		typeName = "CUSTOM"
	}
	typeValue, ok := waSyncAction.LabelEditAction_ListType_value[typeName]
	if !ok {
		return appstate.PatchInfo{}, pkgError.ValidationError("unknown label type: " + req.Type)
	}
	listType := waSyncAction.LabelEditAction_ListType(typeValue)
	active := true
	if req.IsActive != nil {
		active = *req.IsActive
	}
	action := &waSyncAction.LabelEditAction{
		Name:     proto.String(req.Name),
		Color:    proto.Int32(req.Color),
		Deleted:  proto.Bool(req.Deleted),
		Type:     &listType,
		IsActive: proto.Bool(active),
	}
	if req.OrderIndex != nil {
		action.OrderIndex = proto.Int32(*req.OrderIndex)
	}
	return appstate.PatchInfo{
		Type: appstate.WAPatchRegular,
		Mutations: []appstate.MutationInfo{{
			Index:   []string{appstate.IndexLabelEdit, req.LabelID},
			Version: 3,
			Value:   &waSyncAction.SyncActionValue{LabelEditAction: action},
		}},
	}, nil
}

// EditLabel creates, renames or deletes a label/list.
func (h *Wamac) EditLabel(c fiber.Ctx) error {
	var req wamacLabelEditRequest
	if err := c.Bind().Body(&req); err != nil {
		return wamacBadRequest(c, "Invalid request body")
	}
	req.LabelID = strings.TrimSpace(req.LabelID)
	req.Name = strings.TrimSpace(req.Name)
	if req.LabelID == "" {
		return wamacBadRequest(c, "label_id is required")
	}
	if req.Name == "" && !req.Deleted {
		return wamacBadRequest(c, "name is required")
	}
	patch, err := BuildWamacLabelEdit(req)
	if err != nil {
		return wamacBadRequest(c, err.Error())
	}
	_, client, ctx := wamacClient(c)
	if client == nil {
		utils.PanicIfNeeded(pkgError.ErrWaCLI)
	}
	utils.MustLogin(client)
	utils.PanicIfNeeded(client.SendAppState(ctx, patch))
	return wamacOK(c, "Label updated", map[string]any{
		"label_id": req.LabelID, "name": req.Name, "deleted": req.Deleted,
		"type": patch.Mutations[0].Value.GetLabelEditAction().GetType().String(),
	})
}

// WamacListsResult is the body of GET /wa-mac/lists.
type WamacListsResult struct {
	Count    int                  `json:"count"`
	Lists    []whatsapp.WamacList `json:"lists"`
	SyncedAt *time.Time           `json:"synced_at"`
}

// BuildWamacListsResult wraps the stored lists of a device for the API.
func BuildWamacListsResult(deviceID string) WamacListsResult {
	lists, synced := whatsapp.GetWamacLists(deviceID)
	out := WamacListsResult{Count: len(lists), Lists: lists}
	if !synced.IsZero() {
		out.SyncedAt = &synced
	}
	return out
}

func (h *Wamac) resync(c fiber.Ctx) (string, error) {
	instance, client, ctx := wamacClient(c)
	deviceID := wamacStorageDeviceID(instance, client)
	if deviceID == "" {
		return "", pkgError.ValidationError("device identification required")
	}
	if client == nil {
		return "", pkgError.ErrWaCLI
	}
	utils.MustLogin(client)
	return deviceID, whatsapp.ResyncWamacLists(ctx, client, deviceID)
}

// Lists returns the chat lists this device knows, deleted ones included (with
// deleted=true). With resync=true it first re-fetches the lists from WhatsApp.
func (h *Wamac) Lists(c fiber.Ctx) error {
	if fiber.Query[bool](c, "resync", false) {
		deviceID, err := h.resync(c)
		utils.PanicIfNeeded(err)
		return wamacOK(c, "wa-mac lists", BuildWamacListsResult(deviceID))
	}
	instance, client, _ := wamacClient(c)
	deviceID := wamacStorageDeviceID(instance, client)
	if deviceID == "" {
		return wamacBadRequest(c, "device identification required")
	}
	return wamacOK(c, "wa-mac lists", BuildWamacListsResult(deviceID))
}

// ResyncLists re-fetches every list and its chats from WhatsApp.
func (h *Wamac) ResyncLists(c fiber.Ctx) error {
	deviceID, err := h.resync(c)
	utils.PanicIfNeeded(err)
	return wamacOK(c, "wa-mac lists resynced", BuildWamacListsResult(deviceID))
}

// ---------------------------------------------------------------- inbox

// WamacInboxMessage is one received message as returned by /wa-mac/inbox.
type WamacInboxMessage struct {
	ID         string    `json:"id"`
	ChatJID    string    `json:"chat_jid"`
	ChatName   string    `json:"chat_name"`
	IsGroup    bool      `json:"is_group"`
	Sender     string    `json:"sender"`
	SenderName string    `json:"sender_name,omitempty"`
	Content    string    `json:"content"`
	MediaType  string    `json:"media_type,omitempty"`
	Filename   string    `json:"filename,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
	Read       bool      `json:"read"`
}

func wamacSkipChat(jid string) bool {
	return jid == "" || jid == "status@broadcast" || strings.HasSuffix(jid, "@newsletter") || strings.HasSuffix(jid, "@broadcast")
}

// CollectWamacInbox lists received (not sent) messages newer than since.
func CollectWamacInbox(repo domainChatStorage.IChatStorageRepository, deviceID string, since time.Time, limit int, unreadOnly bool, names func(jid, stored string) string) ([]WamacInboxMessage, error) {
	if limit <= 0 {
		limit = wamacInboxDefaultLimit
	}
	if limit > wamacInboxMaxLimit {
		limit = wamacInboxMaxLimit
	}
	chats, err := repo.GetChats(&domainChatStorage.ChatFilter{DeviceID: deviceID, Limit: wamacInboxMaxChats})
	if err != nil {
		return nil, err
	}
	notFromMe := false
	out := make([]WamacInboxMessage, 0, limit)
	for _, chat := range chats {
		if chat == nil || wamacSkipChat(chat.JID) {
			continue
		}
		if !chat.LastMessageTime.IsZero() && chat.LastMessageTime.Before(since) {
			break // chats come newest first
		}
		start := since
		msgs, err := repo.GetMessages(&domainChatStorage.MessageFilter{
			DeviceID: deviceID, ChatJID: chat.JID, StartTime: &start, IsFromMe: &notFromMe, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		mark := whatsapp.GetReadMark(deviceID, chat.JID)
		chatName := chat.Name
		if names != nil {
			chatName = names(chat.JID, chat.Name)
		}
		for _, m := range msgs {
			if m == nil || m.MediaType == "call" {
				continue
			}
			read := mark.IsRead(m.Timestamp)
			if unreadOnly && read {
				continue
			}
			item := WamacInboxMessage{
				ID: m.ID, ChatJID: chat.JID, ChatName: chatName,
				IsGroup: strings.HasSuffix(chat.JID, "@"+types.GroupServer),
				Sender:  m.Sender, Content: m.Content, MediaType: m.MediaType, Filename: m.Filename,
				Timestamp: m.Timestamp, Read: read,
			}
			if item.IsGroup && names != nil && m.Sender != "" {
				sender := m.Sender
				if !strings.Contains(sender, "@") {
					sender += "@" + types.DefaultUserServer
				}
				item.SenderName = names(sender, "")
			}
			out = append(out, item)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Inbox returns the received messages GOWA captured, newest first. It never
// marks anything as read.
func (h *Wamac) Inbox(c fiber.Ctx) error {
	since := time.Now().Add(-24 * time.Hour)
	if raw := strings.TrimSpace(c.Query("since")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return wamacBadRequest(c, "since must be RFC3339")
		}
		since = parsed
	}
	limit := fiber.Query[int](c, "limit", wamacInboxDefaultLimit)
	unreadOnly := fiber.Query[bool](c, "unread_only", false)
	instance, client, ctx := wamacClient(c)
	deviceID := wamacStorageDeviceID(instance, client)
	if deviceID == "" || h.ChatStorage == nil {
		return wamacBadRequest(c, "device identification required")
	}
	resolver := whatsapp.NewChatDisplayNameResolver(ctx, client)
	names := func(jid, stored string) string { return resolver.Resolve(ctx, jid, stored) }
	msgs, err := CollectWamacInbox(h.ChatStorage, deviceID, since, limit, unreadOnly, names)
	utils.PanicIfNeeded(err)
	return wamacOK(c, "wa-mac inbox", map[string]any{
		"since": since.UTC().Format(time.RFC3339), "count": len(msgs), "messages": msgs,
	})
}
