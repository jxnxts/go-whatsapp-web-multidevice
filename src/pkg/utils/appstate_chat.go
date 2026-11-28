package utils

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/types"
)

// AppStateChat is the chat an app-state mutation (pin, archive, mute, mark
// read) is about, in the forms WhatsApp may have indexed it under.
//
// Since the account's chat database moved to LIDs, the phone indexes the
// app-state records of one-to-one chats by the @lid JID ("pin_v1", "<n>@lid").
// A mutation indexed by the phone-number JID is a separate record: the phone
// applies it when it arrives, but the record under the LID keeps its own value,
// so a pin set by the phone (or echoed back by it) survives an unpin sent under
// the phone number. Primary is the form the phone uses (the LID when it is
// known); Alt is the other form, under which older companion builds wrote.
type AppStateChat struct {
	Primary types.JID
	Alt     types.JID
}

// HasAlt reports whether the chat has a second form to clear.
func (c AppStateChat) HasAlt() bool {
	return !c.Alt.IsEmpty() && c.Alt != c.Primary
}

// ResolveAppStateChat returns the app-state forms of a chat JID. Groups and
// other non-user JIDs have a single form.
func ResolveAppStateChat(ctx context.Context, client *whatsmeow.Client, jid types.JID) AppStateChat {
	return appStateChatForms(jid,
		func(pn types.JID) types.JID { return ResolvePhoneToLID(ctx, pn, client) },
		func(lid types.JID) types.JID { return ResolveLIDToPhone(ctx, lid, client) },
	)
}

func appStateChatForms(jid types.JID, lidForPN, pnForLID func(types.JID) types.JID) AppStateChat {
	jid = jid.ToNonAD()
	var lid, pn types.JID
	switch jid.Server {
	case types.HiddenUserServer:
		lid = jid
		if p := pnForLID(jid); !p.IsEmpty() && p.Server == types.DefaultUserServer {
			pn = p.ToNonAD()
		}
	case types.DefaultUserServer:
		pn = jid
		if l := lidForPN(jid); !l.IsEmpty() && l.Server == types.HiddenUserServer {
			lid = l.ToNonAD()
		}
	default:
		return AppStateChat{Primary: jid}
	}
	if lid.IsEmpty() {
		return AppStateChat{Primary: pn}
	}
	return AppStateChat{Primary: lid, Alt: pn}
}

// BuildPinPatch pins or unpins a chat under its primary form. Unpinning also
// clears the alt form, so a stale pin left there does not keep the chat pinned.
func BuildPinPatch(chat AppStateChat, pin bool) appstate.PatchInfo {
	patch := appstate.BuildPin(chat.Primary, pin)
	if !pin && chat.HasAlt() {
		patch.Mutations = append(patch.Mutations, appstate.BuildPin(chat.Alt, false).Mutations...)
	}
	return patch
}

// BuildArchivePatch archives or unarchives a chat under its primary form.
// Unarchiving also clears the archive record of the alt form, and archiving
// also clears its pin (archiving unpins, as whatsmeow does for the primary).
func BuildArchivePatch(chat AppStateChat, archive bool, lastMessageTimestamp time.Time) appstate.PatchInfo {
	patch := appstate.BuildArchive(chat.Primary, archive, lastMessageTimestamp, nil)
	if !chat.HasAlt() {
		return patch
	}
	if archive {
		patch.Mutations = append(patch.Mutations, appstate.BuildPin(chat.Alt, false).Mutations...)
	} else {
		patch.Mutations = append(patch.Mutations, appstate.BuildArchive(chat.Alt, false, lastMessageTimestamp, nil).Mutations...)
	}
	return patch
}

// BuildMutePatch mutes or unmutes a chat under its primary form. Unmuting also
// clears the alt form.
func BuildMutePatch(chat AppStateChat, mute bool, duration time.Duration) appstate.PatchInfo {
	patch := appstate.BuildMute(chat.Primary, mute, duration)
	if !mute && chat.HasAlt() {
		patch.Mutations = append(patch.Mutations, appstate.BuildMuteAbs(chat.Alt, false, nil).Mutations...)
	}
	return patch
}

// BuildMarkReadPatch marks a chat as read or unread under its primary form.
// Marking it read also clears an unread mark left under the alt form.
func BuildMarkReadPatch(chat AppStateChat, read bool, lastMessageTimestamp time.Time, lastMessageKey *waCommon.MessageKey) appstate.PatchInfo {
	patch := appstate.BuildMarkChatAsRead(chat.Primary, read, lastMessageTimestamp, lastMessageKey)
	if read && chat.HasAlt() {
		patch.Mutations = append(patch.Mutations, appstate.BuildMarkChatAsRead(chat.Alt, true, lastMessageTimestamp, nil).Mutations...)
	}
	return patch
}
