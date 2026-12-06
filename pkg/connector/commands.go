package connector

import (
	"context"
	"fmt"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

var cmdToggleEncryption = &commands.FullHandler{
	Func: fnToggleEncryption,
	Name: "toggle-encryption",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Toggle Messenger-side encryption for the current room",
	},
	RequiresPortal: true,
	RequiresLogin:  true,
}

func fnToggleEncryption(ce *commands.Event) {
	if ce.Portal.RoomType != database.RoomTypeDM {
		ce.Reply("Only private chats can be toggled between encrypted and unencrypted")
		return
	}
	login, _, err := ce.Portal.FindPreferredLogin(ce.Ctx, ce.User, false)
	if err != nil {
		ce.Reply("Failed to find login for room")
		ce.Log.Err(err).Msg("Failed to find login for room")
		return
	}
	cli := login.Client.(*MetaClient)
	meta := ce.Portal.Metadata.(*metaid.PortalMetadata)
	if meta.ThreadType.IsWhatsApp() {
		meta.ThreadType = table.ONE_TO_ONE
		ce.Reply("Messages in this room will now be sent unencrypted over Messenger")
	} else {
		if len(ce.Args) == 0 || ce.Args[0] != "--force" {
			threadID := metaid.ParseFBPortalID(ce.Portal.ID)
			_, err = cli.CreateWhatsAppDM(ce.Ctx, threadID, time.Now())
			if err != nil {
				ce.Log.Err(err).Msg("Failed to create WhatsApp thread")
				ce.Reply("Failed to create WhatsApp thread")
			}
		}
		meta.ThreadType = table.ENCRYPTED_OVER_WA_ONE_TO_ONE
		ce.Reply("Messages in this room will now be sent encrypted over WhatsApp")
	}
	err = ce.Portal.Save(ce.Ctx)
	if err != nil {
		ce.Log.Err(err).Msg("Failed to update portal in database")
	}
}

var cmdRebuildPortal = &commands.FullHandler{
	Func: fnRebuildPortal,
	Name: "rebuild-portal",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Delete the current room and create it again, bridging the chat history from the start",
	},
	RequiresPortal: true,
	RequiresLogin:  true,
}

// fnRebuildPortal replaces the Matrix room of a portal with a new one. Homeservers without batch
// sending can't insert old messages into an existing room, so the only way to get the history of
// such a room is to start over and let the initial backfill fetch it (see history_on_create).
func fnRebuildPortal(ce *commands.Event) {
	login, _, err := ce.Portal.FindPreferredLogin(ce.Ctx, ce.User, false)
	if err != nil {
		ce.Reply("Failed to find login for room")
		ce.Log.Err(err).Msg("Failed to find login for room")
		return
	}
	// Make sure the chat info is available before removing anything.
	var info *bridgev2.ChatInfo
	if ce.Portal.Metadata.(*metaid.PortalMetadata).ThreadType.IsWhatsApp() {
		info, err = login.Client.GetChatInfo(ce.Ctx, ce.Portal)
	} else {
		// Info for plain Messenger threads only arrives in sync events and can't be requested,
		// so reuse what the portal and its current room already have.
		info, err = login.Client.(*MetaClient).chatInfoFromExistingRoom(ce.Ctx, ce.Portal)
	}
	if err != nil {
		ce.Log.Err(err).Msg("Failed to get chat info for rebuilding portal")
		ce.Reply("Failed to get chat info: %v", err)
		return
	} else if info == nil {
		ce.Reply("Chat info not found")
		return
	}
	portalKey := ce.Portal.PortalKey
	oldMXID := ce.Portal.MXID
	// The bridged messages have to be forgotten too, otherwise backfill drops every fetched
	// message as a duplicate and the new room stays empty. Message.DeleteInChunks can't be used:
	// it is only a pre-step for huge portals on SQLite (normally the portal row's cascade deletes
	// the messages), so it does nothing here.
	if _, err = ce.Bridge.DB.Message.GetDB().Exec(ce.Ctx,
		"DELETE FROM message WHERE bridge_id=$1 AND room_id=$2 AND room_receiver=$3",
		ce.Bridge.DB.BridgeID, portalKey.ID, portalKey.Receiver,
	); err != nil {
		ce.Log.Err(err).Msg("Failed to delete old messages while rebuilding portal")
		ce.Reply("Failed to forget the old messages, not rebuilding: %v", err)
		return
	}
	if err = ce.Portal.RemoveMXID(ce.Ctx); err != nil {
		ce.Reply("Failed to remove portal mxid: %v", err)
		return
	}
	ce.MessageStatus.DisableMSS = true
	if err = ce.Bot.DeleteRoom(ce.Ctx, oldMXID, false); err != nil {
		ce.Log.Err(err).Msg("Failed to clean up old room while rebuilding portal")
	}
	portal, err := ce.Bridge.GetExistingPortalByKey(ce.Ctx, portalKey)
	if err != nil || portal == nil {
		ce.Log.Err(err).Msg("Failed to get portal after removing room")
		ce.Reply("Removed the old room, but failed to get the portal to create a new one")
		return
	}
	if err = portal.CreateMatrixRoom(ce.Ctx, login, info); err != nil {
		ce.Log.Err(err).Msg("Failed to create new portal room")
		ce.Reply("Removed the old room, but failed to create a new one: %v", err)
		return
	}
	ce.Reply("Rebuilt the portal as [%s](%s)", portal.Name, portal.MXID.URI().MatrixToURL())
}

// chatInfoFromExistingRoom builds the chat info needed to create a room again from the member list
// of the current room. The name, topic and avatar are kept in the portal itself.
func (m *MetaClient) chatInfoFromExistingRoom(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	members, err := m.Main.Bridge.Matrix.GetMembers(ctx, portal.MXID)
	if err != nil {
		return nil, fmt.Errorf("failed to get members of current room: %w", err)
	}
	memberMap := make(bridgev2.ChatMemberMap, len(members)+1)
	self := m.makeEventSender(metaid.ParseUserLoginID(m.UserLogin.ID))
	memberMap[self.Sender] = bridgev2.ChatMember{EventSender: self, Membership: event.MembershipJoin}
	for userID, member := range members {
		if member.Membership != event.MembershipJoin {
			continue
		}
		ghostID, ok := m.Main.Bridge.Matrix.ParseGhostMXID(userID)
		if !ok {
			continue
		}
		sender := m.makeEventSender(metaid.ParseUserID(ghostID))
		memberMap[sender.Sender] = bridgev2.ChatMember{EventSender: sender, Membership: event.MembershipJoin}
	}
	roomType := portal.RoomType
	return &bridgev2.ChatInfo{
		Members: &bridgev2.ChatMemberList{
			IsFull:           true,
			TotalMemberCount: len(memberMap),
			MemberMap:        memberMap,
		},
		Type:        &roomType,
		CanBackfill: true,
	}, nil
}
