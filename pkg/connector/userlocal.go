// mautrix-groupme - A Matrix-GroupMe puppeting bridge.
// Copyright (C) 2026 The mautrix-groupme contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/groupme-lib"
)

var (
	_ bridgev2.MuteHandlingNetworkAPI = (*GMClient)(nil)
	_ bridgev2.TagHandlingNetworkAPI  = (*GMClient)(nil)
	_ groupme.HandlerPinnedChats      = (*GMClient)(nil)
)

func groupMutedUntil(ts groupme.Timestamp) *time.Time {
	switch ts {
	case 0:
		return &bridgev2.Unmuted
	case groupme.MutedForever:
		return &event.MutedForever
	default:
		return ptr.Ptr(ts.ToTime())
	}
}

func (gc *GMClient) HandleMute(ctx context.Context, msg *bridgev2.MatrixMute) error {
	kind, groupID := ParsePortalID(msg.Portal.ID)
	if kind != PortalTypeGroup || groupID == "" {
		return permanentFailure(event.MessageStatusUnsupported, "GroupMe doesn't support muting direct messages")
	}
	parentID := gc.subgroupParent(msg.Portal, groupID)
	var minutes *int
	if mutedUntil := msg.Content.GetMutedUntilTime(); mutedUntil != event.MutedForever {
		minutes = ptr.Ptr(int(math.Ceil(time.Until(mutedUntil).Minutes())))
	}
	var err error
	switch {
	case !msg.Content.IsMuted() && parentID != "":
		err = gc.Client.UnmuteSubgroup(ctx, parentID, groupID)
	case !msg.Content.IsMuted():
		err = gc.Client.UnmuteGroup(ctx, groupID)
	case parentID != "":
		err = gc.Client.MuteSubgroup(ctx, parentID, groupID, minutes)
	default:
		err = gc.Client.MuteGroup(ctx, groupID, minutes)
	}
	if err != nil {
		return gc.wrapGroupMeError(err, "failed to update GroupMe mute")
	}
	mutedUntil := bridgev2.Unmuted
	if msg.Content.IsMuted() {
		mutedUntil = time.UnixMilli(msg.Content.GetMutedUntilTime().UnixMilli())
	}
	gc.recordUserLocal(ctx, msg.Portal, func(up *database.UserPortal) { up.MutedUntil = mutedUntil })
	return nil
}

func (gc *GMClient) recordUserLocal(ctx context.Context, portal *bridgev2.Portal, update func(*database.UserPortal)) {
	up, err := gc.Main.br.DB.UserPortal.GetOrCreate(ctx, gc.UserLogin.UserLogin, portal.PortalKey)
	if err == nil {
		update(up)
		err = gc.Main.br.DB.UserPortal.Put(ctx, up)
	}
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save user portal mute and tag")
	}
}

func (gc *GMClient) pinnedTag(conversation groupme.ID) *event.RoomTag {
	gc.pinnedMu.Lock()
	defer gc.pinnedMu.Unlock()
	if gc.pinnedChats == nil {
		return nil
	} else if slices.Contains(gc.pinnedChats, conversation) {
		return ptr.Ptr(event.RoomTagFavourite)
	}
	return ptr.Ptr[event.RoomTag]("")
}

func (gc *GMClient) setPinnedChats(ids []groupme.ID) []groupme.ID {
	if ids == nil {
		ids = []groupme.ID{}
	}
	gc.pinnedMu.Lock()
	defer gc.pinnedMu.Unlock()
	prev := gc.pinnedChats
	gc.pinnedChats = ids
	return prev
}

func (gc *GMClient) syncPinnedChats(ctx context.Context) {
	ids, err := gc.Client.IndexPinnedConversations(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch GroupMe pinned chats")
		return
	}
	gc.setPinnedChats(ids)
}

func (gc *GMClient) HandleRoomTag(ctx context.Context, msg *bridgev2.MatrixRoomTag) error {
	_, pinned := msg.Content.Tags[event.RoomTagFavourite]
	if kind, groupID := ParsePortalID(msg.Portal.ID); kind == PortalTypeGroup && gc.subgroupParent(msg.Portal, groupID) != "" {
		if pinned {
			return permanentFailure(event.MessageStatusUnsupported, "GroupMe topics can't be pinned")
		}
		return nil
	}
	conversation, err := gc.conversationID(msg.Portal.ID)
	if err != nil {
		return err
	}
	gc.pinnedUpdateMu.Lock()
	defer gc.pinnedUpdateMu.Unlock()
	ids, err := gc.Client.IndexPinnedConversations(ctx)
	if err != nil {
		return gc.wrapGroupMeError(err, "failed to fetch GroupMe pinned chats")
	}
	if slices.Contains(ids, conversation) != pinned {
		if pinned {
			ids = append(ids, conversation)
		} else {
			ids = slices.DeleteFunc(ids, func(id groupme.ID) bool { return id == conversation })
		}
		if err = gc.Client.UpdatePinnedConversations(ctx, ids); err != nil {
			return gc.wrapGroupMeError(err, "failed to update GroupMe pinned chats")
		}
	}
	gc.setPinnedChats(ids)
	tag := event.RoomTag("")
	if pinned {
		tag = event.RoomTagFavourite
	}
	gc.recordUserLocal(ctx, msg.Portal, func(up *database.UserPortal) { up.Tag = &tag })
	return nil
}

func (gc *GMClient) HandlePinnedChats(ids []groupme.ID) {
	prev := gc.setPinnedChats(ids)
	queue := func(conversation groupme.ID, tag event.RoomTag) {
		key := gc.portalForConversation(conversation)
		if key.ID == "" {
			return
		}
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, &simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventChatInfoChange, PortalKey: key},
			ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{
				UserLocal: &bridgev2.UserLocalPortalInfo{Tag: &tag},
			}},
		})
	}
	for _, id := range ids {
		if !slices.Contains(prev, id) {
			queue(id, event.RoomTagFavourite)
		}
	}
	for _, id := range prev {
		if !slices.Contains(ids, id) {
			queue(id, "")
		}
	}
}
