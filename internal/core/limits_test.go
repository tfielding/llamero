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

func (limitedMsg) Fits(to, text string) bool {
	return !strings.HasPrefix(to, "mesh:") || len(text) <= 130
}

func TestHookLimitsNeedEveryRecipientToHaveThem(t *testing.T) {
	const radio, radio2 = "mesh:a1b2c3d4e5f6", "mesh:0102030405ff"
	for name, tc := range map[string]struct {
		hook Hook
		want bool // the model is told the limits
	}{
		"radio only":       {Hook{To: []string{radio}}, true},
		"two radios":       {Hook{To: []string{radio, radio2}}, true},
		"radio first":      {Hook{To: []string{radio, me}}, false},
		"radio last":       {Hook{To: []string{me, radio}}, false},
		"radio and groups": {Hook{To: []string{radio}, Groups: []string{"group.example"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.hook.Name, tc.hook.Task = "leak", "Say what happened."
			b, m, l, _ := setupHooks(t, tc.hook)
			b.msg = limitedMsg{m}
			b.Hook(b.ctx, "leak", "water in the basement", "")
			for range len(tc.hook.To) + len(tc.hook.Groups) {
				reply(t, m)
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			told := false
			for _, msg := range l.last {
				told = told || strings.Contains(msg.Content, "radio link")
			}
			if told != tc.want {
				t.Errorf("model told the limits: %v, want %v", told, tc.want)
			}
		})
	}
}

func TestApprovalThatWouldBeCutIsNotAsked(t *testing.T) {
	const radio = "mesh:a1b2c3d4e5f6"
	b, m, l, ft := setupApproval(t, true)
	b.msg = limitedMsg{m}
	b.opt.Allowed[radio] = true

	// Short enough to show whole: asked as usual.
	delete(l.toolCall.Function.Arguments, "bogus")
	b.Handle(dm(radio, "turn off the kitchen light"))
	if r := reply(t, m); !strings.HasPrefix(r, "Allow turn_off?") {
		t.Fatalf("short request: %q", r)
	}
	b.Handle(dm(radio, "yes"))
	reply(t, m)
	if ft.called() != 1 {
		t.Fatalf("calls after yes: %d", ft.called())
	}

	// Too long: not asked, not run, and the model is told why.
	l.toolCall.Function.Arguments["name"] = strings.Repeat("kitchen and ", 20) + "front door lock"
	b.Handle(dm(radio, "turn them all off"))
	if r := reply(t, m); strings.HasPrefix(r, "Allow") {
		t.Errorf("asked with a request that would be cut: %q", r)
	}
	if got := lastTool(l); !strings.Contains(got, "too long to show") || !strings.Contains(got, "NOT run") {
		t.Errorf("model told: %q", got)
	}
	if ft.called() != 1 || b.awaiting(radio) {
		t.Errorf("calls %d, awaiting %v: it should be over without running", ft.called(), b.awaiting(radio))
	}

	// The same request without limits is asked in full.
	b.Handle(dm(me, "turn them all off"))
	if r := reply(t, m); !strings.Contains(r, "front door lock") {
		t.Errorf("without limits: %q", r)
	}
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
