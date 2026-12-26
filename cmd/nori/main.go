package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"nori/internal/auth"
	"nori/internal/backup"
	"nori/internal/config"
	"nori/internal/docker"
	"nori/internal/executor"
	"nori/internal/launcher"
	monitorpkg "nori/internal/monitor"
	"nori/internal/notify"
	"nori/internal/poller"
	"nori/internal/publish"
	"nori/internal/registry"
	"nori/internal/resources"
	"nori/internal/scheduler"
	"nori/internal/store"
	terminalsession "nori/internal/terminal"
	"nori/internal/web"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "up" || os.Args[1] == "update" || os.Args[1] == "rollback") {
		if err := runLauncherCommand(context.Background(), os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		if len(os.Args) < 3 {
			log.Fatal("usage: nori hash-password <password>")
		}
		hash, err := auth.HashPassword(os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(hash)
		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	st, err := store.Open(cfg.DBPath, cfg.EncryptionKey)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()
	if cfg.Publish.Enabled() {
		st.SetPublishPool(cfg.Publish.RangeStart, cfg.Publish.RangeEnd)
	}

	if len(os.Args) > 1 && os.Args[1] == "seed-demo" {
		if err := seedDemo(context.Background(), st); err != nil {
			log.Fatalf("seed: %v", err)
		}
		log.Println("seeded demo service")
		return
	}

	dk, err := docker.New(cfg.DockerHost)
	if err != nil {
		log.Fatalf("docker: %v", err)
	}
	selfErr := initializeSelfService(context.Background(), st, dk)
	if selfErr != nil {
		log.Printf("self-update: %v", selfErr)
	}

	latest := func(ctx context.Context, image string) (string, error) {
		return registry.LatestDigest(image)
	}
	// Build a single notifier instance to share with monitor.
	nf := buildNotifier(cfg, st)
	ex := executor.New(st, executor.OSRunner{}, latest, 0)
	ex.SetDocker(dk)
	ex.SetNotifier(nf)
	ex.SetBotName(st.BotName(context.Background()))
	pl := poller.New(st, latest, ex, cfg.PollInterval)
	sched := scheduler.New(st, ex)

	// Initialize monitor with the same notifier instance as executor
	mon := monitorpkg.New(st, dk, nf, cfg.MonitorInterval)

	a, err := auth.New(cfg.AdminPasswordHash, cfg.SessionKey)
	if err != nil {
		log.Fatalf("auth: %v", err)
	}

	selfContainer := detectSelfContainer()
	pubMgr := publish.NewManager(cfg.Publish, st, dk, a, selfContainer)
	if cfg.Publish.Enabled() {
		ex.SetPublishNetwork(cfg.Publish.Network)
		ex.SetOnDeploySuccess(pubMgr.InvalidateTarget)
	}
	if err := pubMgr.Bootstrap(context.Background()); err != nil {
		log.Printf("publish: bootstrap: %v", err)
	}
	if err := pubMgr.Reconcile(context.Background()); err != nil {
		log.Printf("publish: reconcile: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pl.Run(ctx)
	if err := sched.Start(ctx); err != nil {
		log.Fatalf("scheduler: %v", err)
	}
	defer sched.Stop()

	term := terminalsession.New("nori", cfg.TerminalDir)
	channels := web.Channels{Twilio: cfg.Twilio.Enabled(), Telegram: cfg.Telegram.Enabled()}
	srv := web.NewServer(st, dk, ex, pl, a, channels, term)
	srv.SetSelfContainer(selfContainer)
	srv.SetPublisher(pubMgr)
	sendAdmin := adminNotifier(cfg, st)
	var resourceNotify func(context.Context, string, string) error
	if cfg.Telegram.Enabled() || cfg.Twilio.Enabled() {
		resourceNotify = sendAdmin
	}
	resourceMonitor := resources.NewMonitor(st, resources.NewCollector(st, dk, cfg.DockerHost, cfg.DBPath), resourceNotify)
	resourcesDone := make(chan struct{})
	go func() {
		defer close(resourcesDone)
		resourceMonitor.Run(ctx)
	}()
	var backupDone chan struct{}
	if manager, err := backup.New(ctx, st, dk, ex, cfg.DBPath, cfg.DockerHost, func(ctx context.Context, message string) error {
		return sendAdmin(ctx, message, "/resources")
	}); err != nil {
		log.Printf("backup: initialization failed: %v", err)
	} else {
		srv.SetBackups(manager)
		backupDone = make(chan struct{})
		go func() {
			defer close(backupDone)
			manager.Run(ctx)
		}()
	}
	httpSrv := &http.Server{Addr: cfg.ListenAddr, Handler: srv}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("server: %v", err)
	}

	go func() {
		log.Printf("listening on %s", cfg.ListenAddr)
		if err := httpSrv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		if err := launcher.New().ReportUpdateStartup(ctx, func(ctx context.Context) string {
			problems := mon.CheckAfterRestart(ctx)
			if selfErr != nil {
				if problems != "" {
					problems = ". " + problems
				}
				return "Nori startup could not verify the update: " + selfErr.Error() + problems
			}
			return problems
		}); err != nil && ctx.Err() == nil {
			log.Printf("self-update: report startup: %v", err)
		}
		mon.Run(ctx)
	}()
	<-sig
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		_ = httpSrv.Shutdown(shutdown)
		_ = pubMgr.Shutdown(shutdown)
	}()
	if backupDone != nil {
		recovery, stopRecovery := context.WithTimeout(context.Background(), backup.WriterRecoveryTimeout+30*time.Second)
		defer stopRecovery()
		select {
		case <-backupDone:
		case <-recovery.Done():
			log.Print("backup: graceful shutdown timed out")
		}
	}
	<-httpDone
	select {
	case <-resourcesDone:
	case <-shutdown.Done():
		log.Print("resources: graceful shutdown timed out")
	}
}

// buildNotifier returns the notifier chosen by configuration. When no
// channel is configured, the no-op notifier keeps the app behaving exactly
// as before. Every enabled channel is gated by a Route that consults the
// stored per-event routing table at send time, and the channels are fanned
// out through a Multi inside LogFailures so a channel outage can never fail
// a deploy.
func buildNotifier(cfg config.Config, st *store.Store) notify.Notifier {
	approve := func(channel string) func(notify.EventKind) bool {
		return func(kind notify.EventKind) bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return notify.EffectiveRouting(st.NotifyRoutingRaw(ctx), st.NotifyMode(ctx)).Allowed(channel, kind)
		}
	}
	var notifiers []notify.Notifier
	if cfg.Twilio.Enabled() {
		notifiers = append(notifiers, &notify.Route{
			Channel: notify.ChannelTwilio,
			Approve: approve(notify.ChannelTwilio),
			Inner: notify.NewTwilio(
				cfg.Twilio.AccountSID,
				cfg.Twilio.AuthToken,
				cfg.Twilio.From,
				cfg.Twilio.To,
			),
		})
	}
	if cfg.Telegram.Enabled() {
		telegram := notify.NewTelegram(
			cfg.Telegram.BotToken,
			cfg.Telegram.ChatID,
		)
		telegram.PublicURL = func(ctx context.Context) string {
			mcp, err := st.GetMCPConfig(ctx)
			if err != nil {
				return ""
			}
			return mcp.PublicURL
		}
		notifiers = append(notifiers, &notify.Route{
			Channel: notify.ChannelTelegram,
			Approve: approve(notify.ChannelTelegram),
			Inner:   telegram,
		})
	}
	if len(notifiers) == 0 {
		return notify.Noop{}
	}
	return &notify.LogFailures{Inner: &notify.Multi{Notifiers: notifiers}}
}

type adminChannel struct {
	name string
	send func(context.Context, string) error
}

func adminNotifier(cfg config.Config, st *store.Store) func(context.Context, string, string) error {
	var channels []adminChannel
	if cfg.Telegram.Enabled() {
		channels = append(channels, adminChannel{
			name: notify.ChannelTelegram,
			send: notify.NewTelegram(cfg.Telegram.BotToken, cfg.Telegram.ChatID).SendAdmin,
		})
	}
	if cfg.Twilio.Enabled() {
		channels = append(channels, adminChannel{
			name: notify.ChannelTwilio,
			send: notify.NewTwilio(cfg.Twilio.AccountSID, cfg.Twilio.AuthToken, cfg.Twilio.From, cfg.Twilio.To).SendAdmin,
		})
	}
	return newAdminNotifier(st, channels)
}

func newAdminNotifier(st *store.Store, channels []adminChannel) func(context.Context, string, string) error {
	return func(ctx context.Context, msg, path string) error {
		if len(channels) == 0 {
			return nil
		}
		routing := notify.EffectiveRouting(st.NotifyRoutingRaw(ctx), st.NotifyMode(ctx))
		if botName := st.BotName(ctx); botName != "" && botName != "Nori" {
			msg = "[" + botName + "] " + msg
		}
		settings, err := st.GetMCPConfig(ctx)
		if err == nil && settings.PublicURL != "" {
			msg += "\n" + settings.PublicURL + path
		} else {
			msg += "\nDashboard: " + path
		}
		var deliveryErr error
		for _, ch := range channels {
			if !routing.Allowed(ch.name, notify.KindResourceAlert) {
				continue
			}
			deliveryErr = errors.Join(deliveryErr, ch.send(ctx, msg))
		}
		return deliveryErr
	}
}

func detectSelfContainer() string {
	if name := strings.TrimSpace(os.Getenv("NORI_SELF_CONTAINER")); name != "" {
		return name
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			if host, err := os.Hostname(); err == nil {
				return strings.TrimSpace(host)
			}
			break
		}
	}
	return ""
}
