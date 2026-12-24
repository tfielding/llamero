// Package meshcore is the MeshCore transport: direct messages over a LoRa mesh, through a
// MeshCore companion node reached over TCP. That's a node with WiFi companion firmware, or (to
// share the node with other programs, such as Home Assistant) meshcore-proxy in front of it.
// It works without the internet, so the bot can still be reached when Signal and Telegram can't.
//
// A mesh message carries about 130 bytes of plain text, so replies are turned into plain text and
// split into a few numbered parts at most (see Limits, which also tells the model). There are no
// pictures, typing indicators or reactions. Channel messages are ignored: the bot answers only
// direct messages, like on the other transports.
package meshcore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/tfielding/llamero/internal/mask"
	"github.com/tfielding/llamero/internal/transport"
)

// Prefix is what MeshCore people's ids start with in the core: "mesh:" and the first 6 bytes of
// their node's public key in hex, like "mesh:a1b2c3d4e5f6".
const Prefix = "mesh"

// DefaultMaxParts is how many messages one reply may take, by default.
const DefaultMaxParts = 5

const (
	appName       = "llamero"
	dialTimeout   = 10 * time.Second
	replyTimeout  = 15 * time.Second // for the node (or the proxy) to answer a command
	syncEvery     = 5 * time.Minute  // look for messages even without a push, in case one was missed
	maxSync       = 50               // messages fetched per sync at most
	sendAttempts  = 4                // tries per part before giving up on its delivery ack
	routeAttempts = 2                // of those, tries on a known route before flooding instead
	maxAckWait    = time.Minute
	dedupFor      = 10 * time.Minute // a message seen again this soon (a retry) isn't answered twice
	maxBackoff    = time.Minute
	stableSession = time.Minute // a session that lasted this long resets the reconnect backoff
)

// minAckWait is the least time given for a delivery ack (tests shorten it).
var minAckWait = 5 * time.Second

// ErrNotConnected is returned by Send while there's no connection to the node.
var ErrNotConnected = errors.New("not connected to the MeshCore node")

// Client is the MeshCore transport, for one node (or proxy) at addr.
type Client struct {
	addr     string // host:port
	maxParts int
	dial     func(ctx context.Context, addr string) (net.Conn, error)
	now      func() time.Time

	mu        sync.Mutex
	connected bool
	since     time.Time
	lastErr   error
	sess      *session
	seen      map[string]time.Time // recent messages, to answer each once
	keys      map[string][]byte    // contacts' full public keys, by hex prefix

	sendMu sync.Mutex // one reply goes out at a time: parts stay in order and airtime is shared fairly
}

// New returns a client for the node (or meshcore-proxy) at addr, host:port. Replies take at
// most maxParts messages (DefaultMaxParts if 0).
func New(addr string, maxParts int) *Client {
	if maxParts <= 0 {
		maxParts = DefaultMaxParts
	}
	d := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	return &Client{addr: addr, maxParts: maxParts, dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp", addr)
	}, now: time.Now, seen: map[string]time.Time{}, keys: map[string][]byte{}}
}

// Status reports whether the node is connected, since when, and why it last failed.
func (c *Client) Status() (connected bool, since time.Time, lastErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected, c.since, c.lastErr
}

func (c *Client) setSession(s *session, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s != nil && !c.connected {
		c.since = c.now()
	}
	c.sess, c.connected, c.lastErr = s, s != nil, err
}

func (c *Client) session() *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess
}

// Limits are what a mesh message can carry: about one message of plain text, no pictures.
func (c *Client) Limits(string) transport.Limits {
	return transport.Limits{MaxChars: MaxPartBytes, PlainText: true, NoImages: true}
}

// Fits reports whether Send would send text (not Markdown) whole, without cutting it.
func (c *Client) Fits(_, text string) bool {
	_, wasCut := split(compact(text), "", MaxPartBytes, c.maxParts)
	return !wasCut
}

// Listen connects to the node and calls handle for every direct text message it receives, until
// ctx is cancelled. A lost or failed connection is retried with backoff for as long as it takes:
// the node may be off or out of reach for a while, which mustn't stop the other transports.
func (c *Client) Listen(ctx context.Context, handle func(context.Context, transport.Message)) error {
	backoff := time.Second
	for {
		start := c.now()
		err := c.run(ctx, handle)
		if ctx.Err() != nil {
			c.setSession(nil, ctx.Err())
			return ctx.Err()
		}
		c.setSession(nil, err)
		if c.now().Sub(start) >= stableSession {
			backoff = time.Second
		}
		slog.Warn("meshcore connection lost, retrying", "addr", c.addr, "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// run is one session: connect, introduce ourselves, then fetch messages whenever the node says
// some are waiting, until the connection fails or ctx ends.
func (c *Client) run(ctx context.Context, handle func(context.Context, transport.Message)) error {
	conn, err := c.dial(ctx, c.addr)
	if err != nil {
		return err
	}
	s := newSession(conn)
	defer s.close()
	go s.read()

	reply, err := s.command(ctx, appStart(appName))
	if err != nil {
		return fmt.Errorf("app start: %w", err)
	}
	self, err := parseSelfInfo(reply)
	if err != nil {
		return err
	}
	// Protocol version 3 gets message frames with signal strength; older firmware answers with
	// an error, and its messages come in the older frames, which are understood too.
	if _, err := s.command(ctx, []byte{cmdDeviceQuery, appProtocolVer}); err != nil {
		return fmt.Errorf("device query: %w", err)
	}
	c.setSession(s, nil)
	slog.Info("connected to meshcore", "addr", c.addr, "node", self.Name, "key", mask.Mask(self.PublicKey))

	tick := time.NewTicker(syncEvery)
	defer tick.Stop()
	for {
		if err := c.sync(ctx, s, handle); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return s.err()
		case <-s.waiting:
		case <-tick.C:
		}
	}
}

// sync fetches the messages waiting on the node and hands the direct text messages to handle.
func (c *Client) sync(ctx context.Context, s *session, handle func(context.Context, transport.Message)) error {
	for range maxSync {
		reply, err := s.command(ctx, []byte{cmdSyncNextMsg})
		if err != nil {
			return fmt.Errorf("sync: %w", err)
		}
		if code(reply) == respNoMoreMsgs {
			return nil
		}
		m, ok, err := parseMessage(reply)
		switch {
		case err != nil:
			slog.Warn("meshcore: unreadable message, skipped", "err", err)
			continue
		case !ok: // a channel message
			continue
		case m.TxtType != txtTypePlain:
			slog.Debug("meshcore: skipped non-text message", "from", mask.Mask(m.Sender), "type", m.TxtType)
			continue
		case !c.first(m):
			slog.Debug("meshcore: skipped repeated message", "from", mask.Mask(m.Sender))
			continue
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		handle(ctx, transport.Message{Sender: m.Sender, Text: text})
	}
	return nil
}

// first reports whether m hasn't been seen recently, and remembers it. A sender that retries a
// message it got no ack for sends it again with the same timestamp.
func (c *Client) first(m directMsg) bool {
	key := fmt.Sprintf("%s/%d/%s", m.Sender, m.Timestamp, m.Text)
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, t := range c.seen {
		if now.Sub(t) > dedupFor {
			delete(c.seen, k)
		}
	}
	if _, ok := c.seen[key]; ok {
		return false
	}
	c.seen[key] = now
	return true
}

// Send sends text to recipient (the hex public key prefix of their node), as plain text split
// into at most maxParts messages. Each part waits for its delivery ack, and is tried again
// without one; a part that's never acked ends the reply with an error. Attachments can't be
// sent: a line says how many were left out.
func (c *Client) Send(ctx context.Context, recipient, text string, markdown bool, attachments []transport.Attachment) error {
	dst, err := hex.DecodeString(recipient)
	if err != nil || len(dst) != pubKeyPrefixLen {
		return fmt.Errorf("meshcore: %s is not a node key prefix (12 hex digits)", mask.Mask(recipient))
	}
	if markdown {
		text = plain(text)
	} else {
		text = compact(text)
	}
	note := ""
	if n := len(attachments); n == 1 {
		note = "(1 picture not sent over the mesh)"
	} else if n > 1 {
		note = fmt.Sprintf("(%d pictures not sent over the mesh)", n)
	}
	parts, wasCut := split(text, note, MaxPartBytes, c.maxParts)
	if wasCut {
		slog.Info("meshcore: reply cut to fit", "to", mask.Mask(recipient), "bytes", len(text), "parts", len(parts))
	}
	if len(parts) == 0 {
		return nil
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	for i, part := range parts {
		s := c.session()
		if s == nil {
			return ErrNotConnected
		}
		if err := c.sendPart(ctx, s, dst, part); err != nil {
			if len(parts) > 1 {
				return fmt.Errorf("meshcore: part %d of %d to %s: %w", i+1, len(parts), mask.Mask(recipient), err)
			}
			return fmt.Errorf("meshcore: to %s: %w", mask.Mask(recipient), err)
		}
	}
	return nil
}

// sendPart sends one message and waits for its delivery ack, trying again (same timestamp, next
// attempt number, so the recipient can tell it's a retry) when none comes. The node keeps using
// the route it knows even when it stopped working (someone moved, a repeater went away), so after
// routeAttempts tries on it the route is dropped: the next try is flooded, which finds a new one.
func (c *Client) sendPart(ctx context.Context, s *session, dst []byte, text string) error {
	ts := uint32(c.now().Unix())
	var lastErr error
	for attempt := range sendAttempts {
		reply, err := s.command(ctx, sendTxt(dst, text, byte(attempt), ts))
		if err != nil {
			return err
		}
		sent, err := parseMsgSent(reply)
		if err != nil {
			return err // refused by the node (e.g. not a contact): trying again won't help
		}
		wait := time.Duration(sent.TimeoutMS) * time.Millisecond * 6 / 5
		wait = min(max(wait, minAckWait), maxAckWait)
		if s.waitAck(ctx, sent.Ack, wait) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = fmt.Errorf("no delivery ack after %d tries (is the recipient's node in range?)", attempt+1)
		if attempt+1 < sendAttempts {
			slog.Info("meshcore: no delivery ack, trying again", "attempt", attempt+1, "flood", sent.Flood)
		}
		if attempt+1 == routeAttempts && !sent.Flood {
			if err := c.dropRoute(ctx, s, dst); err != nil {
				slog.Warn("meshcore: couldn't drop the route that isn't working", "to", mask.Mask(hex.EncodeToString(dst)), "err", err)
			} else {
				slog.Info("meshcore: dropped the route that isn't working, flooding instead", "to", mask.Mask(hex.EncodeToString(dst)))
			}
		}
	}
	return lastErr
}

// dropRoute has the node forget its route to the contact whose public key starts with dst.
func (c *Client) dropRoute(ctx context.Context, s *session, dst []byte) error {
	key, err := c.contactKey(ctx, s, dst)
	if err != nil {
		return err
	}
	reply, err := s.command(ctx, resetPath(key))
	if err != nil {
		return err
	}
	if code(reply) != respOK {
		return fmt.Errorf("unexpected answer to reset path (code 0x%02x)", code(reply))
	}
	return nil
}

// contactKey is the full public key starting with dst, from the node's contacts: unlike sending,
// resetting a route needs all of it.
func (c *Client) contactKey(ctx context.Context, s *session, dst []byte) ([]byte, error) {
	prefix := hex.EncodeToString(dst)
	c.mu.Lock()
	key := c.keys[prefix]
	c.mu.Unlock()
	if key != nil {
		return key, nil
	}
	err := s.commandEach(ctx, []byte{cmdGetContacts}, func(p []byte) (bool, error) {
		switch code(p) {
		case respContactsStart:
			return false, nil
		case respContact:
			if len(p) >= 1+pubKeyLen && bytes.HasPrefix(p[1:], dst) {
				key = bytes.Clone(p[1 : 1+pubKeyLen])
			}
			return false, nil
		case respContactsEnd:
			return true, nil
		}
		return true, fmt.Errorf("unexpected answer to get contacts (code 0x%02x)", code(p))
	})
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, errors.New("not in the node's contacts")
	}
	c.mu.Lock()
	c.keys[prefix] = key
	c.mu.Unlock()
	return key, nil
}

// Typing does nothing: MeshCore has no typing indicator.
func (c *Client) Typing(context.Context, string, bool) error { return nil }

// React does nothing: MeshCore has no reactions.
func (c *Client) React(context.Context, string, int64, string, bool) error { return nil }

// Attachment fails: messages over the mesh carry no files.
func (c *Client) Attachment(context.Context, string) ([]byte, error) {
	return nil, errors.New("meshcore messages carry no files")
}

// session is one connection to the node.
type session struct {
	conn net.Conn
	r    *bufio.Reader

	wmu     sync.Mutex  // one frame written at a time
	cmd     sync.Mutex  // one command in flight at a time: answers carry no id
	replies chan []byte // answers to commands (codes below 0x80)
	waiting chan struct{}
	done    chan struct{} // closed when reading stops

	mu      sync.Mutex
	readErr error
	acks    map[[4]byte]chan struct{} // sent messages waiting for their ack
	early   map[[4]byte]time.Time     // acks that came before anyone waited for them
}

func newSession(conn net.Conn) *session {
	return &session{conn: conn, r: bufio.NewReader(conn),
		replies: make(chan []byte, 1024), // room for a long contact list
		waiting: make(chan struct{}, 1), done: make(chan struct{}),
		acks: map[[4]byte]chan struct{}{}, early: map[[4]byte]time.Time{}}
}

func (s *session) close() {
	s.conn.Close()
	<-s.done
}

func (s *session) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readErr
}

// read reads frames until the connection fails: pushes are handled here, answers go to replies.
func (s *session) read() {
	defer close(s.done)
	for {
		p, err := readFrame(s.r)
		if err != nil {
			s.mu.Lock()
			s.readErr = err
			s.mu.Unlock()
			return
		}
		switch c := code(p); {
		case c == pushMsgsWaiting:
			select {
			case s.waiting <- struct{}{}:
			default: // a sync is already due
			}
		case c == pushAck:
			if ack, ok := parseAck(p); ok {
				s.acked(ack)
			}
		case c >= pushMin: // adverts, path updates, logs: not needed here
		default:
			select {
			case s.replies <- p:
			default:
				slog.Debug("meshcore: dropped an answer nobody asked for", "code", c)
			}
		}
	}
}

// command sends payload and returns the answer.
func (s *session) command(ctx context.Context, payload []byte) (reply []byte, err error) {
	err = s.commandEach(ctx, payload, func(p []byte) (bool, error) {
		reply = p
		return true, nil
	})
	return reply, err
}

// commandEach sends payload and calls each for every frame of the answer, until it reports that
// was the last one or returns an error. No other command is sent meanwhile.
func (s *session) commandEach(ctx context.Context, payload []byte, each func([]byte) (last bool, err error)) error {
	s.cmd.Lock()
	defer s.cmd.Unlock()
	for len(s.replies) > 0 { // stale answers (to a command that timed out) would be taken for this one's
		<-s.replies
	}
	s.wmu.Lock()
	s.conn.SetWriteDeadline(time.Now().Add(replyTimeout))
	err := writeFrame(s.conn, payload)
	s.wmu.Unlock()
	if err != nil {
		return err
	}
	t := time.NewTimer(replyTimeout)
	defer t.Stop()
	for {
		select {
		case p := <-s.replies:
			if last, err := each(p); last || err != nil {
				return err
			}
			t.Reset(replyTimeout)
		case <-s.done:
			if err := s.err(); err != nil {
				return err
			}
			return errors.New("connection closed")
		case <-t.C:
			return errors.New("the node didn't answer (is it on, and connected to the proxy?)")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitAck waits up to d for the ack of a sent message.
func (s *session) waitAck(ctx context.Context, ack [4]byte, d time.Duration) bool {
	s.mu.Lock()
	if _, ok := s.early[ack]; ok {
		delete(s.early, ack)
		s.mu.Unlock()
		return true
	}
	ch := make(chan struct{})
	s.acks[ack] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.acks, ack)
		s.mu.Unlock()
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
	case <-s.done:
	case <-ctx.Done():
	}
	return false
}

// acked records an ack: it ends the wait for it, or is kept for a wait that starts just after.
func (s *session) acked(ack [4]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.acks[ack]; ok {
		delete(s.acks, ack)
		close(ch)
		return
	}
	now := time.Now()
	for k, t := range s.early {
		if now.Sub(t) > maxAckWait {
			delete(s.early, k)
		}
	}
	s.early[ack] = now
}
