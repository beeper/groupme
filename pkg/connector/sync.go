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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"github.com/beeper/groupme-lib"

	"github.com/beeper/groupme/pkg/groupmeext"
)

const (
	missedMessageCheckInterval     = 5 * time.Minute
	silentChannelReconnectCooldown = time.Hour
	reactionRefreshPaceMin         = time.Second
	reactionRefreshPaceMax         = time.Minute
	reactionRefreshMaxRetries      = 3
	initialGroupResyncBurst        = 70
)

type nativeChat struct {
	portalKey    networkid.PortalKey
	kind         string
	latestID     groupme.ID
	latestAt     groupme.Timestamp
	latestSender groupme.ID
	dmPartner    *groupme.User
}

type chatList struct {
	chats                 []nativeChat
	groupsComplete        bool
	dmsComplete           bool
	failedSubgroupParents map[groupme.ID]struct{}
}

type catchUpResult struct {
	listed            chatList
	checkpoints       []groupmeext.ReadCheckpoint
	checkpointsLoaded bool
	existingPortals   map[networkid.PortalKey]struct{}
	hasExisting       bool
	existingChats     []nativeChat
	deferredNewGroups []nativeChat
}

func (gc *GMClient) listChats(ctx context.Context) (chatList, error) {
	listed := chatList{
		groupsComplete: true,
		dmsComplete:    true,
	}

	groups, err := gc.Client.IndexAllGroups(ctx)
	if err != nil {
		if isAuthError(err) || isTransientConnectError(err) {
			return chatList{}, fmt.Errorf("failed to list GroupMe groups: %w", err)
		}
		listed.groupsComplete = false
		zerolog.Ctx(ctx).Err(err).Msg("Failed to list GroupMe groups")
	}
	for _, group := range groups {
		if group == nil || len(group.ID) == 0 {
			continue
		}
		listed.chats = append(listed.chats, nativeChat{
			portalKey: gc.portalKeyForGroup(group.ID),
			kind:      "group",
			latestID:  group.Messages.LastMessageID,
			latestAt:  group.Messages.LastMessageCreatedAt,
		})
		if group.ChildrenCount > 0 {
			subgroups, ok := gc.listSubgroups(ctx, group.ID)
			if !ok {
				if listed.failedSubgroupParents == nil {
					listed.failedSubgroupParents = make(map[groupme.ID]struct{})
				}
				listed.failedSubgroupParents[group.ID] = struct{}{}
			}
			listed.chats = append(listed.chats, subgroups...)
		}
	}

	dms, err := gc.Client.IndexAllChats(ctx)
	if err != nil {
		if isAuthError(err) || isTransientConnectError(err) {
			return chatList{}, fmt.Errorf("failed to list GroupMe DM chats: %w", err)
		}
		listed.dmsComplete = false
		zerolog.Ctx(ctx).Err(err).Msg("Failed to list GroupMe DM chats")
	}
	for _, dm := range dms {
		if dm == nil || len(dm.OtherUser.ID) == 0 {
			continue
		}
		chat := nativeChat{portalKey: gc.portalKeyForDM(dm.OtherUser.ID), kind: "dm", dmPartner: &dm.OtherUser}
		if dm.LastMessage != nil {
			chat.latestID, chat.latestAt, chat.latestSender = dm.LastMessage.ID, dm.LastMessage.CreatedAt, dm.LastMessage.SenderID
		}
		listed.chats = append(listed.chats, chat)
	}
	return listed, nil
}

func (gc *GMClient) existingBridgedPortals(ctx context.Context) (map[networkid.PortalKey]struct{}, bool) {
	if gc.Main == nil || gc.Main.br == nil || gc.Main.br.DB == nil {
		return nil, false
	}
	portals, err := gc.Main.br.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to list existing GroupMe portals")
		return nil, false
	}
	existing := make(map[networkid.PortalKey]struct{}, len(portals))
	for _, portal := range portals {
		if portal != nil && portal.Receiver == gc.UserLogin.ID {
			existing[portal.PortalKey] = struct{}{}
		}
	}
	return existing, true
}

// catchUp runs on user-channel subscription, including reconnects, while that
// channel's live pushes are held. It only queues work so they are not held for
// long. DM info reuses the listing rather than paging it again for every DM,
// and block state is applied once by syncBlockedUsers rather than per DM.
func (gc *GMClient) catchUp(ctx context.Context) (catchUpResult, error) {
	ctx = gc.UserLogin.Log.With().Str("action", "catch up").Logger().WithContext(ctx)
	var result catchUpResult
	checkpointsLoaded := make(chan struct{})
	go func() {
		defer close(checkpointsLoaded)
		result.checkpoints, result.checkpointsLoaded = gc.loadReadCheckpoints(ctx)
	}()
	err := gc.retryConnect(ctx, func() (err error) {
		result.listed, err = gc.listChats(ctx)
		return err
	})
	<-checkpointsLoaded
	if err != nil {
		return catchUpResult{}, err
	}
	gc.syncBlockedUsers(ctx)
	gc.syncPinnedChats(ctx)
	existing, hasExisting := gc.existingBridgedPortals(ctx)
	result.existingPortals = existing
	result.hasExisting = hasExisting
	zerolog.Ctx(ctx).Info().Int("chat_count", len(result.listed.chats)).Msg("Syncing GroupMe chats")
	newGroupsQueued := 0
	for _, chat := range result.listed.chats {
		if ctx.Err() != nil {
			return catchUpResult{}, ctx.Err()
		}
		gc.subscribeToChat(chat.portalKey.ID)
		_, exists := existing[chat.portalKey]
		if !hasExisting || exists {
			result.existingChats = append(result.existingChats, chat)
		}
		if hasExisting && !exists && chat.kind != "dm" {
			if newGroupsQueued >= initialGroupResyncBurst {
				result.deferredNewGroups = append(result.deferredNewGroups, chat)
				continue
			}
			newGroupsQueued++
		}
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, gc.chatResync(chat, func(ctx context.Context, latest *database.Message) (bool, error) {
			return gc.chatNeedsBackfill(ctx, chat, latest)
		}))
	}
	return result, nil
}

func (gc *GMClient) syncDeferredNewGroups(ctx context.Context, chats []nativeChat) {
	for _, chat := range chats {
		pace := max(gc.currentHistoryPace(PortalTypeGroup), historyPaceMin)
		timer := time.NewTimer(pace)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, gc.chatResync(chat, func(ctx context.Context, latest *database.Message) (bool, error) {
			return gc.chatNeedsBackfill(ctx, chat, latest)
		}))
	}
}

func (gc *GMClient) chatResync(chat nativeChat, checkNeedsBackfill func(context.Context, *database.Message) (bool, error)) *simplevent.ChatResync {
	getChatInfo := gc.GetChatInfo
	if chat.dmPartner != nil {
		getChatInfo = func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			return gc.dmChatInfo(ctx, chat.dmPartner.ID, chat.dmPartner, nil), nil
		}
	}
	return &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    chat.portalKey,
			CreatePortal: true,
			Timestamp:    time.Now(),
		},
		GetChatInfoFunc:        getChatInfo,
		CheckNeedsBackfillFunc: checkNeedsBackfill,
	}
}

func (gc *GMClient) chatNeedsBackfill(ctx context.Context, chat nativeChat, latest *database.Message) (bool, error) {
	latest, err := gc.nearestNativeMessage(ctx, chat.portalKey, latest, false)
	if err != nil {
		return false, err
	}
	return chat.latestID != "" && (latest == nil || compareMessageIDs(chat.latestID, ParseMessageID(latest.ID)) > 0), nil
}

// GroupMe can keep the user channel subscribed and echoing our pings while
// never publishing message pushes to it, which leaves catch-up on the next
// reconnect as the only delivery. While connected, compare each chat's newest
// native message with the bridged one and resync a chat once per newer ID.
func (gc *GMClient) checkMissedMessages(ctx context.Context, caughtUp []nativeChat) {
	ctx = gc.UserLogin.Log.With().Str("action", "check missed messages").Logger().WithContext(ctx)
	ticker := time.NewTicker(missedMessageCheckInterval)
	defer ticker.Stop()
	resynced := make(map[networkid.PortalKey]groupme.ID, len(caughtUp))
	for _, chat := range caughtUp {
		resynced[chat.portalKey] = chat.latestID
	}
	var missedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		listed, err := gc.listChats(ctx)
		if ctx.Err() != nil {
			return
		} else if err != nil {
			if isAuthError(err) {
				gc.rejectToken(err)
				return
			}
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to list GroupMe chats to check for missed messages")
			continue
		}
		missed := false
		for _, chat := range listed.chats {
			if ctx.Err() != nil {
				return
			}
			if chat.latestID == "" || resynced[chat.portalKey] == chat.latestID || gc.pushedAtOrAfter(chat.portalKey, chat.latestID) {
				continue
			}
			latest, err := gc.Main.br.DB.Message.GetLastPartAtOrBeforeTime(ctx, chat.portalKey, time.Now().Add(10*time.Second))
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get last bridged GroupMe message")
				continue
			}
			if needed, err := gc.chatNeedsBackfill(ctx, chat, latest); err != nil || !needed {
				continue
			}
			resynced[chat.portalKey] = chat.latestID
			status := gc.userChannelStatus()
			missed = missed || chat.latestAt.ToTime().After(status.Subscribed)
			gc.Main.br.QueueRemoteEvent(gc.UserLogin, gc.chatResync(chat, func(ctx context.Context, latest *database.Message) (bool, error) {
				needed, err := gc.chatNeedsBackfill(ctx, chat, latest)
				if needed {
					evt := zerolog.Ctx(ctx).Warn().
						Bool("user_channel_ready", status.Ready).
						Int("user_channel_held", status.Held).
						Time("user_channel_last_push", status.LastPush).
						Time("user_channel_subscribed_at", status.Subscribed).
						Any("user_channel_push_counts", status.PushCounts).
						Time("user_channel_last_echo", status.LastEcho).
						Bool("subscribe_sent_timestamp", status.SendsTimestamp).
						Str("chat_kind", chat.kind)
					if chat.latestAt != 0 {
						evt = evt.Dur("missed_message_age", time.Since(chat.latestAt.ToTime()))
					}
					if chat.latestSender != "" {
						evt = evt.Bool("missed_message_from_me", string(chat.latestSender) == gc.Meta.GMID)
					}
					evt.Msg("Newest GroupMe message did not arrive over push, backfilling")
				}
				return needed, err
			}))
		}
		if !missed {
			continue
		}
		status := gc.userChannelStatus()
		silentSince := status.Subscribed
		if !status.LastPush.Before(silentSince) {
			silentSince = missedAt
		}
		if silentSince.IsZero() || !status.Ready || status.Held > 0 || !status.LastPush.Before(silentSince) || !gc.allowSilentChannelReconnect() {
			missedAt = time.Now()
			continue
		}
		zerolog.Ctx(ctx).Warn().
			Time("user_channel_last_push", status.LastPush).
			Time("user_channel_silent_since", silentSince).
			Any("user_channel_push_counts", status.PushCounts).
			Time("user_channel_last_echo", status.LastEcho).
			Bool("subscribe_sent_timestamp", status.SendsTimestamp).
			Msg("GroupMe user channel pushed no messages while messages were missed, reconnecting")
		gc.reconnectPush(fmt.Errorf("user channel pushed no messages since %s", silentSince.UTC().Format(time.RFC3339)))
		return
	}
}

func (gc *GMClient) allowSilentChannelReconnect() bool {
	gc.pushMu.Lock()
	defer gc.pushMu.Unlock()
	if time.Since(gc.silentChannelReconnectAt) < silentChannelReconnectCooldown {
		return false
	}
	gc.silentChannelReconnectAt = time.Now()
	return true
}

func (gc *GMClient) reconnectPush(reason error) {
	gc.pushMu.Lock()
	transport := gc.pushTransport
	gc.pushMu.Unlock()
	if transport != nil {
		transport.SetSubscribeTimestamp(false)
		transport.Reconnect(reason)
	}
}

func (gc *GMClient) userChannelStatus() groupmeext.ChannelStatus {
	gc.pushMu.Lock()
	transport := gc.pushTransport
	gc.pushMu.Unlock()
	if transport == nil {
		return groupmeext.ChannelStatus{}
	}
	return transport.ChannelStatus(groupme.UserChannel(groupme.ID(gc.Meta.GMID)))
}

func (gc *GMClient) notePushedMessage(msg *groupme.Message) {
	key := gc.portalKeyForMessage(msg)
	if msg.ID == "" || key.ID == "" {
		return
	}
	gc.pushedMu.Lock()
	defer gc.pushedMu.Unlock()
	if gc.pushedLatest == nil {
		gc.pushedLatest = make(map[networkid.PortalKey]groupme.ID)
	}
	if prev, ok := gc.pushedLatest[key]; !ok || compareMessageIDs(msg.ID, prev) > 0 {
		gc.pushedLatest[key] = msg.ID
	}
}

func (gc *GMClient) comparePushedLatest(key networkid.PortalKey, id groupme.ID) (int, bool) {
	gc.pushedMu.Lock()
	defer gc.pushedMu.Unlock()
	pushed, ok := gc.pushedLatest[key]
	if !ok {
		return 0, false
	}
	return compareMessageIDs(pushed, id), true
}

func (gc *GMClient) pushedAtOrAfter(key networkid.PortalKey, id groupme.ID) bool {
	gc.pushedMu.Lock()
	defer gc.pushedMu.Unlock()
	pushed, ok := gc.pushedLatest[key]
	return ok && compareMessageIDs(pushed, id) >= 0
}

// Appservices never receive chat-view notifications. Keep the native group and
// DM channels subscribed for all discovered chats instead of depending on UI
// focus. WSFayeClient retains these subscriptions across reconnects.
func (gc *GMClient) subscribeToChat(portalID networkid.PortalID) {
	gc.pushMu.Lock()
	defer gc.pushMu.Unlock()
	if gc.push == nil {
		return
	}
	var err error
	kind, chatID := ParsePortalID(portalID)
	switch kind {
	case PortalTypeGroup:
		err = gc.push.SubscribeToGroup(chatID, gc.Meta.Token)
	case PortalTypeDM:
		err = gc.push.SubscribeToDM(DMConversationID(groupme.ID(gc.Meta.GMID), chatID), gc.Meta.Token)
	}
	if err != nil {
		gc.UserLogin.Log.Err(err).Str("portal_id", string(portalID)).Msg("Failed to subscribe to GroupMe chat channel")
	}
}

// The native stream does not replay missed reactions, and an unchanged newest
// message ID says nothing about reaction changes. Refresh one recent page per
// chat as Web does on connection recovery, independently of message backfill.
func (gc *GMClient) refreshRecentReactions(ctx context.Context, chats []nativeChat) {
	ctx = gc.UserLogin.Log.With().Str("action", "refresh reactions").Logger().WithContext(ctx)
	var dmPace time.Duration
	var retries int
	for i := 0; i < len(chats); {
		chat := chats[i]
		portalID := chat.portalKey.ID
		kind, _ := ParsePortalID(portalID)
		if kind != PortalTypeGroup && dmPace > 0 {
			timer := time.NewTimer(dmPace)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		// Groups support 100 messages; DMs return their native page of 20.
		messages, err := gc.fetchMessagePagePaced(ctx, portalID, "", "", 100)
		if groupMeHTTPStatus(err) == http.StatusTooManyRequests {
			pace := gc.currentHistoryPace(kind)
			if kind != PortalTypeGroup {
				dmPace = min(max(dmPace*2, reactionRefreshPaceMin), reactionRefreshPaceMax)
				pace = dmPace
			}
			if retries < reactionRefreshMaxRetries {
				retries++
				zerolog.Ctx(ctx).Warn().
					Int("checked", i).
					Int("remaining", len(chats)-i).
					Dur("pace", pace).
					Msg("GroupMe rate limited the recent reaction refresh, slowing down")
				continue
			}
		} else if kind != PortalTypeGroup && dmPace > 0 {
			dmPace = max(dmPace/2, reactionRefreshPaceMin)
		}
		i++
		retries = 0
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, bridgev2.ErrNotLoggedIn) {
				return
			}
			zerolog.Ctx(ctx).Err(err).Str("portal_id", string(portalID)).Msg("Failed to refresh recent GroupMe reactions")
			continue
		}
		for _, evt := range gc.recentEditEvents(messages) {
			gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
		}
		for _, msg := range slices.Backward(messages) {
			if evt, _ := gc.messageDeleteEvent(*msg); evt != nil {
				gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
			}
			if isHiddenRecord(msg) {
				continue
			}
			if gc.needsReactionRefresh(ctx, chat.portalKey.Receiver, msg) {
				gc.HandleLike(*msg)
			}
		}
		zerolog.Ctx(ctx).Debug().Str("portal_id", string(portalID)).Int("message_count", len(messages)).Msg("Refreshed recent GroupMe reactions")
	}
}

func (gc *GMClient) needsReactionRefresh(ctx context.Context, receiver networkid.UserLoginID, msg *groupme.Message) bool {
	msgID := MakeMessageID(msg.ID)
	if len(gc.messageReactions(msg).Users) == 0 {
		existing, err := gc.Main.br.DB.Reaction.GetAllToMessage(ctx, receiver, msgID)
		return err != nil || len(existing) > 0
	}
	target, err := gc.Main.br.DB.Message.GetFirstPartByID(ctx, receiver, msgID)
	return err != nil || target != nil
}
