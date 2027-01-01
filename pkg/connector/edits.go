package connector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/groupme-lib"
	"github.com/beeper/groupme/pkg/groupmeext"
)

var _ bridgev2.EditHandlingNetworkAPI = (*GMClient)(nil)

func nativeContent(msg *groupme.Message) *groupmeext.MessageContent {
	attachments := msg.Attachments
	if attachments == nil {
		attachments = []*groupme.Attachment{}
	}
	return &groupmeext.MessageContent{Text: msg.Text, Attachments: attachments}
}

func (gc *GMClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	target := msg.EditTarget
	if target.Room != msg.Portal.PortalKey || string(target.SenderID) != gc.Meta.GMID || isPollVoteID(target.ID) {
		return permanentFailure(event.MessageStatusNoPermission, "only your own messages in this GroupMe conversation can be edited")
	}
	if time.Since(target.Timestamp) > 15*time.Minute {
		return bridgev2.ErrEditTargetTooOld
	}
	kind, chatID := ParsePortalID(msg.Portal.ID)
	if chatID == "" || (kind != PortalTypeGroup && kind != PortalTypeDM) {
		return fmt.Errorf("invalid GroupMe portal")
	}
	meta, _ := target.Metadata.(*MessageMetadata)
	if meta == nil {
		meta = &MessageMetadata{}
	}
	if meta.PollID != "" {
		return permanentFailure(event.MessageStatusUnsupported, "GroupMe polls cannot be edited as messages")
	}
	original := meta.NativeContent
	if original == nil {
		// Older mappings predate attachment preservation. Read the native message
		// before editing rather than dropping its reply or media attachments.
		var before groupme.ID
		for original == nil {
			page, err := gc.fetchMessagePage(ctx, msg.Portal.ID, before, "", 100)
			if err != nil {
				return gc.wrapGroupMeError(err, "failed to load the original message").WithIsCertain(true)
			}
			if len(page) == 0 {
				break
			}
			for _, native := range page {
				if MakeMessageID(native.ID) == target.ID {
					original = nativeContent(native)
					break
				}
			}
			before = page[len(page)-1].ID
			if compareMessageIDs(before, ParseMessageID(target.ID)) <= 0 {
				break
			}
		}
		if original == nil {
			return permanentFailure(event.MessageStatusGenericError, "could not find the original GroupMe message to edit")
		}
	}
	text := msg.Content.Body
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		if meta.Sticker || isMediaMsgType(meta.MsgType) {
			return permanentFailure(event.MessageStatusUnsupported, "GroupMe supports editing captions, not replacing media")
		}
	case event.MsgImage, event.MsgVideo, event.MsgFile:
		if meta.MsgType != msg.Content.MsgType || meta.MediaHash == "" || meta.MediaHash != mediaHash(msg.Content) {
			return permanentFailure(event.MessageStatusUnsupported, "GroupMe supports editing captions, not replacing media")
		}
		text = msg.Content.GetCaption()
	default:
		return bridgev2.ErrUnsupportedMessageType
	}
	fmtCtx := format.NewContext(ctx)
	if msg.Content.Format == event.FormatHTML && msg.Content.FormattedBody != "" {
		text = gc.htmlParser().Parse(msg.Content.FormattedBody, fmtCtx)
	}
	if msg.Content.MsgType == event.MsgEmote {
		text = "/me " + text
	}
	text, mentions := takeMentions(strings.TrimSpace(text), fmtCtx)
	if utf8.RuneCountInString(text) > 1000 {
		return permanentFailure(event.MessageStatusUnsupported, "GroupMe messages are limited to 1000 characters")
	}
	if text == "" {
		return permanentFailure(event.MessageStatusUnsupported, "GroupMe edits require non-empty text")
	}
	content := groupmeext.MessageContent{Text: text, Attachments: []*groupme.Attachment{}}
	for _, attachment := range original.Attachments {
		// Text-relative mention and custom emoji offsets no longer describe the
		// edited plaintext; v4 PUT rejects media attachments (40002) and keeps them server-side.
		if attachment != nil && string(attachment.Type) != "mentions" && string(attachment.Type) != "emoji" &&
			attachment.Type != groupme.Image && attachment.Type != groupme.Video && attachment.Type != groupme.Audio && attachment.Type != groupme.File && attachment.Type != "linked_image" {
			content.Attachments = append(content.Attachments, attachment)
		}
	}
	if mentions != nil {
		content.Attachments = append(content.Attachments, mentions)
	}
	updated, err := groupmeext.EditMessage(ctx, gc.activityHTTP, gc.Meta.Token, kind == PortalTypeDM, chatID, ParseMessageID(target.ID), content)
	if err != nil {
		return gc.wrapGroupMeError(err, "failed to edit message")
	}
	if updated.UserID != groupme.ID(gc.Meta.GMID) || gc.portalKeyForMessage(&updated.Message) != msg.Portal.PortalKey {
		return gc.wrapGroupMeError(errors.New("GroupMe edit response belongs to another sender or conversation"), "unexpected response from GroupMe")
	}
	meta.NativeContent = nativeContent(&updated.Message)
	meta.EditedAt = updated.UpdatedAt
	target.Metadata = meta
	return nil
}

func (gc *GMClient) handleMessageUpdate(msg groupme.Message) bool {
	evt, handled := gc.messageUpdateEvent(msg)
	if evt != nil {
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
	}
	return handled
}

func (gc *GMClient) messageUpdateEvent(msg groupme.Message) (*simplevent.Message[*groupmeext.MessageUpdate], bool) {
	if msg.Event == nil || msg.Event.Type != "message.update" {
		return nil, false
	}
	var update groupmeext.MessageUpdate
	key := gc.portalKeyForMessage(&msg)
	if err := json.Unmarshal(msg.Event.Data, &update); err != nil || update.MessageID == "" || update.SenderID == "" || update.UpdatedAt <= 0 || key.ID == "" {
		gc.UserLogin.Log.Warn().
			Bool("decode_error", err != nil).
			Strs("event_data_shape", shape.JSON(msg.Event.Data, 4)).
			Bool("has_message_id", update.MessageID != "").
			Bool("has_sender_id", update.SenderID != "").
			Bool("has_updated_at", update.UpdatedAt > 0).
			Bool("has_portal", key.ID != "").
			Msg("Ignoring malformed GroupMe message update")
		return nil, true
	}
	update.RevisionID = msg.ID
	return &simplevent.Message[*groupmeext.MessageUpdate]{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventEdit, PortalKey: key,
			Sender:    bridgev2.EventSender{Sender: MakeUserID(update.SenderID), IsFromMe: string(update.SenderID) == gc.Meta.GMID},
			Timestamp: update.UpdatedAt.ToTime()},
		ID: MakeMessageID(msg.ID), TargetMessage: MakeMessageID(update.MessageID), Data: &update,
		ConvertEditFunc: gc.convertEdit,
	}, true
}

func (gc *GMClient) recentEditEvents(messages []*groupme.Message) []*simplevent.Message[*groupmeext.MessageUpdate] {
	var events []*simplevent.Message[*groupmeext.MessageUpdate]
	seen := make(map[networkid.MessageID]bool)
	// History pages are newest first. Replaying intermediate revisions would
	// briefly revert messages whose backfilled content is already current.
	for _, msg := range messages {
		evt, _ := gc.messageUpdateEvent(*msg)
		if evt != nil && !seen[evt.TargetMessage] {
			seen[evt.TargetMessage] = true
			events = append(events, evt)
		}
	}
	return events
}

func (gc *GMClient) convertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, update *groupmeext.MessageUpdate) (*bridgev2.ConvertedEdit, error) {
	result := &bridgev2.ConvertedEdit{}
	if len(existing) == 0 {
		return result, nil
	}
	if meta, ok := existing[0].Metadata.(*MessageMetadata); ok && meta != nil {
		if (meta.EditRevisionID != "" && update.RevisionID != "" && compareMessageIDs(meta.EditRevisionID, update.RevisionID) >= 0) || meta.EditedAt > update.UpdatedAt {
			return result, nil
		}
		if !slices.ContainsFunc(existing, func(part *database.Message) bool {
			partMeta, _ := part.Metadata.(*MessageMetadata)
			return partMeta == nil || partMeta.NativeContent == nil || !reflect.DeepEqual(partMeta.NativeContent, &update.Message)
		}) {
			// A successful outbound edit echoes through push. Persist its native
			// revision using the framework, without sending another Matrix edit.
			for _, part := range existing {
				partMeta, _ := part.Metadata.(*MessageMetadata)
				if partMeta == nil {
					partMeta = &MessageMetadata{}
					part.Metadata = partMeta
				}
				partMeta.NativeContent = &update.Message
				partMeta.EditedAt = update.UpdatedAt
				partMeta.EditRevisionID = update.RevisionID
				result.ModifiedParts = append(result.ModifiedParts, &bridgev2.ConvertedEditPart{
					Part: part, DontBridge: true, Type: event.EventMessage,
					Content: &event.MessageEventContent{MsgType: event.MsgText, Body: update.Message.Text},
				})
			}
			return result, nil
		}
	}
	msg := &groupme.Message{ID: update.MessageID, UserID: update.SenderID, Text: update.Message.Text, Attachments: update.Message.Attachments}
	if kind, chatID := ParsePortalID(portal.ID); kind == PortalTypeGroup {
		msg.GroupID = chatID
	}
	converted, err := gc.convertGroupMeMessageParts(ctx, portal, intent, msg, false)
	if err != nil {
		return nil, err
	}
	for _, part := range converted.Parts {
		meta := part.DBMetadata.(*MessageMetadata)
		meta.EditedAt = update.UpdatedAt
		meta.EditRevisionID = update.RevisionID
	}
	// Synchronous outbound sends have a single default part ID, whereas the
	// receive converter names media parts. Preserve that original mapping.
	if len(existing) == 1 && len(converted.Parts) == 1 {
		if shouldKeepMediaOnFailedEdit(portal, existing[0], converted.Parts[0]) {
			return result, nil
		}
		if canEditPartInPlace(portal, existing[0], converted.Parts[0]) {
			result.ModifiedParts = []*bridgev2.ConvertedEditPart{converted.Parts[0].ToEditPart(existing[0])}
			return result, nil
		}
	}
	byPart := make(map[networkid.PartID]*database.Message, len(existing))
	for _, part := range existing {
		byPart[part.PartID] = part
	}
	if byPart["text"] == nil {
		// Parts stored before the first part became the default part still use
		// the first attachment's own ID, which the converted message lacks.
		for partID, part := range byPart {
			if strings.HasPrefix(string(partID), "attachment-") && !slices.ContainsFunc(converted.Parts, func(converted *bridgev2.ConvertedMessagePart) bool {
				return converted.ID == partID
			}) {
				byPart["text"], byPart[""] = byPart[""], part
				delete(byPart, partID)
				break
			}
		}
	}
	for _, part := range converted.Parts {
		part.DBMetadata.(*MessageMetadata).EditedAt = update.UpdatedAt
		if old := byPart[part.ID]; old != nil {
			if shouldKeepMediaOnFailedEdit(portal, old, part) {
				delete(byPart, part.ID)
				continue
			}
			if canEditPartInPlace(portal, old, part) {
				result.ModifiedParts = append(result.ModifiedParts, part.ToEditPart(old))
				delete(byPart, part.ID)
				continue
			}
		}
		if result.AddedParts == nil {
			result.AddedParts = &bridgev2.ConvertedMessage{ReplyTo: converted.ReplyTo}
		}
		result.AddedParts.Parts = append(result.AddedParts.Parts, part)
	}
	unmatched := slices.Collect(maps.Values(byPart))
	for _, old := range existing {
		if slices.Contains(unmatched, old) {
			result.DeletedParts = append(result.DeletedParts, old)
		}
	}
	return result, nil
}

func isMediaMsgType(msgType event.MessageType) bool {
	return msgType == event.MsgFile || msgType == event.MsgImage || msgType == event.MsgVideo || msgType == event.MsgAudio
}

func mediaHash(content *event.MessageEventContent) string {
	if content == nil || !isMediaMsgType(content.MsgType) || (content.URL == "" && content.File == nil) {
		return ""
	}
	encoded, err := json.Marshal(struct {
		URL  id.ContentURIString      `json:"url,omitempty"`
		File *event.EncryptedFileInfo `json:"file,omitempty"`
	}{
		URL:  content.URL,
		File: content.File,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func isExistingMediaPart(portal *bridgev2.Portal, old *database.Message) bool {
	meta, _ := old.Metadata.(*MessageMetadata)
	if meta == nil {
		return false
	}
	if meta.MsgType != "" {
		return isMediaMsgType(meta.MsgType)
	}
	if meta.NativeContent == nil {
		return false
	}
	kind, _ := ParsePortalID(portal.ID)
	return slices.ContainsFunc(meta.NativeContent.Attachments, func(att *groupme.Attachment) bool {
		if att == nil {
			return false
		}
		return att.Type == groupme.Image || att.Type == groupme.Video || att.Type == groupme.Audio || (att.Type == groupme.File && kind == PortalTypeGroup)
	})
}

func shouldKeepMediaOnFailedEdit(portal *bridgev2.Portal, old *database.Message, part *bridgev2.ConvertedMessagePart) bool {
	if part.Content == nil || part.Content.MsgType != event.MsgNotice || !strings.HasPrefix(part.Content.Body, failedAttachmentNotice) {
		return false
	}
	return isExistingMediaPart(portal, old)
}

func canEditPartInPlace(portal *bridgev2.Portal, old *database.Message, part *bridgev2.ConvertedMessagePart) bool {
	if isStickerMessage(old) {
		return false
	}
	if part.Content == nil {
		return true
	}
	meta, _ := old.Metadata.(*MessageMetadata)
	if meta != nil && meta.MsgType != "" && meta.MsgType != part.Content.MsgType {
		return false
	}
	if (meta == nil || meta.MsgType == "") && part.Content.MsgType == event.MsgFile {
		if kind, _ := ParsePortalID(portal.ID); kind == PortalTypeDM {
			return false
		}
	}
	return true
}

// isStickerMessage reports whether the stored message was bridged as an
// m.sticker event, which can't be replaced by an m.room.message edit.
func isStickerMessage(msg *database.Message) bool {
	meta, _ := msg.Metadata.(*MessageMetadata)
	return meta != nil && meta.Sticker
}
