package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tfielding/llamero/internal/config"
	"github.com/tfielding/llamero/internal/health"
	"github.com/tfielding/llamero/internal/ollama"
	"github.com/tfielding/llamero/internal/transport"
	"github.com/tfielding/llamero/internal/transport/telegram"
)

// sleepyOllama is unreachable until it has been woken, then lists one model.
type sleepyOllama struct {
	mu    sync.Mutex
	awake bool
}

func (s *sleepyOllama) Models(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.awake {
		return nil, errors.New("connection refused")
	}
	return []string{"gpt-oss:20b"}, nil
}

func TestFirstModelWakesOllama(t *testing.T) {
	s := &sleepyOllama{}
	wakes := 0
	wake := func(context.Context) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		wakes++
		s.awake = true
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	model, err := firstModel(ctx, s, wake, 5*time.Millisecond)
	if err != nil || model != "gpt-oss:20b" {
		t.Fatalf("firstModel = %q, %v", model, err)
	}
	if wakes != 1 {
		t.Fatalf("wake sent %d times, want 1", wakes)
	}
}

func TestFirstModelWithoutWake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := firstModel(ctx, &sleepyOllama{}, nil, 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestFirstModelWakeFailureIsNotFatal(t *testing.T) {
	wakes := 0
	wake := func(context.Context) error {
		wakes++
		return errors.New("network unreachable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := firstModel(ctx, &sleepyOllama{}, wake, 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("firstModel = %v, want deadline exceeded", err)
	}
	if wakes != 1 {
		t.Errorf("wake sent %d times, want 1 (it repeats every %v)", wakes, wakeEvery)
	}
}

// noModelsLLM answers, but has nothing installed.
type noModelsLLM struct{}

func (noModelsLLM) Models(context.Context) ([]string, error) { return nil, nil }

func TestFirstModelNoModelsKeepsWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := firstModel(ctx, noModelsLLM{}, nil, 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("firstModel = %v, want deadline exceeded", err)
	}
}

func TestLocalAddr(t *testing.T) {
	for in, want := range map[string]string{":8092": "127.0.0.1:8092", "0.0.0.0:8092": "127.0.0.1:8092",
		"[::]:8092": "[::1]:8092", "10.0.0.5:8092": "10.0.0.5:8092",
		"not-a-host-port": "not-a-host-port"} { // malformed: unchanged, so the error names it
		if got := localAddr(in); got != want {
			t.Errorf("localAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestListenRunsEveryTransport(t *testing.T) {
	router := transport.NewRouter()
	router.Add("", nil)
	router.Add("telegram", nil)
	var mu sync.Mutex
	var senders []string
	handle := func(_ context.Context, m transport.Message) {
		mu.Lock()
		senders = append(senders, m.Sender)
		mu.Unlock()
	}
	// Each fake transport delivers one message, then waits for shutdown.
	fakeListener := func(name, prefix, sender string) listener {
		return listener{name: name, prefix: prefix, listen: func(ctx context.Context, h func(context.Context, transport.Message)) error {
			h(ctx, transport.Message{Sender: sender, Text: "hi"})
			<-ctx.Done()
			return ctx.Err()
		}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- listen(ctx, router, []listener{fakeListener("signal", "", "+15550000001"), fakeListener("telegram", "telegram", "12345")}, handle)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(senders)
		mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("shutdown: %v", err)
	}
	sort.Strings(senders)
	if strings.Join(senders, ",") != "+15550000001,telegram:12345" {
		t.Errorf("senders: %v", senders)
	}

	// A transport that fails stops the others, and its error is returned.
	failing := listener{name: "broken", listen: func(context.Context, func(context.Context, transport.Message)) error {
		return errors.New("bad token")
	}}
	err := listen(context.Background(), router, []listener{failing, fakeListener("signal", "", "+15550000001")}, handle)
	if err == nil || !strings.Contains(err.Error(), "bad token") {
		t.Errorf("failing transport: %v", err)
	}
}

func TestListenTransportStoppingCleanlyEndsTheBot(t *testing.T) {
	router := transport.NewRouter()
	router.Add("", nil)
	err := listen(context.Background(), router, []listener{{
		name:   "signal",
		listen: func(context.Context, func(context.Context, transport.Message)) error { return nil },
	}}, func(context.Context, transport.Message) {})
	if err == nil || !strings.Contains(err.Error(), "a transport stopped listening") {
		t.Fatalf("listen = %v, want 'a transport stopped listening'", err)
	}
}

func TestBotHooks(t *testing.T) {
	if got := botHooks(nil); got != nil {
		t.Errorf("botHooks(nil) = %v, want nil", got)
	}
	if got := botHooks([]config.Hook{}); got != nil {
		t.Errorf("botHooks(empty) = %v, want nil", got)
	}
	got := botHooks([]config.Hook{
		{Name: "camera", Task: "watch", OnlyIf: "x", To: []string{"+15550000001"}, Groups: []string{"group.abc"},
			Wake: true, Group: time.Second, Cooldown: time.Minute, Model: "m", Think: "high",
			Tools: []string{"t"}, Title: "T"},
		{Name: "other", Task: "watch2"},
	})
	if len(got) != 2 {
		t.Fatalf("botHooks returned %d hooks, want 2", len(got))
	}
	cam := got["camera"]
	if cam.Name != "camera" || cam.Task != "watch" || cam.OnlyIf != "x" || !cam.Wake || cam.Group != time.Second ||
		cam.Cooldown != time.Minute || cam.Model != "m" || cam.Think != "high" || cam.Title != "T" {
		t.Errorf("camera hook: %+v", cam)
	}
	if strings.Join(cam.To, ",") != "+15550000001" || strings.Join(cam.Groups, ",") != "group.abc" || strings.Join(cam.Tools, ",") != "t" {
		t.Errorf("camera hook lists: %+v", cam)
	}
	if got["other"].Name != "other" || got["other"].Task != "watch2" {
		t.Errorf("other hook: %+v", got["other"])
	}
}

// --- test helpers for run, serveHealth and checkHealth ---

// unreachable is an address nothing listens on.
const unreachable = "http://127.0.0.1:1"

// botSettings is every environment variable config.Load reads (TZ aside).
var botSettings = []string{
	"CONFIG_FILE", "DATA_DIR", "HEALTH_ADDR", "HISTORY_LIMIT", "HISTORY_SUMMARY", "HOOK", "KNOWLEDGE_DIR",
	"KNOWLEDGE_MAX_CHARS", "MCP_ALLOW_WRITE", "MCP_MAX_RESULT_CHARS", "MCP_MAX_TOOL_ROUNDS", "MCP_SERVERS",
	"MCP_TOOLS", "OLLAMA_BACKUP_URL", "OLLAMA_MODEL", "OLLAMA_TIMEOUT", "OLLAMA_URL", "OLLAMA_VISION_MODEL",
	"OLLAMA_WOL_ADDR", "OLLAMA_WOL_MAC", "OLLAMA_WOL_WAIT", "REACTION", "SCHEDULES", "SIGNAL_ALLOWED_SENDERS",
	"SIGNAL_NUMBER", "SIGNAL_URL", "SUMMARY_MODEL", "SYSTEM_PROMPT", "TELEGRAM_ALLOWED_SENDERS",
	"TELEGRAM_TOKEN", "TELEGRAM_URL", "WEBHOOK_TOKEN",
}

// botEnv clears every setting the bot reads from the environment, so the developer's shell
// can't leak in, then sets a minimal working bot: Signal (unreachable unless env says
// otherwise), a model set so Ollama isn't asked, health off, data in a temp dir. yml is the
// config file's contents; env overrides the rest.
func botEnv(t *testing.T, yml string, env map[string]string) {
	t.Helper()
	for _, k := range botSettings {
		t.Setenv(k, "")
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "MCP_TOKEN_") {
			t.Setenv(k, "")
		}
	}
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(cfgFile, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"CONFIG_FILE":            cfgFile,
		"SIGNAL_URL":             unreachable,
		"SIGNAL_NUMBER":          "+15550000009",
		"SIGNAL_ALLOWED_SENDERS": "+15550000001",
		"OLLAMA_URL":             unreachable,
		"OLLAMA_MODEL":           "llama3",
		"DATA_DIR":               filepath.Join(dir, "data"),
		"KNOWLEDGE_DIR":          filepath.Join(dir, "knowledge"),
		"HEALTH_ADDR":            "off",
	} {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

// idleSignal fakes signal-cli-rest-api: it holds the receive websocket open without delivering
// anything, and sends the body of each /v2/send to sent (when it isn't nil).
func idleSignal(t *testing.T, sent chan<- string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/receive/"):
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			<-r.Context().Done()
		case r.URL.Path == "/v2/send":
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			if sent != nil {
				sent <- string(body)
			}
		default:
			w.WriteHeader(http.StatusNoContent) // typing indicator, reactions
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// freePort returns a local address that was free a moment ago. Another process could take it
// before it's used, so callers retry on a HEALTH_ADDR error (see startBot, serveHealthOnFreePort).
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// bot is run going in the background.
type bot struct {
	addr   string // its HTTP endpoint, when it has one
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
}

// goRun starts run in the background with the current environment. The bot is stopped when
// the test ends, before its temp dirs are removed.
func goRun(t *testing.T) *bot {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b := &bot{cancel: cancel, done: make(chan error, 1)}
	go func() { b.done <- run(ctx) }()
	t.Cleanup(func() { b.stop(t) })
	return b
}

// stop shuts the bot down and returns what run returned.
func (b *bot) stop(t *testing.T) error {
	t.Helper()
	b.once.Do(func() {
		b.cancel()
		select {
		case b.err = <-b.done:
		case <-time.After(5 * time.Second):
			t.Fatal("run did not return after cancel")
		}
	})
	return b.err
}

// startBot runs the bot (set up by botEnv) with its HTTP endpoint on a free port, and returns
// once the endpoint answers. A port taken in the meantime is retried.
func startBot(t *testing.T) *bot {
	t.Helper()
	for range 3 {
		addr := freePort(t)
		t.Setenv("HEALTH_ADDR", addr)
		b := goRun(t)
		b.addr = addr
		client := &http.Client{Timeout: time.Second}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			select {
			case b.err = <-b.done:
				b.once.Do(b.cancel) // already stopped: nothing for stop to wait for
			default:
				if resp, err := client.Get("http://" + addr + "/healthz"); err == nil {
					resp.Body.Close()
					return b
				}
				continue
			}
			break
		}
		if b.err == nil || !strings.Contains(b.err.Error(), "HEALTH_ADDR") {
			t.Fatalf("the bot's endpoint never came up: run = %v", b.err)
		}
	}
	t.Fatal("couldn't find a free port for HEALTH_ADDR")
	return nil
}

// health waits for the bot to report itself healthy and returns its report.
func (b *bot) health(t *testing.T) health.Report {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	var last string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err := client.Get("http://" + b.addr + "/healthz")
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		last = string(body)
		if resp.StatusCode == http.StatusOK {
			var rep health.Report
			if err := json.Unmarshal(body, &rep); err != nil {
				t.Fatalf("/healthz isn't JSON: %s", body)
			}
			return rep
		}
	}
	t.Fatalf("bot never became healthy; last /healthz: %s", last)
	return health.Report{}
}

// hook posts an event to /hooks/<name> and returns the status code.
func (b *bot) hook(t *testing.T, name, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+b.addr+"/hooks/"+name, strings.NewReader(`{"text": "doorbell"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// --- serveHealth and checkHealth ---

func TestServeHealthOff(t *testing.T) {
	if err := serveHealth(context.Background(), config.Config{}, nil, nil, nil, nil); err != nil {
		t.Errorf("serveHealth with health off: %v", err)
	}
}

// serveHealthOnFreePort runs serveHealth on a free port until the test ends, and returns the port.
func serveHealthOnFreePort(t *testing.T, transports []listener, llm *ollama.Client, hooks http.Handler) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var err error
	for range 3 {
		addr := freePort(t)
		if err = serveHealth(ctx, config.Config{HealthAddr: addr}, transports, llm, nil, hooks); err == nil {
			return addr
		}
	}
	t.Fatal(err)
	return ""
}

func TestServeHealthServesHealthzAndHooks(t *testing.T) {
	transports := []listener{{name: "signal", status: func() (bool, time.Time, error) { return true, time.Now(), nil }}}
	hooks := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	addr := serveHealthOnFreePort(t, transports, ollama.New(unreachable, 500*time.Millisecond), hooks)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var rep health.Report
	err = json.NewDecoder(resp.Body).Decode(&rep)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || rep.Status != "ok" || !rep.Transports["signal"].Connected || rep.Ollama.Reachable {
		t.Errorf("/healthz: %d %+v (%v)", resp.StatusCode, rep, err)
	}
	resp, err = client.Get("http://" + addr + "/hooks/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Errorf("/hooks/x: %d, want %d (hooks handler not mounted)", resp.StatusCode, http.StatusTeapot)
	}
}

func TestServeHealthPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.Config{HealthAddr: ln.Addr().String()}
	if err := serveHealth(ctx, cfg, nil, ollama.New(unreachable, time.Second), nil, nil); err == nil || !strings.Contains(err.Error(), "HEALTH_ADDR") {
		t.Errorf("serveHealth on a taken port: %v", err)
	}
}

func TestCheckHealth(t *testing.T) {
	botEnv(t, "", nil)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer healthy.Close()
	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"status":"unhealthy"}`))
	}))
	defer unhealthy.Close()

	for _, tc := range []struct {
		name, addr string
		env        map[string]string
		want       int
	}{
		{"healthy", healthy.Listener.Addr().String(), nil, 0},
		{"unhealthy", unhealthy.Listener.Addr().String(), nil, 1},
		{"off", "off", nil, 1},
		{"unreachable", "127.0.0.1:1", nil, 1},
		{"bad config", healthy.Listener.Addr().String(), map[string]string{"SIGNAL_NUMBER": "", "SIGNAL_ALLOWED_SENDERS": ""}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HEALTH_ADDR", tc.addr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if code := checkHealth(); code != tc.want {
				t.Errorf("checkHealth = %d, want %d", code, tc.want)
			}
		})
	}
}

// --- run ---

func TestRunBadConfig(t *testing.T) {
	botEnv(t, "", map[string]string{"CONFIG_FILE": filepath.Join(t.TempDir(), "nope.yml")})
	if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), "nope.yml") {
		t.Errorf("run with a missing config file = %v, want an error naming it", err)
	}
}

func TestRunStartsAndShutsDown(t *testing.T) {
	botEnv(t, "", map[string]string{"SIGNAL_URL": idleSignal(t, nil).URL})
	b := startBot(t)
	if rep := b.health(t); !rep.Transports["signal"].Connected || rep.MCP != nil {
		t.Errorf("/healthz: %+v", rep)
	}
	if err := b.stop(t); err != nil {
		t.Errorf("run returned error: %v", err)
	}
}

func TestRunUsesBackupOllama(t *testing.T) {
	// No model is set and the main Ollama server is unreachable: the bot starts on the backup's model.
	var asked atomic.Int32
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			asked.Add(1)
		}
		w.Write([]byte(`{"models":[{"name":"backup-model"}]}`))
	}))
	t.Cleanup(backup.Close)
	botEnv(t, "", map[string]string{"SIGNAL_URL": idleSignal(t, nil).URL, "OLLAMA_MODEL": "", "OLLAMA_BACKUP_URL": backup.URL})
	b := startBot(t)
	b.health(t)
	if asked.Load() == 0 {
		t.Error("the backup Ollama server was never asked for its models")
	}
	if err := b.stop(t); err != nil {
		t.Errorf("run returned error: %v", err)
	}
}

func TestRunListsMCPTools(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	mcpSrv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(mcpSrv.Close)

	botEnv(t, "", map[string]string{"SIGNAL_URL": idleSignal(t, nil).URL, "MCP_SERVERS": "test=" + mcpSrv.URL})
	b := startBot(t)
	if rep := b.health(t); rep.MCP["test"] != "ok" {
		t.Errorf("/healthz mcp: %v, want test: ok", rep.MCP)
	}
	if err := b.stop(t); err != nil {
		t.Errorf("run returned error: %v", err)
	}
}

const hooksYAML = "webhooks:\n  hooks:\n    door:\n      group: 0\n" // task-less, sent right away
const hookToken = "test-token-1234567890"                            // at least 16 characters

func TestRunServesHooks(t *testing.T) {
	sent := make(chan string, 10)
	botEnv(t, hooksYAML, map[string]string{"SIGNAL_URL": idleSignal(t, sent).URL, "WEBHOOK_TOKEN": hookToken})
	b := startBot(t)

	// Hook events are refused with 503 until the bot has started.
	deadline := time.Now().Add(5 * time.Second)
	for code := b.hook(t, "door", hookToken); code != http.StatusAccepted; code = b.hook(t, "door", hookToken) {
		if code != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("/hooks/door: %d, want 503 (starting up) then 202", code)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code := b.hook(t, "door", "wrong-token-0000000000"); code != http.StatusUnauthorized {
		t.Errorf("/hooks/door with a wrong token: %d, want 401", code)
	}
	if code := b.hook(t, "nope", hookToken); code != http.StatusNotFound {
		t.Errorf("/hooks/nope: %d, want 404", code)
	}

	select {
	case body := <-sent:
		if !strings.Contains(body, "doorbell") || !strings.Contains(body, "+15550000001") {
			t.Errorf("sent %s, want the event's text to the allowed sender", body)
		}
	case <-time.After(5 * time.Second):
		t.Error("the hook event was never sent")
	}
	if err := b.stop(t); err != nil {
		t.Errorf("run returned error: %v", err)
	}
}

func TestRunHooksAnswerStartingUpWhileWaitingForOllama(t *testing.T) {
	// No model is set and Ollama is unreachable, so the bot never finishes starting.
	botEnv(t, hooksYAML, map[string]string{"SIGNAL_URL": idleSignal(t, nil).URL, "WEBHOOK_TOKEN": hookToken, "OLLAMA_MODEL": ""})
	b := startBot(t)
	if code := b.hook(t, "door", hookToken); code != http.StatusServiceUnavailable {
		t.Errorf("/hooks/door: %d, want 503 (starting up)", code)
	}
	if err := b.stop(t); err != nil {
		t.Errorf("shutting down while waiting for Ollama: run = %v, want nil", err)
	}
}

func TestRunWakesOllama(t *testing.T) {
	// Wake-on-LAN is set and no model: while Ollama is unreachable, the magic packet is sent.
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	botEnv(t, "", map[string]string{"OLLAMA_MODEL": "", "OLLAMA_WOL_MAC": "aa:bb:cc:dd:ee:ff", "OLLAMA_WOL_ADDR": conn.LocalAddr().String()})
	b := goRun(t)

	buf := make([]byte, 1024)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("magic packet never arrived: %v", err)
	}
	// 6 bytes of 0xff, then the MAC 16 times.
	if n != 102 || buf[0] != 0xff || buf[6] != 0xaa || buf[101] != 0xff {
		t.Errorf("magic packet: % x", buf[:n])
	}
	if err := b.stop(t); err != nil {
		t.Errorf("shutting down while waiting for Ollama: run = %v, want nil", err)
	}
}

func TestRunGivesUpWaitingForOllamaAtDeadline(t *testing.T) {
	botEnv(t, "", map[string]string{"OLLAMA_MODEL": ""})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run = %v, want deadline exceeded", err)
	}
}

func TestRunHealthPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	botEnv(t, "", map[string]string{"HEALTH_ADDR": ln.Addr().String()})
	if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), "HEALTH_ADDR") {
		t.Fatalf("run = %v, want HEALTH_ADDR error", err)
	}
}

func TestRunDataDirIsAFile(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(dataDir, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	botEnv(t, "", map[string]string{"DATA_DIR": dataDir})
	if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), dataDir) {
		t.Fatalf("run = %v, want an error naming %s", err, dataDir)
	}
}

func TestRunSchedulesDirIsAFile(t *testing.T) {
	dataDir := t.TempDir()
	schedules := filepath.Join(dataDir, "schedules")
	if err := os.WriteFile(schedules, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	botEnv(t, "", map[string]string{"DATA_DIR": dataDir, "SCHEDULES": "true"})
	if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), schedules) {
		t.Fatalf("run = %v, want an error naming %s", err, schedules)
	}
}

func TestRunTelegramUnauthorized(t *testing.T) {
	// A rejected token can't be fixed by retrying, so the bot refuses to start.
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
	}))
	t.Cleanup(fake.Close)
	botEnv(t, "", map[string]string{
		"SIGNAL_URL": "", "SIGNAL_NUMBER": "", "SIGNAL_ALLOWED_SENDERS": "",
		"TELEGRAM_URL": fake.URL, "TELEGRAM_TOKEN": "123:abc", "TELEGRAM_ALLOWED_SENDERS": "12345",
	})
	if err := run(context.Background()); !errors.Is(err, telegram.ErrUnauthorized) {
		t.Fatalf("run = %v, want telegram.ErrUnauthorized", err)
	}
}
