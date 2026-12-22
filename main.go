// Command llamero is an assistant on Ollama that people talk to through messaging apps
// (transports: Signal, Telegram, MeshCore), with tools from MCP servers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in the distroless image, which has no zoneinfo

	"github.com/tfielding/llamero/internal/app"
	"github.com/tfielding/llamero/internal/config"
	"github.com/tfielding/llamero/internal/core"
	"github.com/tfielding/llamero/internal/health"
	"github.com/tfielding/llamero/internal/knowledge"
	"github.com/tfielding/llamero/internal/ollama"
	"github.com/tfielding/llamero/internal/schedule"
	"github.com/tfielding/llamero/internal/store"
	"github.com/tfielding/llamero/internal/toolbox"
	"github.com/tfielding/llamero/internal/transport"
	"github.com/tfielding/llamero/internal/transport/meshcore"
	signaltransport "github.com/tfielding/llamero/internal/transport/signal"
	"github.com/tfielding/llamero/internal/transport/telegram"
	"github.com/tfielding/llamero/internal/webhook"
	"github.com/tfielding/llamero/internal/wol"
)

// version is set at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false, "check the running bot's /healthz and exit 0 if it's healthy (for Docker)")
	check := flag.Bool("check", false, "check the configuration and try Ollama and the MCP servers, then exit (1 if the bot couldn't start)")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [-version] [-healthcheck] [-check]\n\nConfigured with environment variables and /config/config.yml; see the README.\n", app.Name)
	}
	flag.Parse()
	if *showVersion {
		fmt.Println(app.Name, version)
		return
	}
	if *healthcheck {
		os.Exit(checkHealth())
	}
	if *check {
		slog.SetDefault(slog.New(slog.DiscardHandler)) // the report says it all
		os.Exit(runCheck(os.Stdout))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Cancelled once the transports stop, so the scheduler and other workers stop too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var backups []string
	if cfg.OllamaBackupURL != "" {
		backups = append(backups, cfg.OllamaBackupURL)
	}
	llm := ollama.New(cfg.OllamaURL, cfg.OllamaTimeout, backups...)
	var wake func(context.Context) error
	if cfg.WakeMAC != nil {
		wake = func(ctx context.Context) error { return wol.Send(ctx, cfg.WakeMAC, cfg.WakeAddr) }
	}
	// The core talks to every transport through the router. Signal's ids aren't prefixed; others'
	// are (e.g. "telegram:12345").
	router := transport.NewRouter()
	var listeners []listener
	if cfg.Signal.On() {
		sc := signaltransport.New(cfg.Signal.URL, cfg.Signal.Number)
		listeners = append(listeners, listener{name: "signal", prefix: "", listen: sc.Listen, status: sc.Status, m: sc})
	}
	if cfg.Telegram.On() {
		tg := telegram.New(cfg.Telegram.URL, cfg.Telegram.Token)
		listeners = append(listeners, listener{name: "telegram", prefix: telegram.Prefix, listen: tg.Listen, status: tg.Status, m: tg})
	}
	if cfg.MeshCore.On() {
		mc := meshcore.New(cfg.MeshCore.Addr, cfg.MeshCore.MaxParts)
		listeners = append(listeners, listener{name: "meshcore", prefix: meshcore.Prefix, listen: mc.Listen, status: mc.Status, m: mc, backup: true})
	}
	for _, l := range listeners {
		if err := router.Add(l.prefix, l.m); err != nil {
			return err
		}
	}
	var box *toolbox.Box
	if len(cfg.MCPServers) > 0 {
		box = toolbox.New(cfg.MCPServers, toolbox.Options{Allowed: cfg.MCPTools, MaxResultChars: cfg.MCPMaxChars})
		defer box.Close()
	}
	// Hooks are served from the start, and answer "starting up" until the bot is ready.
	var ready atomic.Pointer[core.Bot]
	var hooks http.Handler
	if len(cfg.Hooks) > 0 {
		hooks = webhook.Handler(cfg.WebhookToken, func(name, text, key string) error {
			b := ready.Load()
			switch {
			case b == nil:
				return errors.New("starting up, try again shortly")
			case !b.Hook(ctx, name, text, key):
				return webhook.ErrUnknownHook
			}
			return nil
		})
	}
	// Before waiting for Ollama below, so the bot reports itself as starting, not missing.
	if err := serveHealth(ctx, cfg, listeners, llm, box, hooks); err != nil {
		return err
	}

	if cfg.DefaultModel == "" {
		cfg.DefaultModel, err = firstModel(ctx, llm, wake, 10*time.Second)
		if errors.Is(err, context.Canceled) {
			slog.Info("shut down while waiting for ollama")
			return nil
		}
		if err != nil {
			return err
		}
	}

	st, err := store.New(cfg.DataDir)
	if err != nil {
		return err
	}
	var tools core.Tools
	if box != nil {
		names := []string{}
		for _, t := range box.Tools(ctx) {
			names = append(names, t.Name)
		}
		slog.Info("mcp tools", "servers", len(cfg.MCPServers), "tools", names)
		tools = box
	}
	know := knowledge.New(cfg.KnowledgeDir, cfg.KnowledgeRefs(), cfg.KnowledgeMaxChars)
	var schedules *schedule.Store
	if cfg.Schedules {
		if schedules, err = schedule.NewStore(filepath.Join(cfg.DataDir, "schedules")); err != nil {
			return err
		}
	}
	know.Get() // log what's there at startup
	b := core.New(router, llm, st, core.Options{
		Tools:         tools,
		MaxToolRounds: cfg.MCPMaxRounds,
		HookStateFile: filepath.Join(cfg.DataDir, "hooks.json"),
		Knowledge:     know,
		Schedules:     schedules,
		Hooks:         botHooks(cfg.Hooks),
		Allowed:       cfg.Allowed(),
		DefaultModel:  cfg.DefaultModel,
		VisionModel:   cfg.VisionModel,
		SystemPrompt:  cfg.SystemPrompt,
		HistoryLimit:  cfg.HistoryLimit,
		Summarize:     cfg.Summarize,
		SummaryModel:  cfg.SummaryModel,
		Settings:      cfg.Describe(),
		Wake:          wake,
		WakeWait:      cfg.WakeWait,
		Reaction:      cfg.Reaction,
	})
	ready.Store(b)
	b.CheckHookTools(ctx)

	slog.Info("starting", "version", version, "config_file", cfg.ConfigFile, "schedules", cfg.Schedules, "tz", time.Local.String(), "transports", len(listeners), "ollama", cfg.OllamaURL, "model", cfg.DefaultModel, "allowed", len(cfg.Allowed()), "summaries", cfg.Summarize, "wake_on_lan", cfg.WakeMAC != nil, "hooks", len(cfg.Hooks))
	b.StartScheduler(ctx)
	err = listen(ctx, router, listeners, b.Handle)
	cancel() // a transport that failed ends the bot: don't wait on a scheduler that would run on
	b.Wait()
	if errors.Is(err, context.Canceled) {
		slog.Info("shut down")
		return nil
	}
	return err
}

// listener is a transport: listen calls handle for each message until ctx ends, status reports
// its connection for /healthz, and m sends. A backup transport (MeshCore) being down doesn't
// make /healthz unhealthy.
type listener struct {
	name, prefix string
	listen       func(ctx context.Context, handle func(context.Context, transport.Message)) error
	status       func() (connected bool, since time.Time, lastErr error)
	m            transport.Messenger
	backup       bool
}

// listen runs every transport's listener, each message going through the router to handle, and
// returns once they have all stopped. One that stops early (other than at shutdown) ends them all.
func listen(parent context.Context, router *transport.Router, ls []listener, handle func(context.Context, transport.Message)) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	errs := make(chan error, len(ls))
	for _, l := range ls {
		go func() {
			err := l.listen(ctx, router.Inbound(l.prefix, handle))
			if err != nil && ctx.Err() == nil {
				slog.Error("transport stopped", "transport", l.name, "err", err)
			}
			cancel()
			errs <- err
		}()
	}
	var all []error
	for range ls {
		if err := <-errs; err != nil && !errors.Is(err, context.Canceled) {
			all = append(all, err)
		}
	}
	switch {
	case len(all) > 0:
		return errors.Join(all...)
	case parent.Err() != nil:
		return context.Canceled // shutting down
	}
	return errors.New("a transport stopped listening")
}

// botHooks converts the configured hooks for the bot.
func botHooks(hooks []config.Hook) map[string]core.Hook {
	if len(hooks) == 0 {
		return nil
	}
	out := map[string]core.Hook{}
	for _, h := range hooks {
		out[h.Name] = core.Hook{Name: h.Name, Task: h.Task, OnlyIf: h.OnlyIf, To: h.To, Wake: h.Wake, Group: h.Group, Cooldown: h.Cooldown,
			Model: h.Model, Think: h.Think, Tools: h.Tools, Title: h.Title, Groups: h.Groups}
	}
	return out
}

// wakeEvery is how often firstModel repeats the wake-up while Ollama stays unreachable.
const wakeEvery = 5 * time.Minute

// firstModel waits for Ollama to be reachable and returns its first installed model.
// If wake is set (Wake-on-LAN), it wakes the Ollama machine while waiting.
func firstModel(ctx context.Context, llm interface {
	Models(context.Context) ([]string, error)
}, wake func(context.Context) error, retry time.Duration) (string, error) {
	var woke time.Time
	for {
		models, err := llm.Models(ctx)
		if err == nil && len(models) > 0 {
			slog.Info("OLLAMA_MODEL not set, using first installed model", "model", models[0])
			return models[0], nil
		}
		if err == nil {
			err = errors.New("no models installed (run: ollama pull <model>)")
		} else if wake != nil && time.Since(woke) >= wakeEvery {
			if werr := wake(ctx); werr != nil {
				slog.Error("wake-on-lan failed", "err", werr)
			} else {
				slog.Info("wake-on-lan sent while waiting for ollama")
			}
			woke = time.Now()
		}
		slog.Warn("waiting for ollama", "err", err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(retry):
		}
	}
}

// serveHealth starts GET /healthz on cfg.HealthAddr (unless it's off) until ctx ends. A port
// that can't be opened is an error at startup.
func serveHealth(ctx context.Context, cfg config.Config, transports []listener, llm *ollama.Client, box *toolbox.Box, hooks http.Handler) error {
	if cfg.HealthAddr == "" {
		return nil
	}
	checks := health.Checks{Version: version, Started: time.Now(), Ollama: llm.Ping,
		Transports: map[string]func() (bool, time.Time, error){}, Backup: map[string]bool{}}
	for _, t := range transports {
		checks.Transports[t.name] = t.status
		if t.backup {
			checks.Backup[t.name] = true
		}
	}
	if box != nil {
		checks.MCP = func() map[string]error {
			errs := box.Errors()
			out := map[string]error{}
			for _, s := range cfg.MCPServers {
				out[s.Name] = errs[s.Name]
			}
			return out
		}
	}
	ln, err := net.Listen("tcp", cfg.HealthAddr)
	if err != nil {
		return fmt.Errorf("HEALTH_ADDR %s: %w", cfg.HealthAddr, err)
	}
	mux := http.NewServeMux()
	mux.Handle("/healthz", health.Handler(checks))
	if hooks != nil {
		mux.Handle("/hooks/", hooks)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("health endpoint stopped", "err", err)
		}
	}()
	slog.Info("http endpoint", "addr", cfg.HealthAddr, "hooks", hooks != nil)
	return nil
}

// checkHealth asks the running bot's /healthz (for a Docker HEALTHCHECK, since the image has no
// curl) and returns the exit code: 0 healthy, 1 not.
func checkHealth() int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	if cfg.HealthAddr == "" {
		fmt.Fprintln(os.Stderr, "unhealthy: HEALTH_ADDR is off")
		return 1
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + localAddr(cfg.HealthAddr) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	fmt.Print(string(body))
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// localAddr is where to reach a listen address from the same machine: ":8092" and
// "0.0.0.0:8092" become "127.0.0.1:8092".
func localAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}
