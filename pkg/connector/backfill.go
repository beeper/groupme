package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/beeper/groupme-lib"
)

var _ bridgev2.BackfillingNetworkAPI = (*GMClient)(nil)

const (
	groupHistoryConcurrency = 8
	historyRetryMax         = 4
	historyPaceMin          = time.Second
	historyPaceMax          = 8 * time.Second
	historyPaceIdleReset    = 30 * time.Second
)

func (gc *GMClient) groupHistorySem() chan struct{} {
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	if gc.historySem == nil {
		gc.historySem = make(chan struct{}, groupHistoryConcurrency)
	}
	return gc.historySem
}

func (gc *GMClient) historyStopLocked() chan struct{} {
	if gc.historyStop == nil {
		gc.historyStop = make(chan struct{})
		if gc.historyStopped {
			close(gc.historyStop)
		}
	}
	return gc.historyStop
}

func (gc *GMClient) cancelHistoryWaits() {
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	if !gc.historyStopped {
		gc.historyStopped = true
		if gc.historyStop != nil {
			close(gc.historyStop)
		}
	}
	gc.historyPace = 0
	gc.historyBackoffUntil = time.Time{}
	gc.historyReadyAt = time.Time{}
	gc.historyLastAt = time.Time{}
}

func (gc *GMClient) reopenHistoryWaits() {
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	if gc.historyStopped {
		gc.historyStopped = false
		gc.historyStop = make(chan struct{})
	}
}

func (gc *GMClient) resetIdleHistoryPaceLocked(now time.Time) {
	if gc.historyPace > 0 && !gc.historyLastAt.IsZero() && now.Sub(gc.historyLastAt) >= historyPaceIdleReset && !now.Before(gc.historyReadyAt) {
		gc.historyPace = 0
	}
}

func (gc *GMClient) currentHistoryPace(kind PortalType) time.Duration {
	if kind != PortalTypeGroup {
		return 0
	}
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	gc.resetIdleHistoryPaceLocked(time.Now())
	return gc.historyPace
}

func (gc *GMClient) waitHistorySlot(ctx context.Context) error {
	for {
		gc.historyMu.Lock()
		if gc.historyStopped || !gc.IsLoggedIn() {
			gc.historyMu.Unlock()
			return bridgev2.ErrNotLoggedIn
		}
		now := time.Now()
		gc.resetIdleHistoryPaceLocked(now)
		wait := gc.historyReadyAt.Sub(now)
		if wait <= 0 {
			if gc.historyPace > 0 {
				gc.historyReadyAt = now.Add(gc.historyPace)
			}
			gc.historyLastAt = now
			gc.historyMu.Unlock()
			return nil
		}
		stopCh := gc.historyStopLocked()
		gc.historyMu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-stopCh:
			timer.Stop()
			return bridgev2.ErrNotLoggedIn
		}
	}
}

func (gc *GMClient) noteHistoryRateLimit() {
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	if gc.historyStopped {
		return
	}
	now := time.Now()
	if now.Before(gc.historyBackoffUntil) {
		return
	}
	gc.historyPace = min(max(gc.historyPace*2, historyPaceMin), historyPaceMax)
	gc.historyBackoffUntil = now.Add(gc.historyPace)
	if gc.historyReadyAt.Before(gc.historyBackoffUntil) {
		gc.historyReadyAt = gc.historyBackoffUntil
	}
	gc.historyLastAt = gc.historyReadyAt
}

func (gc *GMClient) noteHistorySuccess() {
	gc.historyMu.Lock()
	defer gc.historyMu.Unlock()
	if gc.historyPace > historyPaceMin && !time.Now().Before(gc.historyBackoffUntil) {
		gc.historyPace = max(gc.historyPace/2, historyPaceMin)
	}
}

func (gc *GMClient) fetchMessagePagePaced(ctx context.Context, portalID networkid.PortalID, before, after groupme.ID, limit int) ([]*groupme.Message, error) {
	kind, _ := ParsePortalID(portalID)
	if kind == PortalTypeGroup {
		gc.historyMu.Lock()
		if gc.historyStopped || !gc.IsLoggedIn() {
			gc.historyMu.Unlock()
			return nil, bridgev2.ErrNotLoggedIn
		}
		stopCh := gc.historyStopLocked()
		gc.historyMu.Unlock()
		sem := gc.groupHistorySem()
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-stopCh:
			return nil, bridgev2.ErrNotLoggedIn
		}
		if err := gc.waitHistorySlot(ctx); err != nil {
			return nil, err
		}
	} else if !gc.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}
	messages, err := gc.fetchMessagePage(ctx, portalID, before, after, limit)
	if kind == PortalTypeGroup {
		if groupMeHTTPStatus(err) == http.StatusTooManyRequests {
			gc.noteHistoryRateLimit()
		} else if err == nil {
			gc.noteHistorySuccess()
		}
	}
	return messages, err
}

func (gc *GMClient) fetchMessagePageWithRetry(ctx context.Context, portalID networkid.PortalID, before, after groupme.ID, limit int) ([]*groupme.Message, error) {
	kind, _ := ParsePortalID(portalID)
	for attempt := 0; ; attempt++ {
		messages, err := gc.fetchMessagePagePaced(ctx, portalID, before, after, limit)
		if kind != PortalTypeGroup || groupMeHTTPStatus(err) != http.StatusTooManyRequests || attempt >= historyRetryMax {
			return messages, err
		}
		zerolog.Ctx(ctx).Warn().
			Str("portal_id", string(portalID)).
			Dur("pace", gc.currentHistoryPace(kind)).
			Int("attempt", attempt+1).
			Msg("GroupMe rate limited message history fetch, retrying")
	}
}

// Native IDs are decimal strings. Compare without assuming they fit in int64.
func compareMessageIDs(a, b groupme.ID) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(string(a), string(b))
}

// Poll votes are stored under their Matrix event ID, dated just before their
// poll. Step over them to the nearest native message in the given direction.
func (gc *GMClient) nearestNativeMessage(ctx context.Context, portal networkid.PortalKey, msg *database.Message, newer bool) (*database.Message, error) {
	var err error
	for msg != nil && isPollVoteID(msg.ID) {
		if newer {
			msg, err = gc.Main.br.DB.Message.GetFirstNonFakePartAfterTime(ctx, portal, msg.Timestamp)
		} else {
			msg, err = gc.Main.br.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal, msg.Timestamp.Add(-time.Nanosecond))
		}
		if err != nil {
			return nil, fmt.Errorf("failed to find GroupMe message near poll vote: %w", err)
		}
	}
	return msg, nil
}

// fetchMessagePage normalizes GroupMe's empty-page response and returns newest
// first. Only groups support after_id (which returns oldest first remotely).
func (gc *GMClient) fetchMessagePage(ctx context.Context, portalID networkid.PortalID, before, after groupme.ID, limit int) ([]*groupme.Message, error) {
	client := gc.apiClient()
	if client == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	kind, chatID := ParsePortalID(portalID)
	var messages []*groupme.Message
	var err error
	switch kind {
	case PortalTypeGroup:
		var resp groupme.IndexMessagesResponse
		resp, err = client.IndexMessages(ctx, chatID, &groupme.IndexMessagesQuery{BeforeID: before, AfterID: after, Limit: limit})
		messages = resp.Messages
	case PortalTypeDM:
		var resp groupme.IndexDirectMessagesResponse
		resp, err = client.IndexDirectMessages(ctx, string(chatID), &groupme.IndexDirectMessagesQuery{BeforeID: before})
		messages = resp.Messages
	default:
		return nil, fmt.Errorf("invalid GroupMe portal type")
	}
	var meta *groupme.Meta
	if errors.As(err, &meta) && (meta.Code == groupme.HTTPNotModified || kind == PortalTypeGroup && before != "" && meta.Code == groupme.HTTPNotFound) {
		return nil, nil
	}
	if err != nil {
		if groupMeHTTPStatus(err) == http.StatusUnauthorized {
			gc.rejectToken(err)
		}
		return nil, err
	}
	for _, msg := range messages {
		if msg == nil || msg.ID == "" {
			if msg != nil && msg.Event != nil {
				return nil, fmt.Errorf("GroupMe history response is missing a message ID (event_type=%s, shape=%s)", msg.Event.Type, cmp.Or(strings.Join(shape.JSON(msg.Event.Data, 3), ","), "empty"))
			}
			return nil, fmt.Errorf("GroupMe history response is missing a message ID")
		}
		if msg.UserID != "" {
			mapped := gc.portalKeyForMessage(msg).ID
			mismatch := ""
			if mapped != portalID {
				mismatch = "portal"
			} else if kind == PortalTypeDM && msg.UserID != groupme.ID(gc.Meta.GMID) && msg.UserID != chatID && msg.UserID != "system" && msg.SenderType != "service" {
				mismatch = "sender"
			}
			if mismatch != "" {
				mappedKind, _ := ParsePortalID(mapped)
				evt := zerolog.Ctx(ctx).Warn().
					Str("message_id", string(msg.ID)).
					Str("mismatch", mismatch).
					Str("portal_type", string(kind)).
					Str("mapped_portal_type", string(mappedKind)).
					Bool("has_group_id", msg.GroupID != "").
					Bool("has_conversation_id", msg.ConversationID != "").
					Bool("has_chat_id", msg.ChatID != "").
					Bool("has_recipient_id", msg.RecipientID != "").
					Bool("sender_is_self", msg.UserID == groupme.ID(gc.Meta.GMID)).
					Bool("sender_is_partner", msg.UserID == chatID).
					Bool("sender_id_matches_user_id", msg.SenderID == msg.UserID).
					Str("sender_type", string(msg.SenderType)).
					Bool("system", msg.System)
				if msg.Event != nil {
					evt = evt.Str("native_event_type", msg.Event.Type)
					if len(msg.Event.Data) > 0 {
						evt = evt.Strs("event_data_shape", shape.JSON(msg.Event.Data, 3))
					}
				}
				evt.Msg("GroupMe history message doesn't match the requested conversation")
				return nil, fmt.Errorf("GroupMe history response belongs to another conversation (%s mismatch)", mismatch)
			}
		}
		if before != "" && compareMessageIDs(msg.ID, before) >= 0 || after != "" && compareMessageIDs(msg.ID, after) <= 0 {
			return nil, fmt.Errorf("GroupMe history pagination did not advance")
		}
	}
	slices.SortFunc(messages, func(a, b *groupme.Message) int { return compareMessageIDs(b.ID, a.ID) })
	return messages, nil
}

func (gc *GMClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if params.ThreadRoot != "" {
		return nil, fmt.Errorf("GroupMe does not have message threads")
	}
	if !gc.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}
	count := max(params.Count, 1)
	kind, _ := ParsePortalID(params.Portal.ID)
	anchorMsg, err := gc.nearestNativeMessage(ctx, params.Portal.PortalKey, params.AnchorMessage, !params.Forward)
	if err != nil {
		return nil, err
	}
	var anchor, before, after groupme.ID
	if anchorMsg != nil {
		anchor = ParseMessageID(anchorMsg.ID)
	}
	if !params.Forward {
		before = groupme.ID(params.Cursor)
		if before == "" {
			before = anchor
		}
	} else if kind == PortalTypeGroup {
		after = anchor
	}
	var messages []*groupme.Message
	hasMore := true
	for len(messages) < count && hasMore {
		limit := min(count-len(messages), 100)
		if kind == PortalTypeDM {
			limit = 20
		}
		page, err := gc.fetchMessagePageWithRetry(ctx, params.Portal.ID, before, after, limit)
		if err != nil {
			return nil, err
		}
		hasMore = len(page) == limit
		if len(page) == 0 {
			break
		}
		if after != "" {
			after = page[0].ID
		} else {
			before = page[len(page)-1].ID
		}
		for _, msg := range page {
			if params.Forward && anchor != "" && compareMessageIDs(msg.ID, anchor) <= 0 {
				hasMore = false
				continue
			}
			// Edit and deletion records advance native cursors without consuming visible history.
			if isHiddenRecord(msg) {
				continue
			}
			if msg.UserID == "" {
				evt := zerolog.Ctx(ctx).Warn().
					Str("message_id", string(msg.ID)).
					Str("sender_type", string(msg.SenderType)).
					Bool("system", msg.System)
				if msg.Event != nil {
					evt = evt.Str("native_event_type", msg.Event.Type)
					if len(msg.Event.Data) > 0 {
						evt = evt.Strs("event_data_shape", shape.JSON(msg.Event.Data, 3))
					}
				}
				evt.Msg("Skipping GroupMe history message without a sender ID")
				continue
			}
			messages = append(messages, msg)
		}
	}
	slices.SortFunc(messages, func(a, b *groupme.Message) int { return compareMessageIDs(a.ID, b.ID) })
	resp := &bridgev2.FetchMessagesResponse{
		Forward: params.Forward, HasMore: hasMore,
		Cursor:                  networkid.PaginationCursor(before),
		AggressiveDeduplication: true,
		MarkRead:                params.AnchorMessage == nil,
	}
	if resp.MarkRead && len(messages) > 0 {
		if checkpoint := gc.readCheckpointBehind(params.Portal.ID, messages[len(messages)-1].ID); checkpoint != nil {
			resp.MarkRead = false
			resp.CompleteCallback = func() {
				go func() {
					if evt := gc.readCheckpointEvent(*checkpoint, false); evt != nil {
						gc.Main.br.QueueRemoteEvent(gc.UserLogin, evt)
					}
				}()
			}
		}
	}
	for _, msg := range messages {
		sender := gc.messageSender(msg)
		intent, ok := params.Portal.GetIntentFor(ctx, sender, gc.UserLogin, bridgev2.RemoteEventMessage)
		if !ok {
			return nil, bridgev2.ErrFailedToGetIntent
		}
		converted, err := gc.convertMessage(ctx, params.Portal, intent, msg)
		if err != nil {
			return nil, err
		}
		gc.logUnknownReactions(zerolog.Ctx(ctx), msg)
		resp.Messages = append(resp.Messages, &bridgev2.BackfillMessage{
			ConvertedMessage: converted, ID: MakeMessageID(msg.ID), Sender: sender,
			Timestamp: msg.CreatedAt.ToTime(), Reactions: gc.messageReactions(msg).ToBackfill(),
		})
	}
	return resp, nil
}
