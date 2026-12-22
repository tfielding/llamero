package meshcore

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

func TestFrames(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, []byte{cmdSyncNextMsg}); err != nil {
		t.Fatal(err)
	}
	if got := buf.Bytes(); !bytes.Equal(got, []byte{'<', 1, 0, cmdSyncNextMsg}) {
		t.Errorf("frame % x", got)
	}

	// Junk before a frame, and a header with an impossible size, are skipped.
	in := []byte{0x00, 'x', '>', 0xFF, 0xFF, '>', 2, 0, respErr, 2}
	p, err := readFrame(bufio.NewReader(bytes.NewReader(in)))
	if err != nil || !bytes.Equal(p, []byte{respErr, 2}) {
		t.Errorf("got % x, %v", p, err)
	}
}

func TestParseSelfInfo(t *testing.T) {
	p := make([]byte, 58)
	p[0] = respSelfInfo
	p[4] = 0xAB
	si, err := parseSelfInfo(append(p, "Home base"...))
	if err != nil || si.Name != "Home base" || !strings.HasPrefix(si.PublicKey, "ab00") || len(si.PublicKey) != 64 {
		t.Errorf("got %+v, %v", si, err)
	}
	if _, err := parseSelfInfo([]byte{respErr, 1}); err == nil {
		t.Error("an error answer parsed as self info")
	}
}

func TestParseMessage(t *testing.T) {
	m, ok, err := parseMessage(dm(false, "a1b2c3d4e5f6", 7, 2, "signed"))
	if err != nil || !ok || m.Text != "signed" || m.TxtType != 2 || m.Timestamp != 7 {
		t.Errorf("signed message: %+v %v %v", m, ok, err)
	}
	if _, ok, err := parseMessage([]byte{respChannelMsg, 0}); ok || err != nil {
		t.Errorf("channel message: %v %v", ok, err)
	}
	if _, _, err := parseMessage([]byte{respContactMsgV3, 1, 2}); err == nil {
		t.Error("short frame parsed")
	}
	if _, _, err := parseMessage([]byte{0x42}); err == nil {
		t.Error("unknown frame parsed")
	}
}
