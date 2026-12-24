package meshcore

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tfielding/llamero/internal/transport"
)

func init() { minAckWait = 200 * time.Millisecond }

// fakeNode is a companion node (or meshcore-proxy) on a local port, speaking the frames the
// client uses.
type fakeNode struct {
	t  *testing.T
	ln net.Listener

	mu        sync.Mutex
	conn      net.Conn
	queue     [][]byte // message frames waiting for sync
	sent      [][]byte // SEND_TXT_MSG payloads received
	dropAcks  int      // acks not sent for this many sends
	refuse    byte     // answer sends with this error code (0 = don't)
	contacts  [][]byte // public keys the node knows
	deadRoute bool     // it has a route that doesn't work: no acks until it's reset
	resets    [][]byte // public keys whose route was reset
	nextAck   uint32
	connects  int
	commandsN int
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &fakeNode{t: t, ln: ln, nextAck: 0x01020304}
	go n.serve()
	t.Cleanup(func() { ln.Close(); n.dropConn() })
	return n
}

func (n *fakeNode) addr() string { return n.ln.Addr().String() }

func (n *fakeNode) serve() {
	for {
		conn, err := n.ln.Accept()
		if err != nil {
			return
		}
		n.mu.Lock()
		n.conn = conn
		n.connects++
		n.mu.Unlock()
		go n.handle(conn)
	}
}

func (n *fakeNode) dropConn() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.conn != nil {
		n.conn.Close()
	}
}

func (n *fakeNode) write(conn net.Conn, p []byte) {
	buf := []byte{'>', 0, 0}
	binary.LittleEndian.PutUint16(buf[1:], uint16(len(p)))
	conn.Write(append(buf, p...))
}

// push sends a push frame on the current connection.
func (n *fakeNode) push(p []byte) {
	n.mu.Lock()
	conn := n.conn
	n.mu.Unlock()
	n.write(conn, p)
}

func (n *fakeNode) handle(conn net.Conn) {
	r := bufio.NewReader(conn)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return
		}
		if b != '<' {
			n.t.Errorf("frame starts with %q, want '<'", b)
			return
		}
		var size [2]byte
		if _, err := ioReadFull(r, size[:]); err != nil {
			return
		}
		p := make([]byte, binary.LittleEndian.Uint16(size[:]))
		if _, err := ioReadFull(r, p); err != nil {
			return
		}
		n.mu.Lock()
		n.commandsN++
		n.mu.Unlock()
		switch p[0] {
		case cmdAppStart:
			info := make([]byte, 58)
			info[0] = respSelfInfo
			copy(info[4:], bytesOf(0xAB, 32))
			n.write(conn, append(info, "Home base"...))
		case cmdDeviceQuery:
			n.write(conn, []byte{respDeviceInfo, 8})
		case cmdSyncNextMsg:
			n.mu.Lock()
			var next []byte
			if len(n.queue) > 0 {
				next, n.queue = n.queue[0], n.queue[1:]
			}
			n.mu.Unlock()
			if next == nil {
				next = []byte{respNoMoreMsgs}
			}
			n.write(conn, next)
		case cmdSendTxtMsg:
			n.mu.Lock()
			n.sent = append(n.sent, p)
			refuse, drop, dead := n.refuse, n.dropAcks > 0, n.deadRoute
			if drop {
				n.dropAcks--
			}
			ack := n.nextAck
			n.nextAck++
			n.mu.Unlock()
			if refuse != 0 {
				n.write(conn, []byte{respErr, refuse})
				continue
			}
			sent := []byte{respMsgSent, 0, 0, 0, 0, 0, 0, 0, 0, 0}
			if !dead {
				sent[1] = 1 // flooded
			}
			binary.LittleEndian.PutUint32(sent[2:], ack)
			binary.LittleEndian.PutUint32(sent[6:], 100) // ms
			n.write(conn, sent)
			if !drop && !dead {
				a := []byte{pushAck, 0, 0, 0, 0, 0x10, 0, 0, 0}
				binary.LittleEndian.PutUint32(a[1:], ack)
				n.write(conn, a)
			}
		case cmdGetContacts:
			n.mu.Lock()
			contacts := n.contacts
			n.mu.Unlock()
			n.write(conn, []byte{respContactsStart, byte(len(contacts)), 0, 0, 0})
			for _, key := range contacts {
				n.write(conn, append(append([]byte{respContact}, key...), make([]byte, 115)...))
			}
			n.write(conn, []byte{respContactsEnd, 0, 0, 0, 0})
		case cmdResetPath:
			n.mu.Lock()
			n.resets = append(n.resets, p[1:])
			n.deadRoute = false
			n.mu.Unlock()
			n.write(conn, []byte{respOK})
		default:
			n.write(conn, []byte{respErr, 1})
		}
	}
}

func (n *fakeNode) enqueue(frames ...[]byte) {
	n.mu.Lock()
	n.queue = append(n.queue, frames...)
	n.mu.Unlock()
}

func (n *fakeNode) sends() [][]byte {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([][]byte(nil), n.sent...)
}

func ioReadFull(r *bufio.Reader, p []byte) (int, error) {
	got := 0
	for got < len(p) {
		k, err := r.Read(p[got:])
		got += k
		if err != nil {
			return got, err
		}
	}
	return got, nil
}

func bytesOf(b byte, n int) []byte {
	return []byte(strings.Repeat(string([]byte{b}), n))
}

// dm is a direct message frame: V3 (with SNR) or the older one.
func dm(v3 bool, sender string, ts uint32, txtType byte, text string) []byte {
	key, _ := hex.DecodeString(sender)
	var p []byte
	if v3 {
		p = []byte{respContactMsgV3, 12, 0, 0}
	} else {
		p = []byte{respContactMsg}
	}
	p = append(p, key...)
	p = append(p, 0xFF, txtType, 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(p[len(p)-4:], ts)
	if txtType == 2 {
		p = append(p, 1, 2, 3, 4)
	}
	return append(p, text...)
}

// listening starts the client listening to the node, and returns the messages it hands on.
func listening(t *testing.T, c *Client) (<-chan transport.Message, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan transport.Message, 10)
	done := make(chan error, 1)
	go func() { done <- c.Listen(ctx, func(_ context.Context, m transport.Message) { got <- m }) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Listen returned %v, want context.Canceled", err)
		}
	})
	waitFor(t, "connected", func() bool { ok, _, _ := c.Status(); return ok })
	return got, cancel
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReceive(t *testing.T) {
	n := newFakeNode(t)
	c := New(n.addr(), 3)
	got, _ := listening(t, c)

	n.enqueue(
		dm(true, "a1b2c3d4e5f6", 100, txtTypePlain, "hello bot"),
		[]byte{respChannelMsgV3, 12, 0, 0, 0, 0xFF, 0, 0, 0, 0, 0, 'h', 'i'}, // a channel message: ignored
		dm(true, "a1b2c3d4e5f6", 100, txtTypePlain, "hello bot"),             // the same, retried: ignored
		dm(false, "0102030405ff", 200, txtTypePlain, " older frame "),
		dm(true, "a1b2c3d4e5f6", 300, 1, "cli data"), // not text: ignored
	)
	n.push([]byte{pushMsgsWaiting})

	want := []transport.Message{{Sender: "a1b2c3d4e5f6", Text: "hello bot"}, {Sender: "0102030405ff", Text: "older frame"}}
	for _, w := range want {
		select {
		case m := <-got:
			if m.Sender != w.Sender || m.Text != w.Text {
				t.Errorf("got %+v, want %+v", m, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no message, want %+v", w)
		}
	}
	select {
	case m := <-got:
		t.Errorf("unexpected message %+v", m)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestMessagesWaitingBeforeConnecting(t *testing.T) {
	n := newFakeNode(t)
	n.enqueue(dm(true, "a1b2c3d4e5f6", 1, txtTypePlain, "sent while the bot was away"))
	got, _ := listening(t, New(n.addr(), 3))
	select {
	case m := <-got:
		if m.Text != "sent while the bot was away" {
			t.Errorf("got %q", m.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message waiting at connect wasn't fetched")
	}
}

func TestSendSplitsAndWaitsForAcks(t *testing.T) {
	n := newFakeNode(t)
	c := New(n.addr(), 3)
	listening(t, c)

	text := "**The basement** sensor reports water. " + strings.Repeat("Check the sump pump and the floor drain. ", 10)
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", text, true, nil); err != nil {
		t.Fatal(err)
	}
	sent := n.sends()
	if len(sent) != 3 {
		t.Fatalf("sent %d messages, want 3 (the most allowed)", len(sent))
	}
	for i, p := range sent {
		if p[1] != txtTypePlain || p[2] != 0 {
			t.Errorf("part %d: type %d attempt %d, want plain, first attempt", i+1, p[1], p[2])
		}
		if got := hex.EncodeToString(p[7:13]); got != "a1b2c3d4e5f6" {
			t.Errorf("part %d to %s", i+1, got)
		}
		msg := string(p[13:])
		if len(msg) > MaxPartBytes {
			t.Errorf("part %d is %d bytes: %q", i+1, len(msg), msg)
		}
		if !strings.HasPrefix(msg, []string{"1/3 ", "2/3 ", "3/3 "}[i]) {
			t.Errorf("part %d isn't numbered: %q", i+1, msg)
		}
		if strings.Contains(msg, "**") {
			t.Errorf("part %d still has Markdown: %q", i+1, msg)
		}
	}
	if last := string(sent[2][13:]); !strings.HasSuffix(last, cutMark) {
		t.Errorf("last part of a reply that didn't fit should end with %s: %q", cutMark, last)
	}
}

func TestSendRetriesWithoutAck(t *testing.T) {
	n := newFakeNode(t)
	n.dropAcks = 1
	c := New(n.addr(), 3)
	listening(t, c)

	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "short", false, nil); err != nil {
		t.Fatal(err)
	}
	sent := n.sends()
	if len(sent) != 2 {
		t.Fatalf("sent %d times, want 2 (the first ack was lost)", len(sent))
	}
	if sent[1][2] != 1 {
		t.Errorf("retry has attempt %d, want 1", sent[1][2])
	}
	if string(sent[0][3:7]) != string(sent[1][3:7]) {
		t.Error("retry has a different timestamp: the recipient couldn't tell it's the same message")
	}
}

func TestSendGivesUpWithoutAck(t *testing.T) {
	n := newFakeNode(t)
	n.dropAcks = 10
	c := New(n.addr(), 3)
	listening(t, c)

	err := c.Send(context.Background(), "a1b2c3d4e5f6", "hello?", false, nil)
	if err == nil || !strings.Contains(err.Error(), "no delivery ack") {
		t.Fatalf("got %v, want no delivery ack", err)
	}
	if got := len(n.sends()); got != sendAttempts {
		t.Errorf("tried %d times, want %d", got, sendAttempts)
	}
}

func TestSendFloodsWhenRouteIsDead(t *testing.T) {
	n := newFakeNode(t)
	n.deadRoute = true
	key := append([]byte{0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6}, bytesOf(0x07, 26)...)
	for i := range 300 { // a long contact list
		n.contacts = append(n.contacts, bytesOf(byte(i%100), 32))
	}
	n.contacts = append(n.contacts, key, bytesOf(0xEE, 32))
	c := New(n.addr(), 3)
	listening(t, c)

	for i := range 2 { // the second time, the key is remembered
		n.mu.Lock()
		n.deadRoute, n.sent, n.resets = true, nil, nil
		if i == 1 {
			n.contacts = nil
		}
		n.mu.Unlock()
		if err := c.Send(context.Background(), "a1b2c3d4e5f6", "hello", false, nil); err != nil {
			t.Fatal(err)
		}
		if got := len(n.sends()); got != routeAttempts+1 {
			t.Errorf("sent %d times, want %d on the dead route and one flooded", got, routeAttempts)
		}
		n.mu.Lock()
		if len(n.resets) != 1 || string(n.resets[0]) != string(key) {
			t.Errorf("reset routes to %x, want only %x", n.resets, key)
		}
		n.mu.Unlock()
	}
}

func TestSendToUnknownContactOnDeadRoute(t *testing.T) {
	// The route can't be dropped without the full key: it's still tried to the end.
	n := newFakeNode(t)
	n.deadRoute = true
	c := New(n.addr(), 3)
	listening(t, c)
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "hello", false, nil); err == nil || !strings.Contains(err.Error(), "no delivery ack") {
		t.Fatalf("got %v, want no delivery ack", err)
	}
	if got := len(n.sends()); got != sendAttempts || len(n.resets) != 0 {
		t.Errorf("sent %d times, %d resets", got, len(n.resets))
	}
}

func TestSendRefused(t *testing.T) {
	n := newFakeNode(t)
	n.refuse = 2
	c := New(n.addr(), 3)
	listening(t, c)

	err := c.Send(context.Background(), "a1b2c3d4e5f6", "hello", false, nil)
	if err == nil || !strings.Contains(err.Error(), "contacts") {
		t.Fatalf("got %v, want a hint about contacts", err)
	}
	if got := len(n.sends()); got != 1 {
		t.Errorf("sent %d times: a refused message shouldn't be retried", got)
	}
}

func TestSendNotesAttachments(t *testing.T) {
	n := newFakeNode(t)
	c := New(n.addr(), 3)
	listening(t, c)

	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "Here's the driveway.", true,
		[]transport.Attachment{{MIME: "image/jpeg", Data: []byte{1}}}); err != nil {
		t.Fatal(err)
	}
	if got := string(n.sends()[0][13:]); got != "Here's the driveway.\n(1 picture not sent over the mesh)" {
		t.Errorf("got %q", got)
	}

	// The note survives a reply that's cut, and a reply that's only pictures.
	before := len(n.sends())
	pics := []transport.Attachment{{MIME: "image/jpeg"}, {MIME: "image/png"}}
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", strings.Repeat("A car is parked there. ", 40), true, pics); err != nil {
		t.Fatal(err)
	}
	sent := n.sends()[before:]
	if last := string(sent[len(sent)-1][13:]); len(sent) != 3 || !strings.HasSuffix(last, cutMark+"\n(2 pictures not sent over the mesh)") {
		t.Errorf("%d parts, last %q", len(sent), last)
	}
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "", true, pics); err != nil {
		t.Fatal(err)
	}
	sent = n.sends()
	if got := string(sent[len(sent)-1][13:]); got != "(2 pictures not sent over the mesh)" {
		t.Errorf("only pictures: %q", got)
	}
}

func TestFits(t *testing.T) {
	c := New("x:1", 0)
	if c.maxParts != DefaultMaxParts {
		t.Errorf("max parts %d, want the default", c.maxParts)
	}
	if !c.Fits("a1b2c3d4e5f6", strings.Repeat("word ", 120)) { // 600 bytes: five parts
		t.Error("text that fits in the parts allowed")
	}
	if c.Fits("a1b2c3d4e5f6", strings.Repeat("word ", 130)) { // 650 bytes: six
		t.Error("text that needs one part more than allowed")
	}
}

func TestSendBadRecipientAndNotConnected(t *testing.T) {
	c := New("127.0.0.1:1", 3)
	if err := c.Send(context.Background(), "+15550000001", "hi", false, nil); err == nil || !strings.Contains(err.Error(), "hex") {
		t.Errorf("phone number as recipient: got %v", err)
	}
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "hi", false, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("not connected: got %v", err)
	}
}

func TestReconnects(t *testing.T) {
	n := newFakeNode(t)
	c := New(n.addr(), 3)
	listening(t, c)

	n.dropConn()
	waitFor(t, "disconnected", func() bool { ok, _, _ := c.Status(); return !ok })
	if _, _, err := c.Status(); err == nil {
		t.Error("no error reported while disconnected")
	}
	waitFor(t, "reconnected", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		ok, _, _ := c.Status()
		return ok && n.connects == 2
	})
	if err := c.Send(context.Background(), "a1b2c3d4e5f6", "back", false, nil); err != nil {
		t.Errorf("send after reconnecting: %v", err)
	}
}

func TestNodeNotAnswering(t *testing.T) {
	// A proxy whose node is off accepts the connection but never answers.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 64)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	c := New(ln.Addr().String(), 3)
	s, _ := c.dial(context.Background(), c.addr)
	sess := newSession(s)
	go sess.read()
	defer sess.close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := sess.command(ctx, appStart(appName)); err == nil {
		t.Error("no error from a node that doesn't answer")
	}
}

func TestLimits(t *testing.T) {
	l := New("x:1", 3).Limits("a1b2c3d4e5f6")
	if l.MaxChars != MaxPartBytes || !l.PlainText || !l.NoImages {
		t.Errorf("got %+v", l)
	}
}
