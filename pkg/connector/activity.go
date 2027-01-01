package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"github.com/beeper/groupme-lib"
	"github.com/beeper/groupme/pkg/groupmeext"
)

var (
	_ bridgev2.TypingHandlingNetworkAPI      = (*GMClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*GMClient)(nil)
)

func (gc *GMClient) conversationID(portalID networkid.PortalID) (groupme.ID, error) {
	kind, chatID := ParsePortalID(portalID)
	if chatID == "" {
		return "", fmt.Errorf("invalid GroupMe conversation")
	}
	switch kind {
	case PortalTypeGroup:
		return chatID, nil
	case PortalTypeDM:
		if gc.Meta.GMID == "" {
			return "", fmt.Errorf("missing GroupMe account ID")
		}
		return DMConversationID(groupme.ID(gc.Meta.GMID), chatID), nil
	default:
		return "", fmt.Errorf("invalid GroupMe conversation type")
	}
}

func (gc *GMClient) portalForConversation(conversation groupme.ID) networkid.PortalKey {
	if strings.Contains(string(conversation), "+") {
		return gc.portalKeyForMessage(&groupme.Message{ConversationID: conversation})
	}
	if conversation == "" {
		return networkid.PortalKey{}
	}
	return gc.portalKeyForGroup(conversation)
}

func (gc *GMClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !msg.IsTyping || msg.Type != bridgev2.TypingTypeText {
		return nil
	}
	conversation, err := gc.conversationID(msg.Portal.ID)
	if err != nil {
		return err
	}
	kind, _ := ParsePortalID(msg.Portal.ID)
	channel := "/group/" + string(conversation)
	if kind == PortalTypeDM {
		channel = "/direct_message/" + strings.ReplaceAll(string(conversation), "+", "_")
	}
	gc.pushMu.Lock()
	transport := gc.pushTransport
	gc.pushMu.Unlock()
	if transport == nil {
		return gc.wrapGroupMeError(errors.New("GroupMe push is disconnected"), "not connected to GroupMe").WithIsCertain(true)
	}
	if err = transport.SendTyping(ctx, channel, gc.Meta.Token, gc.Meta.GMID); err != nil {
		return gc.wrapGroupMeError(err, "failed to send typing notification")
	}
	return nil
}

func (gc *GMClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	target := msg.ExactMessage
	var err error
	if target == nil {
		target, err = gc.Main.br.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, msg.Portal.PortalKey, msg.ReadUpTo)
		if err != nil {
			return err
		}
	}
	if target != nil && target.Room != msg.Portal.PortalKey {
		return fmt.Errorf("receipt target belongs to another conversation")
	}
	target, err = gc.nearestNativeMessage(ctx, msg.Portal.PortalKey, target, false)
	if err != nil || target == nil {
		return err
	}
	if target.Timestamp.Before(msg.LastRead) {
		return nil
	}
	conversation, err := gc.conversationID(msg.Portal.ID)
	if err != nil {
		return err
	}
	if err = groupmeext.MarkRead(ctx, gc.activityHTTP, gc.Meta.Token, conversation, ParseMessageID(target.ID)); err != nil {
		return gc.wrapGroupMeError(err, "failed to mark as read")
	}
	gc.recordReadCheckpoint(conversation, ParseMessageID(target.ID))
	gc.advanceBridgedReadCheckpoint(conversation, ParseMessageID(target.ID))
	// bridgev2 invokes this for public m.read only. Implicit receipts from
	// sending a message update our checkpoint without publishing a seen event.
	if kind, _ := ParsePortalID(msg.Portal.ID); kind == PortalTypeDM && !msg.Implicit {
		if err = groupmeext.SendDMReadReceipt(ctx, gc.activityHTTP, gc.Meta.Token, conversation); err != nil {
			return gc.wrapGroupMeError(err, "failed to send read receipt")
		}
	}
	return nil
}

func (gc *GMClient) readCheckpointEvent(receipt groupmeext.ReadCheckpoint, dedup bool) *nativeReceipt {
	gc.recordReadCheckpoint(receipt.ConversationID, receipt.LastReadMessageID)
	key := gc.portalForConversation(receipt.ConversationID)
	if key.ID == "" || receipt.LastReadMessageID == "" || (dedup && gc.isReadCheckpointBridged(receipt.ConversationID, receipt.LastReadMessageID)) {
		return nil
	}
	cp := receipt
	return &nativeReceipt{
		client:     gc,
		checkpoint: &cp,
		dedup:      dedup,
		Receipt: &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: key,
				Sender: bridgev2.EventSender{IsFromMe: true, Sender: MakeUserID(groupme.ID(gc.Meta.GMID))}},
			LastTarget: MakeMessageID(receipt.LastReadMessageID),
		},
	}
}

func (gc *GMClient) loadReadCheckpoints(ctx context.Context) ([]groupmeext.ReadCheckpoint, bool) {
	receipts, err := groupmeext.GetReadCheckpoints(ctx, gc.activityHTTP, gc.Meta.Token)
	if err != nil {
		gc.UserLogin.Log.Warn().Err(err).Msg("Failed to load GroupMe read checkpoints for backfill")
		return nil, false
	}
	for _, receipt := range receipts {
		gc.recordReadCheckpoint(receipt.ConversationID, receipt.LastReadMessageID)
	}
	return receipts, true
}

func (gc *GMClient) recordReadCheckpoint(conversation, lastRead groupme.ID) {
	if conversation == "" || lastRead == "" {
		return
	}
	gc.readCheckpointsMu.Lock()
	defer gc.readCheckpointsMu.Unlock()
	if gc.readCheckpoints == nil {
		gc.readCheckpoints = make(map[groupme.ID]groupme.ID)
	}
	if existing, ok := gc.readCheckpoints[conversation]; !ok || compareMessageIDs(lastRead, existing) > 0 {
		gc.readCheckpoints[conversation] = lastRead
	}
}

func (gc *GMClient) isReadCheckpointBridged(conversation, lastRead groupme.ID) bool {
	gc.readCheckpointsMu.Lock()
	defer gc.readCheckpointsMu.Unlock()
	existing, ok := gc.bridgedReadCheckpoints[conversation]
	return ok && compareMessageIDs(lastRead, existing) <= 0
}

func (gc *GMClient) advanceBridgedReadCheckpoint(conversation, lastRead groupme.ID) bool {
	gc.readCheckpointsMu.Lock()
	defer gc.readCheckpointsMu.Unlock()
	if existing, ok := gc.bridgedReadCheckpoints[conversation]; ok && compareMessageIDs(lastRead, existing) <= 0 {
		return false
	}
	if gc.bridgedReadCheckpoints == nil {
		gc.bridgedReadCheckpoints = make(map[groupme.ID]groupme.ID)
	}
	gc.bridgedReadCheckpoints[conversation] = lastRead
	return true
}

func (gc *GMClient) readCheckpointBehind(portalID networkid.PortalID, newest groupme.ID) *groupmeext.ReadCheckpoint {
	conversation, err := gc.conversationID(portalID)
	if err != nil {
		return nil
	}
	gc.readCheckpointsMu.Lock()
	lastRead, ok := gc.readCheckpoints[conversation]
	gc.readCheckpointsMu.Unlock()
	if !ok || compareMessageIDs(lastRead, newest) >= 0 {
		return nil
	}
	return &groupmeext.ReadCheckpoint{ConversationID: conversation, LastReadMessageID: lastRead}
}

func (gc *GMClient) syncReadCheckpoints(ctx context.Context, result catchUpResult) {
	receipts := result.checkpoints
	skipUnbridged := result.hasExisting && result.checkpointsLoaded
	if !result.checkpointsLoaded {
		var err error
		receipts, err = groupmeext.GetReadCheckpoints(ctx, gc.activityHTTP, gc.Meta.Token)
		if err != nil {
			gc.UserLogin.Log.Warn().Err(err).Msg("Failed to sync GroupMe read checkpoints")
			return
		}
		for _, receipt := range receipts {
			gc.recordReadCheckpoint(receipt.ConversationID, receipt.LastReadMessageID)
		}
	}
	var existing map[networkid.PortalKey]struct{}
	if skipUnbridged {
		existing = result.existingPortals
	}
	deferred := make(map[networkid.PortalKey]struct{}, len(result.deferredNewGroups))
	for _, chat := range result.deferredNewGroups {
		deferred[chat.portalKey] = struct{}{}
	}
	for _, evt := range gc.readCheckpointSyncEvents(ctx, receipts, result.listed, existing, skipUnbridged, deferred) {
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
	}
}

func (gc *GMClient) shouldSyncCheckpointPortal(ctx context.Context, key networkid.PortalKey, active map[networkid.PortalKey]struct{}, listed chatList) bool {
	if _, ok := active[key]; ok {
		return true
	}
	kind, chatID := ParsePortalID(key.ID)
	switch kind {
	case PortalTypeDM:
		return !listed.dmsComplete
	case PortalTypeGroup:
		if !listed.groupsComplete {
			return true
		}
		if len(listed.failedSubgroupParents) == 0 {
			return false
		}
		gc.subgroupMu.Lock()
		parentID := gc.subgroupParents[chatID]
		gc.subgroupMu.Unlock()
		if parentID == "" && gc.Main != nil && gc.Main.br != nil && gc.Main.br.DB != nil {
			if dbPortal, err := gc.Main.br.DB.Portal.GetByKey(ctx, key); err == nil && dbPortal != nil {
				if meta, ok := dbPortal.Metadata.(*PortalMetadata); ok && meta != nil {
					parentID = meta.ParentID
				}
			}
		}
		_, failedParent := listed.failedSubgroupParents[parentID]
		return failedParent
	default:
		return false
	}
}

func (gc *GMClient) readCheckpointSyncEvents(ctx context.Context, receipts []groupmeext.ReadCheckpoint, listed chatList, existing map[networkid.PortalKey]struct{}, onlyExisting bool, deferred map[networkid.PortalKey]struct{}) []*nativeReceipt {
	active := make(map[networkid.PortalKey]struct{}, len(listed.chats))
	for _, chat := range listed.chats {
		active[chat.portalKey] = struct{}{}
	}
	var events []*nativeReceipt
	for _, receipt := range receipts {
		key := gc.portalForConversation(receipt.ConversationID)
		if key.ID == "" || !gc.shouldSyncCheckpointPortal(ctx, key, active, listed) {
			continue
		}
		if _, isDeferred := deferred[key]; isDeferred {
			continue
		}
		if onlyExisting {
			if _, ok := existing[key]; !ok {
				continue
			}
		}
		if evt := gc.readCheckpointEvent(receipt, true); evt != nil {
			events = append(events, evt)
		}
	}
	return events
}

// These native events have no groupme-lib handler. Decode only their typed
// fields and keep routing, room creation, and Matrix delivery in bridgev2.
func (gc *GMClient) handleActivity(ctx context.Context, msg groupme.PushMessage) bool {
	events, handled := gc.parseActivity(msg)
	if !handled {
		data := msg.Data()
		typ, _ := data["type"].(string)
		if typ != "ping" && (typ == "" || groupme.RealTimeHandlers[typ] == nil || data["subject"] == nil) && gc.UserLogin != nil {
			if evt := gc.UserLogin.Log.Debug(); evt.Enabled() {
				evt = evt.
					Str("push_type", typ).
					Str("channel", msg.Channel()).
					Bool("has_handler", groupme.RealTimeHandlers[typ] != nil).
					Bool("has_subject", data["subject"] != nil)
				if raw, err := json.Marshal(data); err == nil {
					evt = evt.Strs("data_shape", shape.JSON(raw, 3))
				} else {
					evt = evt.Strs("data_keys", shape.Keys(data))
				}
				evt.Msg("Unhandled GroupMe push payload")
			}
		}
		return false
	}
	for _, evt := range events {
		if del, ok := evt.(*simplevent.ChatDelete); ok {
			if kind, groupID := ParsePortalID(del.PortalKey.ID); kind == PortalTypeGroup {
				go gc.unsubscribeFromGroup(ctx, groupID)
			}
		}
		gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
	}
	return true
}

func (gc *GMClient) unsubscribeFromGroup(ctx context.Context, groupID groupme.ID) {
	gc.pushMu.Lock()
	push := gc.push
	gc.pushMu.Unlock()
	if push == nil {
		return
	}
	for _, id := range append([]groupme.ID{groupID}, gc.subgroupsOf(groupID)...) {
		if err := push.UnsubscribeFromGroup(ctx, id); err != nil {
			gc.UserLogin.Log.Warn().Err(err).Str("group_id", string(id)).Msg("Failed to unsubscribe from left GroupMe group")
		}
	}
}

func (gc *GMClient) parseActivity(msg groupme.PushMessage) ([]bridgev2.RemoteEvent, bool) {
	typ, _ := msg.Data()["type"].(string)
	if typ != "typing" && typ != "read_receipt.create" && typ != "read_receipt.sync" && typ != "chat.deleted" && typ != "membership.destroy" {
		return nil, false
	}
	raw, err := json.Marshal(msg.Data())
	if err != nil {
		if gc.UserLogin != nil {
			gc.UserLogin.Log.Warn().Err(err).Str("push_type", typ).Strs("data_keys", shape.Keys(msg.Data())).Msg("Failed to encode GroupMe activity push")
		}
		return nil, true
	}
	var data struct {
		UserID  groupme.ID `json:"user_id"`
		Subject struct {
			ID        groupme.ID                  `json:"id"`
			ChatID    groupme.ID                  `json:"chat_id"`
			MessageID groupme.ID                  `json:"message_id"`
			UserID    groupme.ID                  `json:"user_id"`
			ReadAt    groupme.Timestamp           `json:"read_at"`
			Receipts  []groupmeext.ReadCheckpoint `json:"receipts"`
		} `json:"subject"`
	}
	if err = json.Unmarshal(raw, &data); err != nil {
		if gc.UserLogin != nil {
			gc.UserLogin.Log.Warn().Err(err).Str("push_type", typ).Strs("data_shape", shape.JSON(raw, 4)).Msg("Failed to decode GroupMe activity push")
		}
		return nil, true
	}
	var events []bridgev2.RemoteEvent
	switch typ {
	case "chat.deleted":
		if msg.Channel() == groupme.UserChannel(groupme.ID(gc.Meta.GMID)) {
			if evt := chatDeleteEvent(gc.portalKeyForMessage(&groupme.Message{ChatID: data.Subject.ChatID})); evt != nil {
				events = append(events, evt)
			}
		}
	case "membership.destroy":
		if msg.Channel() == groupme.UserChannel(groupme.ID(gc.Meta.GMID)) && data.Subject.ID != "" {
			events = append(events, chatDeleteEvent(gc.portalKeyForGroup(data.Subject.ID)))
		}
	case "typing":
		if data.UserID == "" || string(data.UserID) == gc.Meta.GMID {
			return nil, true
		}
		var key networkid.PortalKey
		if conversation, ok := strings.CutPrefix(msg.Channel(), "/direct_message/"); ok {
			key = gc.portalForConversation(groupme.ID(strings.ReplaceAll(conversation, "_", "+")))
			_, peer := ParsePortalID(key.ID)
			if peer != data.UserID {
				return nil, true
			}
		} else if group, ok := strings.CutPrefix(msg.Channel(), "/group/"); ok {
			key = gc.portalKeyForGroup(groupme.ID(group))
		}
		if key.ID == "" {
			return nil, true
		}
		events = append(events, &simplevent.Typing{
			EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventTyping, PortalKey: key, Sender: bridgev2.EventSender{Sender: MakeUserID(data.UserID)}},
			Timeout:   5 * time.Second, Type: bridgev2.TypingTypeText,
		})
	case "read_receipt.create":
		subject := data.Subject
		key := gc.portalKeyForMessage(&groupme.Message{ChatID: subject.ChatID})
		_, peer := ParsePortalID(key.ID)
		if key.ID == "" || subject.MessageID == "" || (subject.UserID != peer && string(subject.UserID) != gc.Meta.GMID) {
			return nil, true
		}
		var checkpoint *groupmeext.ReadCheckpoint
		if string(subject.UserID) == gc.Meta.GMID {
			if conversation, err := gc.conversationID(key.ID); err == nil {
				gc.recordReadCheckpoint(conversation, subject.MessageID)
				checkpoint = &groupmeext.ReadCheckpoint{ConversationID: conversation, LastReadMessageID: subject.MessageID}
			}
		}
		events = append(events, &nativeReceipt{
			client:     gc,
			checkpoint: checkpoint,
			Receipt: &simplevent.Receipt{
				EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: key,
					Sender: bridgev2.EventSender{IsFromMe: string(subject.UserID) == gc.Meta.GMID, Sender: MakeUserID(subject.UserID)}, Timestamp: subject.ReadAt.ToTime()},
				LastTarget: MakeMessageID(subject.MessageID),
			},
		})
	case "read_receipt.sync":
		if msg.Channel() != groupme.UserChannel(groupme.ID(gc.Meta.GMID)) {
			return nil, true
		}
		for _, receipt := range data.Subject.Receipts {
			if evt := gc.readCheckpointEvent(receipt, true); evt != nil {
				events = append(events, evt)
			}
		}
	}
	return events, true
}

type nativeReceipt struct {
	*simplevent.Receipt
	client     *GMClient
	checkpoint *groupmeext.ReadCheckpoint
	dedup      bool
}

// Override the embedded EventMeta hook: the current SDK prefers this callback
// over PreHandle, so receipt translation must run here as well.
func (r *nativeReceipt) PreHandleWithResult(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
	if r.dedup && r.checkpoint != nil && r.client.isReadCheckpointBridged(r.checkpoint.ConversationID, r.checkpoint.LastReadMessageID) {
		res := bridgev2.EventHandlingResultIgnored
		return &res
	}
	ignore, markBridged := r.resolveTarget(ctx, portal)
	if markBridged && r.checkpoint != nil {
		r.client.advanceBridgedReadCheckpoint(r.checkpoint.ConversationID, r.checkpoint.LastReadMessageID)
	}
	if ignore {
		res := bridgev2.EventHandlingResultIgnored
		return &res
	}
	return nil
}

// Web's read cursor includes hidden message.update and message.deleted records.
// Translate that native cursor to the preceding visible message inside the
// portal queue; those records have no Matrix message or mapping.
func (r *nativeReceipt) PreHandle(ctx context.Context, portal *bridgev2.Portal) {
	_, markBridged := r.resolveTarget(ctx, portal)
	if markBridged && r.checkpoint != nil {
		r.client.advanceBridgedReadCheckpoint(r.checkpoint.ConversationID, r.checkpoint.LastReadMessageID)
	}
}

func isPermanentReceiptResolveError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, bridgev2.ErrNotLoggedIn) {
		return false
	}
	switch groupMeHTTPStatus(err) {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

func oldestVisibleNativeMessage(ctx context.Context, portal *bridgev2.Portal) (*database.Message, error) {
	if portal == nil || portal.Bridge == nil || portal.Bridge.DB == nil {
		return nil, errors.New("missing bridge database")
	}
	msg, err := portal.Bridge.DB.Message.GetFirstPortalMessage(ctx, portal.PortalKey)
	if err != nil || msg == nil {
		return msg, err
	}
	if msg.HasFakeMXID() {
		msg, err = portal.Bridge.DB.Message.GetFirstNonFakePartAfterTime(ctx, portal.PortalKey, msg.Timestamp.Add(-time.Nanosecond))
		if err != nil || msg == nil {
			return msg, err
		}
	}
	for msg != nil && isPollVoteID(msg.ID) {
		msg, err = portal.Bridge.DB.Message.GetFirstNonFakePartAfterTime(ctx, portal.PortalKey, msg.Timestamp)
		if err != nil {
			return nil, err
		}
	}
	return msg, nil
}

func newestVisibleNativeMessage(ctx context.Context, portal *bridgev2.Portal) (*database.Message, error) {
	if portal == nil || portal.Bridge == nil || portal.Bridge.DB == nil {
		return nil, errors.New("missing bridge database")
	}
	msg, err := portal.Bridge.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, time.Now().Add(10*time.Second))
	for err == nil && msg != nil && isPollVoteID(msg.ID) {
		msg, err = portal.Bridge.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, msg.Timestamp.Add(-time.Nanosecond))
	}
	return msg, err
}

func targetWithinBridgedRange(ctx context.Context, portal *bridgev2.Portal, target groupme.ID) bool {
	newest, err := newestVisibleNativeMessage(ctx, portal)
	return err == nil && newest != nil && compareMessageIDs(target, ParseMessageID(newest.ID)) <= 0
}

func (r *nativeReceipt) resolveTarget(ctx context.Context, portal *bridgev2.Portal) (ignore bool, markBridged bool) {
	lookup := func(id groupme.ID) bool {
		mapped, err := portal.Bridge.DB.Message.GetLastPartByID(ctx, portal.Receiver, MakeMessageID(id))
		return err == nil && mapped != nil && !mapped.HasFakeMXID() && mapped.Room == portal.PortalKey
	}
	target := ParseMessageID(r.LastTarget)
	if lookup(target) {
		return false, true
	}
	oldest, err := oldestVisibleNativeMessage(ctx, portal)
	if err == nil && (oldest == nil || compareMessageIDs(target, ParseMessageID(oldest.ID)) <= 0) {
		return true, false
	}
	var before groupme.ID
	foundHidden := false
	for page := 0; page < 2; page++ {
		messages, err := r.client.fetchMessagePagePaced(ctx, portal.ID, before, "", 100)
		if err != nil {
			r.client.UserLogin.Log.Warn().Err(err).Str("portal_id", string(portal.ID)).Msg("Failed to resolve GroupMe receipt on a hidden record")
			return false, isPermanentReceiptResolveError(ctx, err)
		}
		if len(messages) == 0 {
			return false, targetWithinBridgedRange(ctx, portal, target)
		}
		for _, msg := range messages {
			if !foundHidden {
				comparison := compareMessageIDs(msg.ID, target)
				if comparison > 0 {
					continue
				}
				if comparison < 0 || !isHiddenRecord(msg) {
					return false, targetWithinBridgedRange(ctx, portal, target)
				}
				foundHidden = true
				continue
			}
			if isHiddenRecord(msg) {
				continue
			}
			if lookup(msg.ID) {
				r.LastTarget = MakeMessageID(msg.ID)
				return false, true
			}
		}
		before = messages[len(messages)-1].ID
	}
	return false, targetWithinBridgedRange(ctx, portal, target)
}
