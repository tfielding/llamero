package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tfielding/llamero/internal/store"
	"github.com/tfielding/llamero/internal/transport"
)

// limitedMsg is a messenger whose "mesh:" people are on a radio link (see transport.Limited).
type limitedMsg struct{ *fakeMsg }

func (limitedMsg) Limits(to string) transport.Limits {
	if strings.HasPrefix(to, "mesh:") {
		return transport.Limits{MaxChars: 130, PlainText: true, NoImages: true}
	}
	return transport.Limits{}
}

func TestPromptTellsTheModelTheTransportsLimits(t *testing.T) {
	const radio = "mesh:a1b2c3d4e5f6"
	ctx, cancel := context.WithCancel(context.Background())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &fakeMsg{ch: make(chan string, 10)}
	l := &fakeLLM{}
	b := New(limitedMsg{m}, l, st, Options{Allowed: map[string]bool{me: true, radio: true}, DefaultModel: "llama3.2:latest",
		SystemPrompt: "sys", HistoryLimit: 4, TypingRefresh: 5 * time.Millisecond})
	t.Cleanup(func() { cancel(); b.Wait() })

	limitsIn := func() string {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, msg := range l.last {
			if msg.Role == "system" && strings.Contains(msg.Content, "radio link") {
				return msg.Content
			}
		}
		return ""
	}

	b.Handle(ctx, transport.Message{Sender: radio, Text: "is the basement dry?"})
	reply(t, m)
	got := limitsIn()
	for _, want := range []string{"under 130 characters", "plain text", "Pictures can't be sent"} {
		if !strings.Contains(got, want) {
			t.Errorf("limits for the radio chat lack %q: %q", want, got)
		}
	}
	l.mu.Lock()
	if len(l.last) < 2 || l.last[0].Content != "sys" || l.last[1].Content != got {
		t.Errorf("limits should come right after the system prompt: %+v", l.last[:2])
	}
	l.mu.Unlock()

	b.Handle(ctx, transport.Message{Sender: me, Text: "and now on Signal"})
	reply(t, m)
	if got := limitsIn(); got != "" {
		t.Errorf("a chat without limits got: %q", got)
	}
}

func TestLimitsText(t *testing.T) {
	if got := limitsText(transport.Limits{}); got != "" {
		t.Errorf("no limits: %q", got)
	}
	if got := limitsText(transport.Limits{PlainText: true}); strings.Contains(got, "characters") || !strings.Contains(got, "plain text") {
		t.Errorf("plain text only: %q", got)
	}
}

func TestHooksSkipLimitedTransportsUnlessNamed(t *testing.T) {
	const radio = "mesh:a1b2c3d4e5f6"
	b := &Bot{msg: limitedMsg{&fakeMsg{}}, opt: Options{Allowed: map[string]bool{me: true, radio: true}}}
	if got := b.hookRecipients(Hook{Name: "cams"}); len(got) != 1 || got[0] != me {
		t.Errorf("a hook without to: went to %v; the radio should be left out", got)
	}
	if got := b.hookRecipients(Hook{Name: "leak", To: []string{radio}}); len(got) != 1 || got[0] != radio {
		t.Errorf("a hook naming the radio went to %v", got)
	}
}
