package signal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	botNum = "+15550000009"
	me     = "+15550000001"
)

func TestMessageKeepsOnlyDirectMessages(t *testing.T) {
	c := New("http://unused", botNum)
	dm := func(text string) Envelope {
		return Envelope{SourceNumber: me, Source: me, DataMessage: &DataMessage{Message: text}}
	}
	group := dm("hi in a group chat")
	group.DataMessage.GroupInfo = &GroupInfo{GroupID: "abc"}
	own := dm("outgoing alert")
	own.SourceNumber, own.Source = botNum, botNum
	for name, env := range map[string]Envelope{
		"group":   group,
		"own":     own,
		"sync":    {SourceNumber: botNum, SyncMessage: []byte(`{"sentMessage":{"message":"alert"}}`)},
		"receipt": {SourceNumber: me}, // or typing: no dataMessage
		"empty":   dm("   "),
		"nobody":  {DataMessage: &DataMessage{Message: "hi"}},
	} {
		if m, ok := c.message(env); ok {
			t.Errorf("%s: kept %+v", name, m)
		}
	}
	// The group is noted (and logged) by the id hooks send to: "group." and the id in base64.
	if c.groups.First("group.YWJj") {
		t.Error("the group's id wasn't noted")
	}

	// A reply to the bot, with a photo, from someone with an account id.
	env := dm("  what's this?  ")
	env.SourceUUID, env.Timestamp = "uuid-123", 1730000000400
	env.DataMessage.Timestamp = 1730000000500
	env.DataMessage.Quote = &Quote{AuthorNumber: botNum, Text: "An earlier reply"}
	env.DataMessage.Attachments = []ReceivedAttachment{{ID: "p1.jpg", ContentType: "image/jpeg", Filename: "IMG_1.jpg", Size: 10}}
	m, ok := c.message(env)
	if !ok || m.Sender != me || m.Text != "what's this?" || m.ID != 1730000000500 || len(m.AltIDs) != 1 || m.AltIDs[0] != "uuid-123" {
		t.Fatalf("%+v", m)
	}
	if m.Quote == nil || !m.Quote.FromBot || m.Quote.Text != "An earlier reply" {
		t.Errorf("quote: %+v", m.Quote)
	}
	if len(m.Files) != 1 || m.Files[0].ID != "p1.jpg" || m.Files[0].MIME != "image/jpeg" || m.Files[0].Name != "IMG_1.jpg" || m.Files[0].Size != 10 {
		t.Errorf("files: %+v", m.Files)
	}

	// Quoting their own message; Source when there's no number; the envelope's timestamp.
	env = Envelope{Source: me, Timestamp: 1730000000600, DataMessage: &DataMessage{Message: "and this?", Quote: &Quote{Author: me, Text: "q"}}}
	if m, ok = c.message(env); !ok || m.Sender != me || m.ID != 1730000000600 || m.Quote.FromBot || m.AltIDs != nil {
		t.Errorf("%+v", m)
	}

	// A numberless bot, set up by its UUID: a reply to it may name the author by UUID only.
	const botUUID = "0f6c3a1e-1111-4222-8333-944455556666"
	nc := New("http://unused", botUUID)
	env = Envelope{SourceNumber: me, DataMessage: &DataMessage{Message: "more", Quote: &Quote{AuthorUUID: botUUID, Text: "An earlier reply"}}}
	if m, ok = nc.message(env); !ok || m.Quote == nil || !m.Quote.FromBot {
		t.Errorf("reply to a numberless bot: %+v", m.Quote)
	}
	// Its own messages, which carry no number, are still skipped.
	if m, ok := nc.message(Envelope{Source: botUUID, SourceUUID: botUUID, DataMessage: &DataMessage{Message: "alert"}}); ok {
		t.Errorf("own message kept: %+v", m)
	}
	// Someone else's UUID in a quote isn't the bot.
	env.DataMessage.Quote.AuthorUUID = "aaaaaaaa-0000-4000-8000-000000000000"
	if m, ok = nc.message(env); !ok || m.Quote.FromBot {
		t.Errorf("%+v", m.Quote)
	}
}

func TestSendMarkdown(t *testing.T) {
	var mu sync.Mutex
	var sends []map[string]any
	failStyled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		sends = append(sends, body)
		if failStyled && body["text_mode"] == "styled" {
			http.Error(w, "bad formatting", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	c := New(srv.URL, botNum)
	ctx := context.Background()

	// Markdown is converted and sent styled; plain text is sent as it is.
	if err := c.Send(ctx, me, "## Title", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, me, "**not bold**", false, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(sends) != 2 || sends[0]["text_mode"] != "styled" || sends[0]["message"] != ToSignal("## Title") ||
		sends[1]["text_mode"] != "normal" || sends[1]["message"] != "**not bold**" {
		t.Fatalf("%v", sends)
	}
	sends = nil
	failStyled = true
	mu.Unlock()

	// When the styled send fails, the raw text goes out plain.
	if err := c.Send(ctx, me, "## Title", true, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sends) != 2 || sends[1]["text_mode"] != "normal" || sends[1]["message"] != "## Title" {
		t.Fatalf("%v", sends)
	}
}

func TestSendNotDelivered(t *testing.T) {
	var mu sync.Mutex
	sends := 0
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		sends++
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	c := New(srv.URL, botNum)
	ctx := context.Background()

	// signal-cli-rest-api 0.101+: 201, with the members of the group it didn't reach.
	reply = `[{"timestamp":"1730000000000","errors":{"recipients":[
		{"number":"+15550001234","uuid":"aaaa-bbbb","reason":"UNREGISTERED_FAILURE"},
		{"uuid":"cccc-dddd","reason":"IDENTITY_FAILURE"}]}}]`
	err := c.Send(ctx, "group.YWJj", "**alert**", true, nil)
	nd, ok := errors.AsType[*NotDeliveredError](err)
	if !ok || len(nd.Recipients) != 2 ||
		nd.Recipients[0] != "…1234 (UNREGISTERED_FAILURE)" || nd.Recipients[1] != "…dddd (IDENTITY_FAILURE)" {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "+15550001234") {
		t.Errorf("number not masked: %v", err)
	}
	// It went out styled to the rest of the group: no plain-text resend.
	mu.Lock()
	if sends != 1 {
		t.Errorf("%d sends, want 1", sends)
	}
	mu.Unlock()

	// Everyone got it, an empty body, a single object, and an older or unexpected body: all sent.
	for _, ok := range []string{
		`[{"timestamp":"1730000000000"}]`,
		``,
		`{"timestamp":"1730000000000"}`,
		`[{"timestamp":"1730000000000","errors":{}}]`,
		`not json`,
	} {
		reply = ok
		if err := c.Send(ctx, me, "hi", false, nil); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}

	// A single object with errors is read too.
	reply = `{"timestamp":"1","errors":{"recipients":[{"number":"+15550005678","reason":"UNREGISTERED_FAILURE"}]}}`
	err = c.Send(ctx, me, "hi", false, nil)
	if nd, ok := errors.AsType[*NotDeliveredError](err); !ok || len(nd.Recipients) != 1 {
		t.Errorf("%v", err)
	}
}
