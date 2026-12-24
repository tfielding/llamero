package meshcore

// The part of MeshCore's companion protocol the transport uses, over TCP (the WiFi companion
// firmware, or meshcore-proxy in front of a node). Frames are '<', a little-endian uint16 length
// and the payload going to the node; '>', the length and the payload coming back. A payload
// starts with a command code (to the node) or a response or push code (from it). Pushes (0x80
// and up) arrive at any time; anything else answers the command just sent.
//
// Reference: meshcore_py (github.com/meshcore-dev/meshcore_py), packets.py and reader.py.

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Commands.
const (
	cmdAppStart     = 0x01
	cmdSendTxtMsg   = 0x02
	cmdGetContacts  = 0x04
	cmdSyncNextMsg  = 0x0A
	cmdResetPath    = 0x0D
	cmdDeviceQuery  = 0x16
	appProtocolVer  = 3 // asks for the V3 message frames (with SNR)
	txtTypePlain    = 0x00
	maxFrame        = 300 // what the node sends at most; longer means the stream is out of step
	pubKeyPrefixLen = 6   // a sender is named by the first 6 bytes of its public key
	pubKeyLen       = 32
)

// Responses and pushes.
const (
	respOK              = 0x00
	respErr             = 0x01
	respContactsStart   = 0x02
	respContact         = 0x03
	respContactsEnd     = 0x04
	respSelfInfo        = 0x05
	respMsgSent         = 0x06
	respContactMsg      = 0x07
	respChannelMsg      = 0x08
	respNoMoreMsgs      = 0x0A
	respDeviceInfo      = 0x0D
	respContactMsgV3    = 0x10
	respChannelMsgV3    = 0x11
	respChannelDataRecv = 0x1B
	pushMin             = 0x80
	pushAck             = 0x82
	pushMsgsWaiting     = 0x83
)

// writeFrame writes payload to the node as one frame.
func writeFrame(w io.Writer, payload []byte) error {
	if len(payload) > 0xFFFF {
		return errors.New("frame too long")
	}
	buf := make([]byte, 3, 3+len(payload))
	buf[0] = '<'
	binary.LittleEndian.PutUint16(buf[1:], uint16(len(payload)))
	_, err := w.Write(append(buf, payload...))
	return err
}

// readFrame reads the next frame from the node and returns its payload. Bytes before a frame's
// start are skipped, as the reference client does.
func readFrame(r *bufio.Reader) ([]byte, error) {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if b != '>' {
			continue
		}
		var size [2]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return nil, err
		}
		n := int(binary.LittleEndian.Uint16(size[:]))
		if n == 0 || n > maxFrame {
			continue // not a real frame start: look for the next one
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		return payload, nil
	}
}

// appStart is the first command of a session: the node answers with its own details.
func appStart(app string) []byte {
	p := []byte{cmdAppStart, appProtocolVer}
	p = append(p, "      "...) // reserved
	return append(p, app...)
}

// selfInfo is what the node says about itself in answer to appStart.
type selfInfo struct {
	PublicKey string
	Name      string
}

func parseSelfInfo(p []byte) (selfInfo, error) {
	// code, adv_type, tx_power, max_tx_power, public key (32), lat (4), lon (4), multi_acks,
	// adv_loc_policy, telemetry_mode, manual_add_contacts, freq (4), bw (4), sf, cr, then the name.
	const nameAt = 1 + 3 + 32 + 8 + 4 + 8 + 2
	if len(p) < 4+32 || p[0] != respSelfInfo {
		return selfInfo{}, fmt.Errorf("unexpected answer to app start (code 0x%02x, %d bytes)", code(p), len(p))
	}
	si := selfInfo{PublicKey: hex.EncodeToString(p[4 : 4+32])}
	if len(p) > nameAt {
		si.Name = strings.TrimRight(string(p[nameAt:]), "\x00")
	}
	return si, nil
}

// sendTxt is a direct text message to the contact whose public key starts with dst.
func sendTxt(dst []byte, text string, attempt byte, timestamp uint32) []byte {
	p := []byte{cmdSendTxtMsg, txtTypePlain, attempt, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(p[3:], timestamp)
	p = append(p, dst[:pubKeyPrefixLen]...)
	return append(p, text...)
}

// resetPath has the node forget its route to the contact with this public key, so the next
// message to it is flooded and a new route is learned.
func resetPath(key []byte) []byte {
	return append([]byte{cmdResetPath}, key...)
}

// msgSent is the node's answer to sendTxt: the ack it expects back, and how long to wait for it.
type msgSent struct {
	Flood     bool
	Ack       [4]byte
	TimeoutMS uint32
}

func parseMsgSent(p []byte) (msgSent, error) {
	if len(p) >= 2 && p[0] == respErr {
		return msgSent{}, fmt.Errorf("the node refused the message (error %d: %s)", p[1], errorText(p[1]))
	}
	if len(p) < 10 || p[0] != respMsgSent {
		return msgSent{}, fmt.Errorf("unexpected answer to send (code 0x%02x, %d bytes)", code(p), len(p))
	}
	var m msgSent
	m.Flood = p[1] == 1
	copy(m.Ack[:], p[2:6])
	m.TimeoutMS = binary.LittleEndian.Uint32(p[6:10])
	return m, nil
}

// errorText explains the node's error codes (see the companion firmware).
func errorText(c byte) string {
	switch c {
	case 1:
		return "unsupported command"
	case 2:
		return "not found: is the recipient in the node's contacts?"
	case 3:
		return "table full"
	case 4:
		return "bad state"
	case 5:
		return "file I/O error"
	case 6:
		return "illegal argument"
	}
	return "unknown"
}

// directMsg is a direct message the node received.
type directMsg struct {
	Sender    string // first 6 bytes of the sender's public key, as lowercase hex
	TxtType   byte
	Timestamp uint32 // the sender's clock
	Text      string
}

// parseMessage reads a message frame from a sync. ok is false for frames that aren't direct
// text messages (channel messages, for one).
func parseMessage(p []byte) (m directMsg, ok bool, err error) {
	var at int
	switch code(p) {
	case respContactMsg:
		at = 1
	case respContactMsgV3:
		at = 4 // SNR and two reserved bytes first
	case respChannelMsg, respChannelMsgV3, respChannelDataRecv:
		return directMsg{}, false, nil
	default:
		return directMsg{}, false, fmt.Errorf("unexpected message frame (code 0x%02x)", code(p))
	}
	// sender prefix (6), path length, text type, timestamp (4), [signature (4)], text
	if len(p) < at+6+1+1+4 {
		return directMsg{}, false, errors.New("message frame too short")
	}
	m.Sender = hex.EncodeToString(p[at : at+6])
	m.TxtType = p[at+7]
	m.Timestamp = binary.LittleEndian.Uint32(p[at+8:])
	text := at + 12
	if m.TxtType == 2 { // signed: a 4-byte signature first
		text += 4
	}
	if text > len(p) {
		return directMsg{}, false, errors.New("message frame too short")
	}
	m.Text = strings.ToValidUTF8(strings.TrimRight(string(p[text:]), "\x00"), "")
	return m, true, nil
}

// parseAck reads an ACK push.
func parseAck(p []byte) ([4]byte, bool) {
	var a [4]byte
	if len(p) < 5 || p[0] != pushAck {
		return a, false
	}
	copy(a[:], p[1:5])
	return a, true
}

func code(p []byte) byte {
	if len(p) == 0 {
		return 0xFF
	}
	return p[0]
}
