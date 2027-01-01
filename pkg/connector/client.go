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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/beeper/groupme-lib"

	"github.com/beeper/groupme/pkg/groupmeext"
)

// GMClient implements [bridgev2.NetworkAPI] for a single logged-in GroupMe
// account. It also implements groupme.HandlerAll so it can be registered
// directly on the push subscription (see handlegroupme.go).
type GMClient struct {
	Main      *GMConnector
	UserLogin *bridgev2.UserLogin
	Meta      *UserLoginMetadata
	Client    *groupmeext.Client

	activityHTTP *http.Client
	pushHTTP     *http.Client

	sessionMu     sync.Mutex
	sessionCancel context.CancelFunc
	sessionDone   chan struct{}

	pushMu        sync.Mutex
	push          *groupme.PushSubscription
	pushTransport *groupmeext.WSFayeClient
	stopSession   context.CancelFunc

	silentChannelReconnectAt time.Time

	tokenRejected atomic.Bool

	blockMu      sync.Mutex
	blockChanged map[groupme.ID]time.Time

	readCheckpointsMu      sync.Mutex
	readCheckpoints        map[groupme.ID]groupme.ID
	bridgedReadCheckpoints map[groupme.ID]groupme.ID

	subgroupMu      sync.Mutex
	subgroupParents map[groupme.ID]groupme.ID

	pushedMu     sync.Mutex
	pushedLatest map[networkid.PortalKey]groupme.ID

	pinnedMu       sync.Mutex
	pinnedChats    []groupme.ID
	pinnedUpdateMu sync.Mutex

	clientMu sync.RWMutex

	historyMu           sync.Mutex
	historySem          chan struct{}
	historyStop         chan struct{}
	historyStopped      bool
	historyPace         time.Duration
	historyBackoffUntil time.Time
	historyReadyAt      time.Time
	historyLastAt       time.Time
}

var _ bridgev2.NetworkAPI = (*GMClient)(nil)
var _ groupme.HandlerAll = (*GMClient)(nil)

func (gc *GMConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta, ok := login.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		meta = &UserLoginMetadata{}
		login.Metadata = meta
	}
	transport := groupmeext.NewLoginTransport()
	gcli := &GMClient{
		Main:         gc,
		UserLogin:    login,
		Meta:         meta,
		activityHTTP: groupmeext.NewActivityHTTPClient(transport),
		pushHTTP:     groupmeext.NewPushHTTPClient(transport),
	}
	if meta.Token != "" {
		gcli.Client = groupmeext.NewClientWithHTTPClient(meta.Token, gcli.activityHTTP)
	}
	login.Client = gcli
	return nil
}

func (gc *GMClient) Connect(ctx context.Context) {
	gc.sessionMu.Lock()
	defer gc.sessionMu.Unlock()
	gc.disconnectLocked()
	if ctx.Err() != nil {
		return
	}
	if gc.Client == nil || gc.Meta.Token == "" {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "groupme-not-logged-in",
			Message:    "you're not logged in to GroupMe",
		})
		return
	}
	gc.tokenRejected.Store(false)
	gc.reopenHistoryWaits()
	runCtx, cancel := context.WithCancel(gc.UserLogin.Log.WithContext(gc.Main.br.BackgroundCtx))
	gc.sessionCancel = cancel
	done := make(chan struct{})
	gc.sessionDone = done
	gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	go func() {
		defer close(done)
		defer cancel()
		if !gc.Main.Config.DisablePollPolling {
			pollsDone := make(chan struct{})
			go func() {
				defer close(pollsDone)
				gc.pollActivePolls(runCtx)
			}()
			defer func() {
				cancel()
				<-pollsDone
			}()
		}
		gc.runSession(runCtx)
	}()
}

const (
	connectRetryMin = 5 * time.Second
	connectRetryMax = 5 * time.Minute
)

func isTransientConnectError(err error) bool {
	var meta *groupme.Meta
	if errors.As(err, &meta) {
		return meta.Code == 429 || meta.Code >= 500
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return !errors.As(err, &syntaxErr) && !errors.As(err, &typeErr)
}

func isAuthError(err error) bool {
	var meta *groupme.Meta
	return errors.As(err, &meta) && (meta.Code == 401 || meta.Code == 403)
}

func (gc *GMClient) rejectToken(err error) {
	if !gc.tokenRejected.Swap(true) {
		gc.cancelHistoryWaits()
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "groupme-session-expired",
			Message:    "your GroupMe session expired, please log in again",
			Info:       map[string]any{"go_error": err.Error()},
		})
	}
	gc.pushMu.Lock()
	defer gc.pushMu.Unlock()
	if gc.stopSession != nil {
		gc.stopSession()
	}
}

func (gc *GMClient) retryConnect(ctx context.Context, step func() error) error {
	retried := false
	for delay := connectRetryMin; ; delay = min(delay*2, connectRetryMax) {
		err := step()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			if retried {
				gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
			}
			return nil
		}
		if !isTransientConnectError(err) {
			return err
		}
		wait := delay/2 + rand.N(delay/2)
		zerolog.Ctx(ctx).Warn().Err(err).Dur("retry_in", wait).Msg("Failed to connect to GroupMe, retrying")
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      "groupme-connect-failed",
			Message:    "couldn't reach GroupMe, retrying",
			Info:       map[string]any{"go_error": err.Error()},
		})
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		retried = true
	}
}

func (gc *GMClient) connectFailed(err error) {
	if isAuthError(err) {
		gc.rejectToken(err)
		return
	}
	gc.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateUnknownError,
		Error:      "groupme-unexpected-response",
		Message:    "GroupMe returned an unexpected response, try reconnecting later",
		Info:       map[string]any{"go_error": err.Error()},
	})
}

func (gc *GMClient) runSession(ctx context.Context) {
	var me *groupme.User
	err := gc.retryConnect(ctx, func() (err error) {
		me, err = gc.Client.MyUser(ctx)
		return err
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		gc.connectFailed(err)
		return
	}
	if me == nil || string(me.ID) != gc.Meta.GMID || string(me.ID) != string(gc.UserLogin.ID) {
		gc.tokenRejected.Store(true)
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "groupme-account-mismatch",
			Message:    "the saved token belongs to a different GroupMe account, please log in again",
		})
		return
	}
	// Live pushes wait until catch-up is queued, so a gap is filled before
	// newer messages move the bridged history past it. Live messages only
	// arrive over push, so the login is connected only while the user channel is.
	gc.syncRemoteProfile(ctx, me)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	userChannel := groupme.UserChannel(me.ID)
	var tokenInfo sync.WaitGroup
	tokenInfo.Go(func() { gc.logAccessToken(ctx) })
	var reactionRefreshes sync.WaitGroup
	sub := groupme.NewPushSubscription(ctx)
	sub.SetLogger(gc.UserLogin.Log.With().Str("component", "groupme push").Logger())
	sub.AddFullHandler(gc)
	transport := groupmeext.NewWSFayeClient(gc.UserLogin.Log, func(ctx context.Context, channel string) {
		if channel != userChannel {
			return
		}
		result, err := gc.catchUp(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			gc.connectFailed(err)
			return
		}
		gc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		syncDone := make(chan struct{})
		reactionRefreshes.Add(2)
		go func() {
			defer reactionRefreshes.Done()
			func() {
				defer close(syncDone)
				gc.syncReadCheckpoints(ctx, result)
			}()
			gc.refreshRecentReactions(ctx, result.existingChats)
		}()
		if len(result.deferredNewGroups) > 0 {
			reactionRefreshes.Add(1)
			go func() {
				defer reactionRefreshes.Done()
				select {
				case <-syncDone:
				case <-ctx.Done():
					return
				}
				gc.syncDeferredNewGroups(ctx, result.deferredNewGroups)
			}()
		}
		go func() {
			defer reactionRefreshes.Done()
			gc.checkMissedMessages(ctx, result.listed.chats)
		}()
	}, func(ctx context.Context, channel string, err error) bool {
		if channel != userChannel && !groupmeext.IsRejected(err) {
			return false
		}
		_, meErr := gc.Client.MyUser(ctx)
		if isAuthError(meErr) {
			gc.rejectToken(meErr)
		}
		return channel != userChannel && meErr == nil
	}, func(err error) {
		gc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      "groupme-push-disconnected",
			Message:    "lost connection to GroupMe, reconnecting",
			Info:       map[string]any{"go_error": err.Error()},
		})
	})
	transport.OnEvent = gc.handleActivity
	transport.EchoChannel = userChannel
	sub.StartListening(ctx, transport)
	gc.pushMu.Lock()
	gc.push = sub
	gc.pushTransport = transport
	gc.stopSession = stop
	gc.pushMu.Unlock()
	if gc.tokenRejected.Load() {
		stop()
	} else if err := sub.SubscribeToUser(me.ID, gc.Meta.Token); err != nil {
		gc.UserLogin.Log.Err(err).Msg("Failed to subscribe to GroupMe push channel")
	}
	<-ctx.Done()
	gc.pushMu.Lock()
	gc.push = nil
	gc.pushTransport = nil
	gc.stopSession = nil
	gc.pushMu.Unlock()
	sub.Wait()
	reactionRefreshes.Wait()
	tokenInfo.Wait()
}

func (gc *GMClient) logAccessToken(ctx context.Context) {
	current, total, responseShape, err := groupmeext.CurrentAccessToken(ctx, gc.pushHTTP, gc.Meta.Token)
	if err != nil {
		if ctx.Err() == nil {
			gc.UserLogin.Log.Warn().Err(err).Msg("Failed to look up GroupMe access token")
		}
		return
	} else if current == nil {
		gc.UserLogin.Log.Warn().Int("token_count", total).Strs("response_shape", responseShape).Msg("GroupMe access token list has no current token")
		return
	}
	evt := gc.UserLogin.Log.Info().Str("app_id", current.AppID).Int("token_count", total)
	if !current.CreatedAt.IsZero() {
		evt = evt.Time("created_at", current.CreatedAt).Dur("age", time.Since(current.CreatedAt))
	} else if len(current.CreatedAtShape) > 0 {
		evt = evt.Strs("created_at_shape", current.CreatedAtShape)
	}
	evt.Msg("GroupMe access token info")
}

func (gc *GMClient) syncRemoteProfile(ctx context.Context, me *groupme.User) {
	ghost, err := gc.Main.br.GetGhostByID(ctx, MakeUserID(me.ID))
	if err != nil {
		gc.UserLogin.Log.Err(err).Msg("Failed to get own GroupMe ghost")
		return
	}
	ghost.UpdateInfo(ctx, &bridgev2.UserInfo{Name: ptr.Ptr(me.Name), Avatar: gc.avatarIfSet(ctx, cmp.Or(me.ImageURL, me.AvatarURL))})
	profile := gc.UserLogin.RemoteProfile
	profile.Name, profile.Avatar = me.Name, ghost.AvatarMXC
	if gc.UserLogin.RemoteName == me.Name && gc.UserLogin.RemoteProfile == profile {
		return
	}
	gc.UserLogin.RemoteName, gc.UserLogin.RemoteProfile = me.Name, profile
	if err = gc.UserLogin.Save(ctx); err != nil {
		gc.UserLogin.Log.Err(err).Msg("Failed to save GroupMe account profile")
	}
}

func (gc *GMClient) disconnectLocked() {
	if gc.sessionCancel != nil {
		gc.sessionCancel()
	}
	gc.cancelHistoryWaits()
	if gc.sessionCancel != nil {
		<-gc.sessionDone
		gc.sessionCancel = nil
		gc.sessionDone = nil
	}
}

func (gc *GMClient) Disconnect() {
	gc.sessionMu.Lock()
	defer gc.sessionMu.Unlock()
	gc.disconnectLocked()
	if gc.activityHTTP != nil {
		gc.activityHTTP.CloseIdleConnections()
	}
	if gc.pushHTTP != nil {
		gc.pushHTTP.CloseIdleConnections()
	}
}

func (gc *GMClient) apiClient() *groupmeext.Client {
	if gc.tokenRejected.Load() {
		return nil
	}
	gc.clientMu.RLock()
	defer gc.clientMu.RUnlock()
	if gc.Client == nil || gc.Meta == nil || gc.Meta.Token == "" {
		return nil
	}
	return gc.Client
}

func (gc *GMClient) IsLoggedIn() bool {
	return gc.apiClient() != nil
}

func (gc *GMClient) LogoutRemote(ctx context.Context) {
	gc.sessionMu.Lock()
	defer gc.sessionMu.Unlock()
	gc.tokenRejected.Store(true)
	gc.disconnectLocked()
	gc.clientMu.Lock()
	if gc.Meta != nil {
		gc.Meta.Token = ""
	}
	gc.Client = nil
	gc.clientMu.Unlock()
}

func (gc *GMClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return string(userID) == gc.Meta.GMID
}

// portalKeyForGroup returns the portal key for a GroupMe group chat.
func (gc *GMClient) portalKeyForGroup(groupID groupme.ID) networkid.PortalKey {
	return networkid.PortalKey{
		ID:       MakeGroupPortalID(groupID),
		Receiver: gc.UserLogin.ID,
	}
}

// portalKeyForDM returns the portal key for a GroupMe direct message with
// the given other user.
func (gc *GMClient) portalKeyForDM(otherUserID groupme.ID) networkid.PortalKey {
	return networkid.PortalKey{
		ID:       MakeDMPortalID(otherUserID),
		Receiver: gc.UserLogin.ID,
	}
}

// portalKeyForMessage determines the portal key that an incoming push
// message belongs to. GroupMe group messages carry GroupID; direct messages
// only carry ConversationID/ChatID plus the sender/recipient user IDs.
func (gc *GMClient) portalKeyForMessage(msg *groupme.Message) networkid.PortalKey {
	if len(msg.GroupID) > 0 {
		return gc.portalKeyForGroup(msg.GroupID)
	}
	self := groupme.ID(gc.Meta.GMID)
	conversationID := msg.ConversationID
	if conversationID == "" {
		conversationID = msg.ChatID
	}
	if conversationID != "" {
		participants := strings.Split(string(conversationID), "+")
		if len(participants) == 2 && participants[0] != "" && participants[1] != "" {
			if participants[0] == string(self) {
				return gc.portalKeyForDM(groupme.ID(participants[1]))
			}
			if participants[1] == string(self) {
				return gc.portalKeyForDM(groupme.ID(participants[0]))
			}
		}
		return networkid.PortalKey{}
	}
	if msg.UserID == self && msg.RecipientID != "" {
		return gc.portalKeyForDM(msg.RecipientID)
	}
	if msg.RecipientID == self && msg.UserID != "" {
		return gc.portalKeyForDM(msg.UserID)
	}
	return networkid.PortalKey{}
}
