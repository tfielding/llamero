// Package transport has what the core and the messaging apps (transports) share: an incoming
// message, files sent and received, and Messenger, what a transport does for the core.
//
// A transport turns its app's events into Messages, keeping only direct messages from other
// people: group chats, its own outgoing messages, receipts and typing events never reach the
// core (though hooks can send to groups: see GroupLog). Who may use the bot is the core's decision (its allowlist), not the transport's.
package transport

import (
	"context"
	"sync"
)

// Message is a direct message to the bot.
type Message struct {
	Sender string   // who sent it, as the transport names people (e.g. a phone number)
	AltIDs []string // other names for the sender the allowlist may use (e.g. a Signal account id)
	Text   string   // trimmed; empty if it's only files
	ID     int64    // identifies the message for reactions; 0 if unknown
	Quote  *Quote   // the earlier message this replies to, if any
	Files  []File   // photos and files sent with it
}

// Quote is the earlier message a reply refers to.
type Quote struct {
	Text    string
	FromBot bool // the bot sent it (a reply or a command's output), not the user
}

// File is a file someone sent; fetch its contents with Messenger.Attachment.
type File struct {
	ID   string
	MIME string // e.g. image/jpeg
	Name string // the file name, if it had one
	Size int64
}

// Attachment is a file the bot sends.
type Attachment struct {
	MIME string
	Name string
	Data []byte
}

// Messenger is what a transport does for the core.
type Messenger interface {
	// Send sends text to recipient. With markdown set, text is the model's Markdown, which the
	// transport shows with its app's formatting (or as plain text if that fails); otherwise it's
	// sent as it is.
	Send(ctx context.Context, recipient, text string, markdown bool, attachments []Attachment) error
	// Typing starts or stops the typing indicator shown to recipient.
	Typing(ctx context.Context, recipient string, on bool) error
	// React adds emoji as a reaction to recipient's message id, or removes it.
	React(ctx context.Context, recipient string, id int64, emoji string, remove bool) error
	// Attachment fetches the contents of a received file by its id.
	Attachment(ctx context.Context, id string) ([]byte, error)
}

// Limits is what a transport can carry, when it's much less than a phone app can: a radio link
// like MeshCore. The zero value is no limits.
type Limits struct {
	MaxChars  int  // replies should fit in about this many characters; 0 = no limit worth mentioning
	PlainText bool // formatting isn't shown, so the model shouldn't use any
	NoImages  bool // pictures can't be sent
}

// Limited is implemented by transports with Limits. Transports without them (Signal, Telegram)
// needn't implement it.
type Limited interface {
	// Limits are the limits for messages to recipient.
	Limits(recipient string) Limits
	// Fits reports whether Send would deliver text (not Markdown) to recipient whole, rather
	// than cut it.
	Fits(recipient, text string) bool
}

// LimitsOf is m's limits for recipient: none unless m implements Limited.
func LimitsOf(m Messenger, recipient string) Limits {
	if l, ok := m.(Limited); ok {
		return l.Limits(recipient)
	}
	return Limits{}
}

// Fits reports whether m would deliver text to recipient whole: always, unless m implements
// Limited and says otherwise.
func Fits(m Messenger, recipient, text string) bool {
	if l, ok := m.(Limited); ok {
		return l.Fits(recipient, text)
	}
	return true
}

// GroupLog remembers which group chats a transport has logged, so each is logged once: the bot
// doesn't chat in groups, but hooks can send to them, and the log line is how people find a
// group's id. The zero value is ready to use.
type GroupLog struct {
	mu   sync.Mutex
	seen map[string]bool
}

// First reports whether id hasn't been seen before, and remembers it.
func (g *GroupLog) First(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen[id] {
		return false
	}
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	g.seen[id] = true
	return true
}
