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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/groupme-lib"
	"github.com/beeper/groupme/pkg/groupmeext"
)

// GroupMe push handlers translate native events into bridgev2 remote events.

func (gc *GMClient) HandleError(err error) {
	gc.UserLogin.Log.Err(err).Msg("Error from GroupMe push subscription")
}

func (gc *GMClient) HandleTextMessage(msg groupme.Message) {
	if msg.ParentID != "" && msg.GroupID != "" {
		gc.setSubgroupParent(msg.GroupID, msg.ParentID)
	}
	gc.notePushedMessage(&msg)
	if gc.handleMessageUpdate(msg) {
		return
	}
	if evt, handled := gc.messageDeleteEvent(msg); handled {
		if evt != nil {
			gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
		}
		return
	}
	portalKey := gc.portalKeyForMessage(&msg)
	if msg.ID == "" || msg.UserID == "" || portalKey.ID == "" {
		evt := gc.UserLogin.Log.Warn().
			Bool("has_id", msg.ID != "").
			Bool("has_user_id", msg.UserID != "").
			Bool("has_portal", portalKey.ID != "").
			Str("sender_type", string(msg.SenderType)).
			Bool("system", msg.System)
		if msg.Event != nil {
			evt = evt.Str("event_type", msg.Event.Type)
			if len(msg.Event.Data) > 0 {
				evt = evt.Strs("event_data_shape", shape.JSON(msg.Event.Data, 3))
			}
		}
		evt.Msg("Ignoring malformed GroupMe push message")
		return
	}
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, gc.makeRemoteMessage(msg))
	gc.subscribeToChat(portalKey.ID)
	if msg.Event != nil && slices.Contains(chatInfoEventTypes, msg.Event.Type) {
		gc.resyncGroup(msg.GroupID)
	}
}

var chatInfoEventTypes = []string{"group.owner_changed", "group.type_change", "group.subgroup_type_change"}

func (gc *GMClient) makeRemoteMessage(msg groupme.Message) *simplevent.Message[*groupme.Message] {
	portalKey := gc.portalKeyForMessage(&msg)
	sender := gc.messageSender(&msg)

	return &simplevent.Message[*groupme.Message]{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessage,
			PortalKey:    portalKey,
			Sender:       sender,
			CreatePortal: true,
			Timestamp:    msg.CreatedAt.ToTime(),
		},
		ID:                 MakeMessageID(msg.ID),
		Data:               &msg,
		ConvertMessageFunc: gc.convertLiveMessage,
	}
}

func isSystemMessage(msg *groupme.Message) bool {
	return msg.UserID == "system" || msg.System
}

func parseGroupCallStarter(raw json.RawMessage) (groupme.ID, error) {
	var data struct {
		User struct {
			ID groupme.ID `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return "", err
	}
	if data.User.ID == "system" {
		return "", nil
	}
	return data.User.ID, nil
}

func groupCallStarter(msg *groupme.Message) groupme.ID {
	if msg.Event == nil || msg.Event.Type != "group.call.started" {
		return ""
	}
	id, err := parseGroupCallStarter(msg.Event.Data)
	if err != nil {
		return ""
	}
	return id
}

func (gc *GMClient) messageSender(msg *groupme.Message) bridgev2.EventSender {
	if caller := groupCallStarter(msg); caller != "" {
		return bridgev2.EventSender{IsFromMe: string(caller) == gc.Meta.GMID, Sender: MakeUserID(caller)}
	}
	if isSystemMessage(msg) {
		return bridgev2.EventSender{}
	}
	return bridgev2.EventSender{IsFromMe: string(msg.UserID) == gc.Meta.GMID, Sender: MakeUserID(msg.UserID)}
}

func (gc *GMClient) convertLiveMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *groupme.Message) (*bridgev2.ConvertedMessage, error) {
	if msg.SenderType == groupme.SenderTypeBot && msg.UserID != "" {
		if meta, ok := portal.Metadata.(*PortalMetadata); ok && !slices.Contains(meta.BotIDs, msg.UserID) {
			meta.BotIDs = append(meta.BotIDs, msg.UserID)
			if err := portal.Save(ctx); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to save GroupMe bot in portal metadata")
			}
		}
	}
	return gc.convertMessage(ctx, portal, intent, msg)
}

func (gc *GMClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *groupme.Message) (*bridgev2.ConvertedMessage, error) {
	// Message snapshots may fill a missing profile, never overwrite current
	// account-level data. Conversion runs inside the framework event path.
	if msg.Name != "" && string(msg.UserID) != gc.Meta.GMID && !isSystemMessage(msg) {
		ghost, err := gc.Main.br.GetGhostByID(ctx, MakeUserID(msg.UserID))
		if err != nil {
			return nil, err
		}
		info := &bridgev2.UserInfo{}
		if !ghostHasRealName(ghost) {
			info.Name = ptr.Ptr(msg.Name)
		}
		if msg.AvatarURL != "" && ghost.AvatarMXC == "" {
			info.Avatar = gc.avatarFor(ctx, msg.AvatarURL)
		}
		if info.Name != nil || info.Avatar != nil {
			ghost.UpdateInfo(ctx, info)
		}
	}
	return gc.convertGroupMeMessage(ctx, portal, intent, msg)
}

// convertGroupMeMessage builds the Matrix message parts for an incoming
// GroupMe message, including any attachments or poll event.
func (gc *GMClient) convertGroupMeMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *groupme.Message) (*bridgev2.ConvertedMessage, error) {
	return gc.convertGroupMeMessageParts(ctx, portal, intent, msg, true)
}

// convertGroupMeMessageParts is convertGroupMeMessage with control over
// sticker output. Matrix cannot edit stickers or turn a message into a
// sticker, so edits are converted with allowStickers=false.
func (gc *GMClient) convertGroupMeMessageParts(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *groupme.Message, allowStickers bool) (*bridgev2.ConvertedMessage, error) {
	cm := &bridgev2.ConvertedMessage{}
	defer func() {
		for _, part := range cm.Parts {
			meta, _ := part.DBMetadata.(*MessageMetadata)
			if meta == nil {
				meta = &MessageMetadata{}
				part.DBMetadata = meta
			}
			meta.NativeContent = nativeContent(msg)
			meta.Sticker = part.Type == event.EventSticker
			// Clients render bridge bot notices as system lines rather than as chat messages.
			if isSystemMessage(msg) && groupCallStarter(msg) == "" && part.Content.MsgType == event.MsgText {
				part.Content.MsgType = event.MsgNotice
			}
			if part.Content != nil {
				meta.MsgType = part.Content.MsgType
				meta.MediaHash = mediaHash(part.Content)
			}
		}
	}()
	log := zerolog.Ctx(ctx)
	for _, att := range msg.Attachments {
		if att != nil && att.Type == groupme.Reply && att.ReplyID != "" {
			cm.ReplyTo = &networkid.MessageOptionalPartID{MessageID: MakeMessageID(att.ReplyID)}
			break
		}
	}

	if msg.Event != nil && msg.Event.Type == "group.call.started" {
		if _, err := parseGroupCallStarter(msg.Event.Data); err != nil {
			log.Warn().Err(err).Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 3)).Msg("Failed to parse GroupMe call event data")
		}
	}

	// Poll events carry content in Event.Data; attachments only identify the
	// poll. Fall back to the native message text if conversion fails.
	if msg.Event != nil && strings.HasPrefix(msg.Event.Type, "poll.") {
		if part := gc.convertGroupMePollEvent(ctx, msg); part != nil {
			cm.Parts = append(cm.Parts, part)
			return cm, nil
		}
		log.Warn().Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 4)).Msg("Failed to convert GroupMe poll event, falling back to bare message text")
	}

	if allowStickers {
		if part, err := gc.emojiStickerPart(ctx, portal, intent, msg); err != nil {
			return nil, err
		} else if part != nil {
			cm.Parts = append(cm.Parts, part)
			return cm, nil
		}
	}

	stickerURL := strings.TrimSpace(msg.Text)
	isSticker := groupmeext.IsStickerURL(stickerURL)
	fileFailed := false
	for i, att := range append(slices.Clone(msg.Attachments), albumAttachments(log, msg)...) {
		if att == nil {
			continue
		}
		nativeType := att.Type
		switch att.Type {
		case "linked_image":
			att = &groupme.Attachment{Type: groupme.Image, URL: att.URL}
		case "postprocessing":
			if isSticker || groupmeext.IsGiphyImageURL(stickerURL) {
				att = &groupme.Attachment{Type: groupme.Image, URL: stickerURL}
			}
		}
		partID := networkid.PartID(fmt.Sprintf("attachment-%d", i))
		var content *event.MessageEventContent
		switch att.Type {
		case groupme.Image, groupme.Video, groupme.Audio, groupme.File:
			var conversation groupme.ID
			if att.Type == groupme.File {
				var err error
				conversation, err = gc.conversationID(portal.ID)
				if err != nil {
					log.Warn().Err(err).Msg("Failed to find GroupMe conversation of file attachment")
					fileFailed = true
					cm.Parts = append(cm.Parts, failedAttachment(partID))
					continue
				}
			}
			if gc.Main.useDirectMedia {
				var err error
				content, err = gc.directMediaContent(ctx, conversation, att)
				if err != nil {
					evt := log.Warn().Err(err).Str("attachment_type", string(att.Type)).Str("native_attachment_type", string(nativeType))
					if att.URL != "" {
						evt = evt.Str("url_shape", shape.URL(att.URL))
					}
					evt.Msg("Failed to convert GroupMe direct media attachment")
					if att.Type == groupme.File {
						fileFailed = true
					}
					cm.Parts = append(cm.Parts, failedAttachment(partID))
					continue
				}
				break
			}
			var data []byte
			var mime string
			var err error
			filename := string(att.Type)
			switch att.Type {
			case groupme.Image:
				data, mime, err = groupmeext.DownloadImage(ctx, att.URL)
			case groupme.Video, groupme.Audio:
				data, mime, err = groupmeext.DownloadVideo(ctx, att.URL, gc.Meta.Token)
			case groupme.File:
				data, filename, mime, err = groupmeext.DownloadFile(ctx, conversation, att.FileID, gc.Meta.Token)
			}
			if err != nil {
				evt := log.Warn().Err(err).Str("attachment_type", string(att.Type)).Str("native_attachment_type", string(nativeType))
				if att.URL != "" {
					evt = evt.Str("url_shape", shape.URL(att.URL))
				}
				evt.Msg("Failed to download GroupMe attachment")
				if att.Type == groupme.File {
					fileFailed = true
				}
				cm.Parts = append(cm.Parts, failedAttachment(partID))
				continue
			}
			if mime == "" {
				mime = http.DetectContentType(data)
			}
			mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, filename, mime)
			if err != nil {
				return nil, fmt.Errorf("upload GroupMe attachment: %w", err)
			}
			info := &event.FileInfo{MimeType: mime, Size: len(data)}
			if att.Type == groupme.Image {
				if urlInfo := imageInfoFromURL(att.URL); urlInfo != nil {
					info.Width, info.Height = urlInfo.Width, urlInfo.Height
				}
				if isSticker && info.Width == 0 {
					if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
						info.Width, info.Height = config.Width, config.Height
					}
				}
			}
			content = &event.MessageEventContent{
				MsgType: event.MessageType("m." + att.Type),
				Body:    filename,
				Info:    info,
			}
			if file != nil {
				content.File = file
			} else {
				content.URL = mxc
			}

		case groupme.Location:
			lat, latErr := strconv.ParseFloat(att.Latitude, 64)
			lng, lngErr := strconv.ParseFloat(att.Longitude, 64)
			if latErr != nil || lngErr != nil {
				log.Warn().Str("lat", att.Latitude).Str("lng", att.Longitude).
					Msg("Failed to parse GroupMe location attachment coordinates")
				continue
			}
			name := att.Name
			if name == "" {
				name = "Location"
			}
			content = &event.MessageEventContent{
				MsgType: event.MsgLocation,
				Body:    fmt.Sprintf("%s: %.5f,%.5f", name, lat, lng),
				GeoURI:  fmt.Sprintf("geo:%.5f,%.5f", lat, lng),
			}

		case groupme.Poll, groupme.Reply, groupme.Mentions, groupme.Emoji, "postprocessing":
			continue

		default:
			if evt := log.Debug(); evt.Enabled() {
				evt = evt.Str("attachment_type", string(att.Type))
				if att.URL != "" {
					evt = evt.Str("url_shape", shape.URL(att.URL))
				}
				if raw, err := json.Marshal(att); err == nil {
					evt = evt.Strs("attachment_shape", shape.JSON(raw, 3))
				}
				evt.Msg("Ignoring unsupported GroupMe attachment type")
			}
			continue
		}
		if att.Type == groupme.Audio {
			addVoiceNoteInfo(content, att)
		}
		partType := event.EventMessage
		if allowStickers && isSticker && att.Type == groupme.Image {
			partType, content.MsgType, content.Body = event.EventSticker, "", "sticker"
		}

		cm.Parts = append(cm.Parts, &bridgev2.ConvertedMessagePart{
			ID:      partID,
			Type:    partType,
			Content: content,
		})
	}

	if text := visibleText(log, msg, !fileFailed); len(text) > 0 || len(cm.Parts) == 0 {
		content := &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    text,
		}
		gc.applyTextAttachments(content, msg.Attachments)
		cm.Parts = append(cm.Parts, &bridgev2.ConvertedMessagePart{
			ID:      "",
			Type:    event.EventMessage,
			Content: content,
		})
	}

	cm.MergeCaption()
	// Replies resolve to the default part, so it must exist and stay on the
	// same part whether or not the message has text, including across edits.
	if i := slices.IndexFunc(cm.Parts, func(part *bridgev2.ConvertedMessagePart) bool { return part.ID == "" }); i > 0 {
		cm.Parts[i].ID = "text"
	}
	cm.Parts[0].ID = ""
	return cm, nil
}

const failedAttachmentNotice = "Could not download this GroupMe attachment. View it in GroupMe."

func failedAttachment(partID networkid.PartID) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{ID: partID, Type: event.EventMessage, Content: &event.MessageEventContent{
		MsgType: event.MsgNotice, Body: failedAttachmentNotice,
	}}
}

// Active group polls use the framework's interactive poll event. Reminders,
// final anonymous tallies, and unsupported definitions retain readable text.
func (gc *GMClient) convertGroupMePollEvent(ctx context.Context, msg *groupme.Message) *bridgev2.ConvertedMessagePart {
	log := zerolog.Ctx(ctx)

	var data groupme.PollEventData
	if err := json.Unmarshal(msg.Event.Data, &data); err != nil {
		log.Warn().Err(err).Str("event_type", msg.Event.Type).Strs("event_data_shape", shape.JSON(msg.Event.Data, 4)).Msg("Failed to parse GroupMe poll event data")
		return nil
	}

	var body string
	switch msg.Event.Type {
	case "poll.created":
		if data.Conversation.ID == "" || data.Poll.ID == "" || data.Conversation.ID != string(msg.GroupID) {
			return nil
		}
		poll, err := gc.Client.GetPoll(ctx, data.Conversation.ID, data.Poll.ID)
		if err != nil {
			// Best-effort: GroupMe's own notice text already mentions the
			// poll by name, so a failed detail fetch degrades to
			// "here's a poll, go look at it in the app" instead of losing
			// the message entirely.
			log.Warn().Err(err).Str("poll_id", data.Poll.ID).Msg("Failed to fetch GroupMe poll details, falling back to bare subject")
			body = fmt.Sprintf("📊 New poll: \"%s\"\nVote in the GroupMe app.", data.Poll.Subject)
			break
		}
		var b strings.Builder
		fmt.Fprintf(&b, "📊 New poll: \"%s\"\n", poll.Subject)
		for _, opt := range poll.Options {
			fmt.Fprintf(&b, "• %s\n", opt.Title)
		}
		visibility := poll.Visibility
		if visibility == "" {
			visibility = "anonymous"
		}
		fmt.Fprintf(&b, "\n%s voting", visibility)
		if poll.Expiration > 0 {
			fmt.Fprintf(&b, ". Closes %s.", poll.Expiration.ToTime().Local().Format("Jan 2, 3:04 PM"))
		} else {
			b.WriteString(".")
		}
		body = b.String()
		if part := interactivePollPart(poll, body); part != nil {
			gc.trackPoll(ctx, msg.GroupID, MakeMessageID(msg.ID), poll)
			return part
		}
		if poll.Type != "single" && poll.Type != "multi" {
			log.Warn().Str("poll_type", poll.Type).Str("poll_status", poll.Status).Str("poll_visibility", poll.Visibility).Msg("Unsupported GroupMe poll type, falling back to text")
		}

	case "poll.finished":
		var b strings.Builder
		fmt.Fprintf(&b, "📊 Poll ended: \"%s\"\n", data.Poll.Subject)
		for _, opt := range data.Options {
			plural := "s"
			if opt.Votes == 1 {
				plural = ""
			}
			fmt.Fprintf(&b, "• %s — %d vote%s\n", opt.Title, opt.Votes, plural)
		}
		body = strings.TrimRight(b.String(), "\n")

	case "poll.reminder":
		body = fmt.Sprintf("📊 Poll \"%s\" is about to close.", data.Poll.Subject)

	default:
		// Some other poll.* event type not seen live (GroupMe's poll
		// lifecycle has only ever been observed to emit these three) --
		// rather than guess at a format, let the caller fall back to
		// GroupMe's own message text.
		return nil
	}

	return &bridgev2.ConvertedMessagePart{
		ID:   "",
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    body,
		},
	}
}

// HandleLike receives a favorite event's complete reaction snapshot, bridged
// through the SDK's reaction resync. Individual like.create/like.delete changes
// use HandleReaction instead.
//
// GroupMe now supports full per-emoji reactions (confirmed live against
// the real API: msg.Reactions is a list of {emoji code, user_ids} pairs,
// e.g. a "\U0001F44D" (👍) entry with its own reactor list, separate from
// any "❤️" (❤️) entry on the same message).
// FavoritedBy (the older, single-undifferentiated-like field) is kept only
// as a fallback for payloads that might not carry the newer field (e.g.
// possibly some live-push payload shapes, unverified) so a like is never
// silently dropped -- but it can only ever be represented as a generic ❤,
// since it doesn't say which emoji was actually used.
func (gc *GMClient) HandleLike(msg groupme.Message) {
	if msg.ID == "" || gc.portalKeyForMessage(&msg).ID == "" {
		return
	}
	gc.logUnbridgedReactionTarget(&msg, "snapshot")
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, &simplevent.ReactionSync{
		EventMeta:     simplevent.EventMeta{Type: bridgev2.RemoteEventReactionSync, PortalKey: gc.portalKeyForMessage(&msg), Timestamp: time.Now()},
		TargetMessage: MakeMessageID(msg.ID), Reactions: gc.messageReactions(&msg),
	})
}

// Modern like.create/like.delete pushes carry an individual user's change.
// The empty EmojiID identifies their single reaction, allowing bridgev2 to
// replace its emoji or remove it without affecting anyone else's reaction.
func (gc *GMClient) HandleReaction(msg groupme.Message, userID groupme.ID, reaction *groupme.Reaction) {
	portalKey := gc.portalKeyForMessage(&msg)
	if msg.ID == "" || userID == "" || portalKey.ID == "" {
		return
	}
	gc.logUnbridgedReactionTarget(&msg, "single")
	evt := &simplevent.Reaction{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventReactionRemove,
			PortalKey: portalKey,
			Sender:    bridgev2.EventSender{IsFromMe: string(userID) == gc.Meta.GMID, Sender: MakeUserID(userID)},
			Timestamp: time.Now(),
		},
		TargetMessage: MakeMessageID(msg.ID),
	}
	if reaction != nil {
		evt.Type = bridgev2.RemoteEventReaction
		evt.Emoji = reaction.Code
	}
	gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
}

func (gc *GMClient) logUnbridgedReactionTarget(msg *groupme.Message, reactionType string) {
	ctx := gc.UserLogin.Log.WithContext(context.Background())
	existing, err := gc.Main.br.DB.Message.GetFirstPartByID(ctx, gc.UserLogin.ID, MakeMessageID(msg.ID))
	if err != nil || existing != nil {
		return
	}
	portalKey := gc.portalKeyForMessage(msg)
	attachmentTypes := make([]string, 0, len(msg.Attachments))
	for _, att := range msg.Attachments {
		if att != nil {
			attachmentTypes = append(attachmentTypes, string(att.Type))
		}
	}
	pushedCmp, anyPushed := gc.comparePushedLatest(portalKey, msg.ID)
	log := gc.UserLogin.Log.Warn().
		Str("reaction_type", reactionType).
		Str("portal_id", string(portalKey.ID)).
		Str("message_id", string(msg.ID)).
		Bool("newer_message_pushed", anyPushed && pushedCmp > 0).
		Bool("target_is_latest_push", anyPushed && pushedCmp == 0).
		Bool("has_sender", msg.UserID != "").
		Bool("has_text", msg.Text != "").
		Strs("attachment_types", attachmentTypes).
		Str("sender_type", string(msg.SenderType)).
		Bool("system", isSystemMessage(msg)).
		Bool("has_parent", msg.ParentID != "")
	if msg.Event != nil {
		log = log.Str("event_type", msg.Event.Type)
		if len(msg.Event.Data) > 0 {
			log = log.Strs("event_data_shape", shape.JSON(msg.Event.Data, 3))
		}
	}
	if msg.CreatedAt > 0 {
		log = log.Dur("message_age", time.Since(msg.CreatedAt.ToTime()))
	}
	log.Msg("GroupMe reaction targets a message that was never bridged")
}

func (gc *GMClient) messageReactions(msg *groupme.Message) *bridgev2.ReactionSyncData {
	users := make(map[networkid.UserID]*bridgev2.ReactionSyncUser)

	if msg.Reactions != nil {
		for _, r := range msg.Reactions {
			if r.Code == "" {
				continue
			}
			for _, userIDStr := range r.UserIDs {
				uid := MakeUserID(groupme.ID(userIDStr))
				u, ok := users[uid]
				if !ok {
					u = &bridgev2.ReactionSyncUser{HasAllReactions: true}
					users[uid] = u
				}
				u.Reactions = append(u.Reactions, &bridgev2.BackfillReaction{
					Sender: bridgev2.EventSender{
						IsFromMe: groupme.ID(userIDStr) == groupme.ID(gc.Meta.GMID),
						Sender:   uid,
					},
					Emoji: r.Code,
				})
			}
		}
	} else {
		for _, userIDStr := range msg.FavoritedBy {
			uid := MakeUserID(groupme.ID(userIDStr))
			users[uid] = &bridgev2.ReactionSyncUser{
				HasAllReactions: true,
				Reactions: []*bridgev2.BackfillReaction{{
					Sender: bridgev2.EventSender{
						IsFromMe: groupme.ID(userIDStr) == groupme.ID(gc.Meta.GMID),
						Sender:   uid,
					},
					Emoji: "❤",
				}},
			}
		}
	}

	return &bridgev2.ReactionSyncData{Users: users, HasAllUsers: true}
}

func (gc *GMClient) HandleJoin(id groupme.ID) {
	gc.resyncGroup(id)
	gc.subscribeToChat(MakeGroupPortalID(id))
}

func (gc *GMClient) HandleGroupName(group groupme.ID, newName string) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleGroupTopic(group groupme.ID, newTopic string) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleGroupAvatar(group groupme.ID, newAvatar string) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleLikeIcon(group groupme.ID, packID, packIndex int, typ string) {
	// Custom "like" icons aren't represented on the Matrix side yet.
}

func (gc *GMClient) HandleNewNickname(group, user groupme.ID, name string) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleNewAvatarInGroup(group, user groupme.ID, url string) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleMembers(group groupme.ID, members []groupme.Member, added bool) {
	gc.resyncGroup(group)
}

func (gc *GMClient) HandleMemberRole(group, user groupme.ID, role string) {
	gc.resyncGroup(group)
}

// resyncGroup queues a full chat-info resync for a GroupMe group. Several
// push events (name/topic/avatar/membership changes) don't carry enough
// information to apply an incremental update, so the legacy bridge always
// refetched the whole group; this preserves that behavior.
func (gc *GMClient) resyncGroup(id groupme.ID) {
	for _, chatID := range append([]groupme.ID{id}, gc.subgroupsOf(id)...) {
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, &simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: gc.portalKeyForGroup(chatID),
				Timestamp: time.Now(),
			},
			GetChatInfoFunc: gc.GetChatInfo,
		})
	}
}
