package utils

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
)

var (
	testPN  = types.NewJID("5511900000001", types.DefaultUserServer)
	testLID = types.NewJID("123456789012345", types.HiddenUserServer)
)

func testLookups(known bool) (func(types.JID) types.JID, func(types.JID) types.JID) {
	lidForPN := func(pn types.JID) types.JID {
		if known && pn.User == testPN.User {
			return testLID
		}
		return types.JID{}
	}
	pnForLID := func(lid types.JID) types.JID {
		if known && lid.User == testLID.User {
			return testPN
		}
		return lid // ResolveLIDToPhone returns the LID itself when it does not know the number
	}
	return lidForPN, pnForLID
}

func TestAppStateChatFormsPrefersLID(t *testing.T) {
	lidForPN, pnForLID := testLookups(true)
	for _, in := range []types.JID{testPN, testLID, {User: testPN.User, Server: types.DefaultUserServer, Device: 21}} {
		got := appStateChatForms(in, lidForPN, pnForLID)
		if got.Primary != testLID || got.Alt != testPN || !got.HasAlt() {
			t.Fatalf("%s: got primary=%s alt=%s", in, got.Primary, got.Alt)
		}
	}
}

func TestAppStateChatFormsWithoutMapping(t *testing.T) {
	lidForPN, pnForLID := testLookups(false)
	if got := appStateChatForms(testPN, lidForPN, pnForLID); got.Primary != testPN || got.HasAlt() {
		t.Fatalf("phone without LID: got primary=%s alt=%s", got.Primary, got.Alt)
	}
	if got := appStateChatForms(testLID, lidForPN, pnForLID); got.Primary != testLID || got.HasAlt() {
		t.Fatalf("LID without phone: got primary=%s alt=%s", got.Primary, got.Alt)
	}
}

func TestAppStateChatFormsGroup(t *testing.T) {
	group := types.NewJID("120363000000000001", types.GroupServer)
	called := false
	lookup := func(types.JID) types.JID { called = true; return testLID }
	got := appStateChatForms(group, lookup, lookup)
	if got.Primary != group || got.HasAlt() || called {
		t.Fatalf("group: got primary=%s alt=%s lookup=%v", got.Primary, got.Alt, called)
	}
}

type wantMutation struct {
	index string
	jid   types.JID
}

func checkMutations(t *testing.T, name string, patch appstate.PatchInfo, want []wantMutation) {
	t.Helper()
	if len(patch.Mutations) != len(want) {
		t.Fatalf("%s: %d mutations, want %d", name, len(patch.Mutations), len(want))
	}
	for i, w := range want {
		idx := patch.Mutations[i].Index
		if len(idx) < 2 || idx[0] != w.index || idx[1] != w.jid.String() {
			t.Fatalf("%s: mutation %d index %v, want [%s %s]", name, i, idx, w.index, w.jid)
		}
	}
}

func TestBuildPinPatch(t *testing.T) {
	chat := AppStateChat{Primary: testLID, Alt: testPN}
	pin := BuildPinPatch(chat, true)
	checkMutations(t, "pin", pin, []wantMutation{{appstate.IndexPin, testLID}})
	if !pin.Mutations[0].Value.GetPinAction().GetPinned() {
		t.Fatal("pin: value is not pinned")
	}

	unpin := BuildPinPatch(chat, false)
	checkMutations(t, "unpin", unpin, []wantMutation{{appstate.IndexPin, testLID}, {appstate.IndexPin, testPN}})
	for i, m := range unpin.Mutations {
		if m.Value.GetPinAction().GetPinned() {
			t.Fatalf("unpin: mutation %d still pins", i)
		}
	}

	checkMutations(t, "unpin single form", BuildPinPatch(AppStateChat{Primary: testPN}, false),
		[]wantMutation{{appstate.IndexPin, testPN}})
}

func TestBuildArchivePatch(t *testing.T) {
	chat := AppStateChat{Primary: testLID, Alt: testPN}
	now := time.Now()
	checkMutations(t, "archive", BuildArchivePatch(chat, true, now), []wantMutation{
		{appstate.IndexArchive, testLID}, {appstate.IndexPin, testLID}, {appstate.IndexPin, testPN},
	})
	unarchive := BuildArchivePatch(chat, false, now)
	checkMutations(t, "unarchive", unarchive, []wantMutation{
		{appstate.IndexArchive, testLID}, {appstate.IndexArchive, testPN},
	})
	for i, m := range unarchive.Mutations {
		if m.Value.GetArchiveChatAction().GetArchived() {
			t.Fatalf("unarchive: mutation %d still archives", i)
		}
	}
}

func TestBuildMutePatch(t *testing.T) {
	chat := AppStateChat{Primary: testLID, Alt: testPN}
	checkMutations(t, "mute", BuildMutePatch(chat, true, time.Hour), []wantMutation{{appstate.IndexMute, testLID}})
	unmute := BuildMutePatch(chat, false, 0)
	checkMutations(t, "unmute", unmute, []wantMutation{{appstate.IndexMute, testLID}, {appstate.IndexMute, testPN}})
	for i, m := range unmute.Mutations {
		if m.Value.GetMuteAction().GetMuted() {
			t.Fatalf("unmute: mutation %d still mutes", i)
		}
	}
}

func TestBuildMarkReadPatch(t *testing.T) {
	chat := AppStateChat{Primary: testLID, Alt: testPN}
	now := time.Now()
	checkMutations(t, "unread", BuildMarkReadPatch(chat, false, now, nil),
		[]wantMutation{{appstate.IndexMarkChatAsRead, testLID}})
	read := BuildMarkReadPatch(chat, true, now, nil)
	checkMutations(t, "read", read, []wantMutation{
		{appstate.IndexMarkChatAsRead, testLID}, {appstate.IndexMarkChatAsRead, testPN},
	})
	for i, m := range read.Mutations {
		if !m.Value.GetMarkChatAsReadAction().GetRead() {
			t.Fatalf("read: mutation %d marks unread", i)
		}
	}
}
