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

package groupmeext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"

	"github.com/beeper/groupme-lib"
)

// GroupMe uses the same Faye endpoint for WebSocket and HTTP transports.
var wsPushServer = "wss" + strings.TrimPrefix(groupme.PushServer, "https")

var pushEchoInterval, pushEchoTimeout = 2 * time.Minute, 30 * time.Second

const (
	metaHandshake   = "/meta/handshake"
	metaSubscribe   = "/meta/subscribe"
	metaUnsubscribe = "/meta/unsubscribe"
	metaConnect     = "/meta/connect"
)

// Bayeux field names match the native wire format.
type bayeuxMessage struct {
	ReqID                    string                 `json:"id,omitempty"`
	Chan                     string                 `json:"channel,omitempty"`
	Successful               bool                   `json:"successful,omitempty"`
	ClientID                 string                 `json:"clientId,omitempty"`
	SupportedConnectionTypes []string               `json:"supportedConnectionTypes,omitempty"`
	MsgData                  map[string]interface{} `json:"data,omitempty"`
	MsgAdvice                *bayeuxAdvice          `json:"advice,omitempty"`
	MsgError                 string                 `json:"error,omitempty"`
	MsgExt                   map[string]interface{} `json:"ext,omitempty"`
	ConnectionType           string                 `json:"connectionType,omitempty"`
	Subscription             string                 `json:"subscription,omitempty"`
	Version                  string                 `json:"version,omitempty"`
}

type bayeuxAdvice struct {
	Reconnect string  `json:"reconnect,omitempty"`
	Interval  float64 `json:"interval,omitempty"`
	Timeout   float64 `json:"timeout,omitempty"`
}

// Adapt native messages to the GroupMe library's push dispatcher.
func (m *bayeuxMessage) Channel() string { return m.Chan }
func (m *bayeuxMessage) Data() map[string]interface{} {
	return m.MsgData
}
func (m *bayeuxMessage) Ext() map[string]interface{} {
	if m.MsgExt == nil {
		m.MsgExt = map[string]interface{}{}
	}
	return m.MsgExt
}
func (m *bayeuxMessage) Error() string { return m.MsgError }

func IsRejected(err error) bool {
	var resp *bayeuxMessage
	return errors.As(err, &resp)
}

// WSFayeClient implements GroupMe's Bayeux protocol over WebSocket.
type WSFayeClient struct {
	// OnEvent handles native events absent from groupme-lib's dispatcher. Set
	// before Listen; returning true consumes the event after subscription gating.
	OnEvent func(context.Context, groupme.PushMessage) bool
	// EchoChannel gets a ping published to it periodically. GroupMe can stop
	// routing pushes to a connection while its socket and connects stay
	// healthy; a ping that doesn't echo back means that happened. Set before Listen.
	EchoChannel       string
	log               zerolog.Logger
	onSubscribed      func(ctx context.Context, channel string)
	onSubscribeFailed func(ctx context.Context, channel string, err error) bool
	onDisconnected    func(err error)

	mu          sync.Mutex
	conn        *websocket.Conn
	connCtx     context.Context
	connWorkers *sync.WaitGroup
	clientID    string
	subs        map[string]*pushSubscription
	echoes      chan string
	reconnect   chan error
	lastEcho    time.Time

	omitSubscribeTimestamp atomic.Bool

	pendingMu sync.Mutex
	pending   map[string]chan *bayeuxMessage

	nextID atomic.Int64
}

// Pushes that arrive before a channel is ready are held for the current connection.
type pushSubscription struct {
	messages    chan groupme.PushMessage
	token       string
	subscribing bool
	ready       bool
	requested   bool
	held        []*bayeuxMessage
	lastPush    time.Time
	subscribed  time.Time
	pushCounts  map[string]int
}

var _ groupme.FayeClient = (*WSFayeClient)(nil)

// NewWSFayeClient creates a websocket-based Faye/Bayeux client for GroupMe's
// push service. Call Listen (typically via
// groupme.PushSubscription.StartListening) to begin connecting.
//
// onSubscribed runs each time a channel is subscribed on a new connection.
// That channel's pushes are delivered only after it returns. onSubscribeFailed
// runs after each failed subscription attempt; returning true drops the channel
// instead of retrying it. onDisconnected
// runs each time a connection attempt fails or an established connection drops.
func NewWSFayeClient(
	logger zerolog.Logger,
	onSubscribed func(ctx context.Context, channel string),
	onSubscribeFailed func(ctx context.Context, channel string, err error) bool,
	onDisconnected func(err error),
) *WSFayeClient {
	return &WSFayeClient{
		log:               logger.With().Str("component", "WSFayeClient").Logger(),
		onSubscribed:      onSubscribed,
		onSubscribeFailed: onSubscribeFailed,
		onDisconnected:    onDisconnected,
		subs:              map[string]*pushSubscription{},
	}
}

func (c *WSFayeClient) nextRequestID() string {
	return strconv.FormatInt(c.nextID.Add(1), 10)
}

func (c *WSFayeClient) registerPending(id string) chan *bayeuxMessage {
	ch := make(chan *bayeuxMessage, 1)
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pending = map[string]chan *bayeuxMessage{}
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()
	return ch
}

func (c *WSFayeClient) unregisterPending(id string) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

func (c *WSFayeClient) takePending(id string) (chan *bayeuxMessage, bool) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	return ch, ok
}

func (c *WSFayeClient) getClientID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clientID
}

// Bayeux sends even a single message in a JSON array.
func (c *WSFayeClient) writeMessage(ctx context.Context, conn *websocket.Conn, msg *bayeuxMessage) error {
	return wsjson.Write(ctx, conn, []*bayeuxMessage{msg})
}

func decodeBayeuxFrame(raw []byte) ([]*bayeuxMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var arr []*bayeuxMessage
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, err
		}
		return arr, nil
	}
	var single bayeuxMessage
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, err
	}
	return []*bayeuxMessage{&single}, nil
}

// Route replies by request ID, and push events by subscription channel.
func (c *WSFayeClient) handleIncoming(ctx context.Context, m *bayeuxMessage) {
	if m == nil || c.takeEcho(m) {
		return
	}
	if m.ReqID != "" {
		if ch, ok := c.takePending(m.ReqID); ok {
			ch <- m
			return
		}
	}

	c.mu.Lock()
	sub, ok := c.subs[m.Chan]
	if ok {
		pushType, _ := m.MsgData["type"].(string)
		if pushType != "ping" {
			sub.lastPush = time.Now()
		}
		if sub.pushCounts == nil {
			sub.pushCounts = map[string]int{}
		}
		sub.pushCounts[pushType]++
	}
	held := ok && !sub.ready
	if held {
		sub.held = append(sub.held, m)
	}
	c.mu.Unlock()
	if !ok {
		if m.Chan != "" && m.Chan != metaConnect {
			evt := c.log.Debug().Str("channel", m.Chan)
			if len(m.MsgData) > 0 {
				evt = evt.Strs("data_keys", shape.Keys(m.MsgData))
			}
			if len(m.MsgExt) > 0 {
				evt = evt.Strs("ext_keys", shape.Keys(m.MsgExt))
			}
			evt.Msg("No subscriber for GroupMe push channel")
		}
		return
	}
	if held {
		return
	}
	c.deliver(ctx, sub, m)
}

type ChannelStatus struct {
	Ready          bool
	Held           int
	LastPush       time.Time
	Subscribed     time.Time
	PushCounts     map[string]int
	LastEcho       time.Time
	SendsTimestamp bool
}

func (c *WSFayeClient) ChannelStatus(channel string) ChannelStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := ChannelStatus{LastEcho: c.lastEcho, SendsTimestamp: !c.omitSubscribeTimestamp.Load()}
	if sub := c.subs[channel]; sub != nil {
		status.Ready, status.Held, status.LastPush, status.Subscribed = sub.ready, len(sub.held), sub.lastPush, sub.subscribed
		status.PushCounts = maps.Clone(sub.pushCounts)
	}
	return status
}

func (c *WSFayeClient) SetSubscribeTimestamp(send bool) {
	c.omitSubscribeTimestamp.Store(!send)
}

func logReply(e *zerolog.Event, resp *bayeuxMessage) *zerolog.Event {
	e = e.Strs("ext_keys", shape.Keys(resp.MsgExt)).Str("error", resp.MsgError)
	if resp.MsgAdvice != nil {
		e = e.Str("advice_reconnect", resp.MsgAdvice.Reconnect).
			Float64("advice_interval", resp.MsgAdvice.Interval).
			Float64("advice_timeout", resp.MsgAdvice.Timeout)
	}
	return e
}

func logRejectedReply(e *zerolog.Event, err error) *zerolog.Event {
	var resp *bayeuxMessage
	if !errors.As(err, &resp) {
		return e
	}
	if len(resp.MsgExt) > 0 {
		e = e.Strs("ext_keys", shape.Keys(resp.MsgExt))
	}
	if len(resp.MsgData) > 0 {
		e = e.Strs("data_keys", shape.Keys(resp.MsgData))
	}
	if resp.MsgAdvice != nil {
		e = e.Str("advice_reconnect", resp.MsgAdvice.Reconnect).
			Float64("advice_interval", resp.MsgAdvice.Interval).
			Float64("advice_timeout", resp.MsgAdvice.Timeout)
	}
	return e
}

func (c *WSFayeClient) deliver(ctx context.Context, sub *pushSubscription, m *bayeuxMessage) {
	if c.OnEvent != nil && c.OnEvent(ctx, m) {
		return
	}
	select {
	case sub.messages <- m:
	case <-ctx.Done():
	}
}

// Native typing is a five-second pulse, with no separate stop publication.
func (c *WSFayeClient) SendTyping(ctx context.Context, channel, token, userID string) error {
	c.mu.Lock()
	conn, clientID := c.conn, c.clientID
	c.mu.Unlock()
	if conn == nil || clientID == "" {
		return fmt.Errorf("GroupMe push is disconnected")
	}
	_, err := c.request(ctx, conn, &bayeuxMessage{
		Chan: channel, ClientID: clientID,
		MsgData: map[string]interface{}{"type": "typing", "user_id": userID, "started": time.Now().UnixMilli()},
		MsgExt:  map[string]interface{}{"access_token": token},
	})
	return err
}

func (c *WSFayeClient) readLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		msgs, err := decodeBayeuxFrame(raw)
		if err != nil {
			c.log.Warn().Err(err).Strs("frame_shape", shape.JSON(raw, 4)).Msg("Failed to decode Bayeux frame from GroupMe push websocket")
			continue
		}
		for _, m := range msgs {
			c.handleIncoming(ctx, m)
		}
	}
}

// Every reply except /meta/connect arrives promptly.
func (c *WSFayeClient) request(ctx context.Context, conn *websocket.Conn, msg *bayeuxMessage) (*bayeuxMessage, error) {
	msg.ReqID = c.nextRequestID()
	respCh := c.registerPending(msg.ReqID)

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if err := c.writeMessage(ctx, conn, msg); err != nil {
		c.unregisterPending(msg.ReqID)
		return nil, fmt.Errorf("sending %s: %w", msg.Chan, err)
	}

	select {
	case resp := <-respCh:
		if !resp.Successful {
			return nil, fmt.Errorf("%s rejected: %w", msg.Chan, resp)
		}
		return resp, nil
	case <-ctx.Done():
		c.unregisterPending(msg.ReqID)
		return nil, fmt.Errorf("%s timed out: %w", msg.Chan, ctx.Err())
	}
}

// The native handshake must advertise the WebSocket connection type.
func (c *WSFayeClient) handshake(ctx context.Context, conn *websocket.Conn) error {
	resp, err := c.request(ctx, conn, &bayeuxMessage{
		Chan:                     metaHandshake,
		Version:                  "1.0",
		SupportedConnectionTypes: []string{"websocket"},
	})
	if err != nil {
		return err
	}
	logReply(c.log.Debug(), resp).
		Strs("connection_types", resp.SupportedConnectionTypes).
		Msg("GroupMe push handshake succeeded")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clientID = resp.ClientID
	for channel := range c.subs {
		c.subscribeLocked(channel)
	}
	return nil
}

// Starts the channel's subscription on the current connection, if there is one.
func (c *WSFayeClient) subscribeLocked(channel string) {
	sub := c.subs[channel]
	if c.clientID == "" || sub.subscribing {
		return
	}
	sub.subscribing, sub.pushCounts = true, nil
	ctx, conn, clientID, workers := c.connCtx, c.conn, c.clientID, c.connWorkers
	workers.Add(1)
	go func() {
		defer workers.Done()
		c.subscribe(ctx, conn, clientID, channel, sub)
	}()
}

func (c *WSFayeClient) isCurrent(conn *websocket.Conn, channel string, sub *pushSubscription) bool {
	return c.conn == conn && c.subs[channel] == sub
}

const (
	subscribeRetryMin = 2 * time.Second
	subscribeRetryMax = 60 * time.Second
)

func (c *WSFayeClient) subscribe(ctx context.Context, conn *websocket.Conn, clientID, channel string, sub *pushSubscription) {
	for delay := subscribeRetryMin; ; delay = min(delay*2, subscribeRetryMax) {
		msg := &bayeuxMessage{Chan: metaSubscribe, ClientID: clientID, Subscription: channel}
		msg.Ext()["access_token"] = sub.token
		sendTimestamp := !c.omitSubscribeTimestamp.Load()
		if sendTimestamp {
			msg.Ext()["timestamp"] = time.Now().Unix()
		}
		resp, err := c.request(ctx, conn, msg)
		if err == nil {
			logReply(c.log.Debug(), resp).
				Str("channel", channel).
				Bool("sent_timestamp", sendTimestamp).
				Msg("Subscribed to GroupMe push channel")
			break
		}
		c.mu.Lock()
		current := c.isCurrent(conn, channel, sub)
		sub.requested = false
		c.mu.Unlock()
		if ctx.Err() != nil || !current {
			return
		}
		if !sendTimestamp && IsRejected(err) {
			c.SetSubscribeTimestamp(true)
			logRejectedReply(c.log.Warn().Err(err).Str("channel", channel), err).Msg("GroupMe rejected push subscribe without timestamp, retrying with it")
			continue
		}
		if c.onSubscribeFailed != nil && c.onSubscribeFailed(ctx, channel, err) {
			c.mu.Lock()
			current = c.isCurrent(conn, channel, sub)
			drop := current && !sub.requested
			if drop {
				delete(c.subs, channel)
			}
			c.mu.Unlock()
			if !current {
				return
			} else if drop {
				logRejectedReply(c.log.Warn().Err(err).Str("channel", channel), err).Msg("Dropping rejected GroupMe push channel")
				return
			}
		}
		wait := delay/2 + rand.N(delay/2)
		logRejectedReply(c.log.Warn().Err(err).Str("channel", channel).Dur("retry_in", wait), err).Msg("Failed to subscribe to GroupMe push channel, retrying")
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
	c.mu.Lock()
	if c.isCurrent(conn, channel, sub) {
		sub.subscribed = time.Now()
	}
	c.mu.Unlock()

	if c.onSubscribed != nil {
		c.onSubscribed(ctx, channel)
	}

	// Handlers may subscribe to a newly discovered chat while consuming these
	// frames. Never hold the subscription mutex while waiting for that consumer.
	// Keep new arrivals held until every earlier batch has been delivered.
	for {
		c.mu.Lock()
		if !c.isCurrent(conn, channel, sub) || ctx.Err() != nil {
			c.mu.Unlock()
			return
		}
		batch := sub.held
		sub.held = nil
		if len(batch) == 0 {
			sub.ready = true
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		for _, m := range batch {
			c.deliver(ctx, sub, m)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// Bayeux requires a continuous /meta/connect cycle alongside push delivery.
func (c *WSFayeClient) connectLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		id := c.nextRequestID()
		msg := &bayeuxMessage{
			ReqID:          id,
			Chan:           metaConnect,
			ClientID:       c.getClientID(),
			ConnectionType: "websocket",
		}
		respCh := c.registerPending(id)

		// Only bound the send: GroupMe holds healthy /meta/connect requests
		// open indefinitely. WebSocket pings detect transport failures.
		sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := c.writeMessage(sendCtx, conn, msg)
		cancel()
		if err != nil {
			c.unregisterPending(id)
			return fmt.Errorf("sending connect: %w", err)
		}

		select {
		case resp := <-respCh:
			if resp.MsgAdvice != nil {
				switch resp.MsgAdvice.Reconnect {
				case "none":
					return fmt.Errorf("server advised not to reconnect")
				case "handshake":
					return fmt.Errorf("server advised re-handshake")
				case "", "retry":
				default:
					c.log.Warn().Str("advice_reconnect", resp.MsgAdvice.Reconnect).Strs("ext_keys", shape.Keys(resp.MsgExt)).Msg("Unknown GroupMe push reconnect advice")
				}
			}
			if !resp.Successful {
				evt := logReply(c.log.Warn(), resp)
				if len(resp.MsgData) > 0 {
					evt = evt.Strs("data_keys", shape.Keys(resp.MsgData))
				}
				evt.Msg("GroupMe push connect was not successful")
			}
		case <-ctx.Done():
			c.unregisterPending(id)
			return ctx.Err()
		}
	}
}

// Other connections' pings pass through to groupme-lib, which ignores them.
func (c *WSFayeClient) takeEcho(m *bayeuxMessage) bool {
	id, _ := m.MsgData["ping_id"].(string)
	if id == "" || m.Chan != c.EchoChannel {
		return false
	}
	c.mu.Lock()
	echoes, own := c.echoes, c.clientID != "" && strings.HasPrefix(id, c.clientID+":")
	if own {
		c.lastEcho = time.Now()
	}
	c.mu.Unlock()
	if !own {
		return false
	}
	select {
	case echoes <- id:
	default:
	}
	return true
}

func (c *WSFayeClient) echoLoop(ctx context.Context, conn *websocket.Conn, echoes <-chan string) error {
	if c.EchoChannel == "" {
		<-ctx.Done()
		return ctx.Err()
	}
	ticker := time.NewTicker(pushEchoInterval)
	defer ticker.Stop()
	sent := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		c.mu.Lock()
		sub, clientID := c.subs[c.EchoChannel], c.clientID
		ready := sub != nil && sub.ready
		c.mu.Unlock()
		if !ready {
			continue
		}
		sent++
		id := fmt.Sprintf("%s:%d", clientID, sent)
		_, err := c.request(ctx, conn, &bayeuxMessage{
			Chan: c.EchoChannel, ClientID: clientID,
			MsgData: map[string]interface{}{"type": "ping", "ping_id": id},
			MsgExt:  map[string]interface{}{"access_token": sub.token},
		})
		if err != nil {
			return fmt.Errorf("publishing ping: %w", err)
		}
		timeout := time.After(pushEchoTimeout)
		for echoed := false; !echoed; {
			select {
			case got := <-echoes:
				echoed = got == id
			case <-timeout:
				return fmt.Errorf("ping %s was not echoed within %s", id, pushEchoTimeout)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// Check transport liveness independently of Bayeux message traffic.
func (c *WSFayeClient) pingLoop(ctx context.Context, conn *websocket.Conn) error {
	const interval = 30 * time.Second
	const pingTimeout = 10 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return fmt.Errorf("websocket ping failed: %w", err)
			}
		}
	}
}

// Run one native connection and join its workers before reconnecting.
// A successful handshake lets Listen reset the reconnect backoff.
func (c *WSFayeClient) connectAndRun(ctx context.Context) (handshook bool, err error) {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, wsPushServer, nil)
	cancel()
	if err != nil {
		return false, fmt.Errorf("dialing %s: %w", wsPushServer, err)
	}
	conn.SetReadLimit(1 << 20) // 1MiB; Bayeux/GroupMe push frames are small JSON

	runCtx, cancelRun := context.WithCancel(ctx)
	var workers sync.WaitGroup
	echoes := make(chan string, 1)
	reconnect := make(chan error, 1)

	c.mu.Lock()
	c.conn, c.connCtx, c.connWorkers, c.clientID, c.echoes, c.reconnect = conn, runCtx, &workers, "", echoes, reconnect
	c.mu.Unlock()
	defer func() {
		cancelRun()
		c.mu.Lock()
		c.conn, c.clientID, c.reconnect = nil, "", nil
		for _, sub := range c.subs {
			sub.subscribing, sub.ready, sub.held = false, false, nil
		}
		c.mu.Unlock()
		conn.CloseNow()
		workers.Wait()
	}()

	readErrCh := make(chan error, 1)
	workers.Add(1)
	go func() { defer workers.Done(); readErrCh <- c.readLoop(runCtx, conn) }()

	if err := c.handshake(runCtx, conn); err != nil {
		return false, fmt.Errorf("handshake: %w", err)
	}
	c.log.Info().Str("client_id", c.getClientID()).Msg("GroupMe push websocket handshake succeeded")

	connectErrCh := make(chan error, 1)
	workers.Add(1)
	go func() { defer workers.Done(); connectErrCh <- c.connectLoop(runCtx, conn) }()

	pingErrCh := make(chan error, 1)
	workers.Add(1)
	go func() { defer workers.Done(); pingErrCh <- c.pingLoop(runCtx, conn) }()

	echoErrCh := make(chan error, 1)
	workers.Add(1)
	go func() { defer workers.Done(); echoErrCh <- c.echoLoop(runCtx, conn, echoes) }()

	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case err := <-readErrCh:
		return true, fmt.Errorf("read loop: %w", err)
	case err := <-connectErrCh:
		return true, fmt.Errorf("connect loop: %w", err)
	case err := <-pingErrCh:
		return true, fmt.Errorf("ping loop: %w", err)
	case err := <-echoErrCh:
		return true, fmt.Errorf("echo loop: %w", err)
	case err := <-reconnect:
		return true, err
	}
}

// Reconnect drops the current connection so Listen opens a new one.
func (c *WSFayeClient) Reconnect(reason error) {
	c.mu.Lock()
	reconnect := c.reconnect
	c.mu.Unlock()
	if reconnect == nil {
		return
	}
	select {
	case reconnect <- reason:
	default:
	}
}

func (c *WSFayeClient) Listen(ctx context.Context) {
	backoff := time.Second
	const maxBackoff = 60 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		handshook, err := c.connectAndRun(ctx)
		if ctx.Err() != nil {
			return
		}
		if handshook {
			// Reset backoff after an established connection drops.
			backoff = time.Second
		}
		c.log.Warn().Err(err).Dur("retry_in", backoff).Msg("GroupMe push websocket disconnected, reconnecting")
		if c.onDisconnected != nil {
			c.onDisconnected(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *WSFayeClient) Subscribe(channel, token string, msgChannel chan groupme.PushMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Inventory and message discovery can name the same chat repeatedly. Keep
	// its pending frames and readiness instead of starting another subscription.
	if sub := c.subs[channel]; sub != nil && sub.token == token && sub.messages == msgChannel {
		sub.requested = true
		return
	}
	c.subs[channel] = &pushSubscription{messages: msgChannel, token: token}
	c.subscribeLocked(channel)
}

func (c *WSFayeClient) Unsubscribe(ctx context.Context, channel string) error {
	c.mu.Lock()
	sub, ok := c.subs[channel]
	delete(c.subs, channel)
	conn, clientID := c.conn, c.clientID
	subscribed := ok && sub.subscribing
	c.mu.Unlock()
	if !subscribed || clientID == "" {
		return nil
	}
	_, err := c.request(ctx, conn, &bayeuxMessage{Chan: metaUnsubscribe, ClientID: clientID, Subscription: channel})
	return err
}
