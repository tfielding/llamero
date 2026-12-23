package meshcore

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tfielding/llamero/internal/core"
	"github.com/tfielding/llamero/internal/ollama"
	"github.com/tfielding/llamero/internal/store"
	"github.com/tfielding/llamero/internal/toolbox"
	"github.com/tfielding/llamero/internal/transport"
)

// idleLLM is a model side that's online and never asked anything: commands don't need answers.
type idleLLM struct{}

func (idleLLM) Chat(context.Context, string, []ollama.Message, any, []ollama.Tool) (ollama.Result, error) {
	return ollama.Result{Content: "ok"}, nil
}
func (idleLLM) Models(context.Context) ([]string, error) { return []string{"llama3.2:latest"}, nil }
func (idleLLM) Ping(context.Context) error               { return nil }
func (idleLLM) Load(context.Context, string) error       { return nil }
func (idleLLM) Info(context.Context, string) (ollama.ModelInfo, error) {
	return ollama.ModelInfo{}, nil
}

// manyTools makes /status long: it lists every tool by name.
type manyTools struct{}

func (manyTools) Tools(context.Context) []toolbox.Tool {
	tools := make([]toolbox.Tool, 60)
	for i := range tools {
		tools[i].Name = fmt.Sprintf("example_tool_%02d", i)
	}
	return tools
}
func (manyTools) Call(context.Context, string, map[string]any) (toolbox.Output, error) {
	return toolbox.Output{}, nil
}
func (manyTools) Errors() map[string]error                          { return nil }
func (manyTools) Guidance([]toolbox.Tool, map[string]string) string { return "" }

// TestCommandRepliesRespectTheCap runs the real bot over the transport: long command replies
// keep to the parts allowed, like the model's.
func TestCommandRepliesRespectTheCap(t *testing.T) {
	const node = Prefix + ":a1b2c3d4e5f6"
	n := newFakeNode(t)
	c := New(n.addr(), 0) // the default
	listening(t, c)
	router := transport.NewRouter()
	if err := router.Add(Prefix, c); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := core.New(router, idleLLM{}, st, core.Options{Allowed: map[string]bool{node: true}, DefaultModel: "llama3.2:latest",
		HistoryLimit: 4, Tools: manyTools{}, Hooks: map[string]core.Hook{"door": {Name: "door", To: []string{node}}}})
	t.Cleanup(func() { cancel(); b.Wait() })

	// Fill the /hooks log. The hook has no task, so each event is one message.
	for i := range 12 {
		before := len(n.sends())
		b.Hook(ctx, "door", fmt.Sprintf("Event %d: the example door was opened", i), "")
		waitFor(t, "the hook's message is sent", func() bool { return len(n.sends()) > before })
	}
	// A run is logged just after its message is sent; the last one may not be yet, which is fine.

	for cmd, start := range map[string]string{
		"/status": "1/5 Model: llama3.2:latest",
		"/hooks":  "1/5 Latest hook checks, newest first:",
		"/help":   "1/5 Commands:",
	} {
		before := len(n.sends())
		b.Handle(ctx, transport.Message{Sender: node, Text: cmd})
		waitFor(t, cmd+" is answered", func() bool {
			sent := n.sends()
			return len(sent) > before && strings.HasSuffix(string(sent[len(sent)-1][13:]), cutMark)
		})
		sent := n.sends()[before:]
		if len(sent) != DefaultMaxParts {
			t.Errorf("%s took %d messages, want %d", cmd, len(sent), DefaultMaxParts)
		}
		for i, p := range sent {
			if text := string(p[13:]); len(text) > MaxPartBytes {
				t.Errorf("%s, part %d: %d bytes", cmd, i+1, len(text))
			}
		}
		if first := string(sent[0][13:]); !strings.HasPrefix(first, start) {
			t.Errorf("%s starts with %q, want %q", cmd, first, start)
		}
	}
}
