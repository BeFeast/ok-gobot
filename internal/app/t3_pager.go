package app

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bot"
	"ok-gobot/internal/t3pager"
)

const t3PagerSummaryGroup = "t3-pager-summary"

// setupT3Pager wires the T3 pager when t3_pager is enabled. A broken setup is
// logged and leaves the rest of the bot running.
func (a *App) setupT3Pager(ctx context.Context, b *bot.Bot) {
	settings, err := a.config.T3Pager.Resolve()
	if err != nil {
		log.Printf("⚠️ [t3_pager] %v; pager disabled", err)
		return
	}
	if settings == nil {
		return
	}
	token, err := t3pager.ReadSecretFile(settings.TokenFile)
	if err != nil {
		log.Printf("⚠️ [t3_pager] T3 token: %v; pager disabled", err)
		return
	}
	store, err := t3pager.NewStore(a.store.DB())
	if err != nil {
		log.Printf("⚠️ [t3_pager] storage: %v; pager disabled", err)
		return
	}
	svc, err := t3pager.New(settings, store, t3pager.NewClient(settings.URL, token), b.T3PagerMessenger())
	if err != nil {
		log.Printf("⚠️ [t3_pager] %v; pager disabled", err)
		return
	}
	watchdogModel := "keywords"
	if settings.Watchdog {
		if complete, model := a.t3PagerCompleter(settings); complete != nil {
			svc.SetCompleter(complete)
			watchdogModel = model
		}
	}
	b.SetT3Pager(svc)
	go svc.Run(ctx)

	if settings.SummaryEnabled && a.scheduler != nil {
		err := a.scheduler.ReplaceNativeJobs(t3PagerSummaryGroup, []string{settings.SummarySpec()}, func() {
			sctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if err := svc.SendSummary(sctx); err != nil {
				log.Printf("[t3_pager] daily summary: %v", err)
			}
		})
		if err != nil {
			log.Printf("⚠️ [t3_pager] summary schedule: %v", err)
		}
	}

	if settings.NotifyListen != "" {
		notifyToken, err := t3pager.ReadSecretFile(settings.NotifyTokenFile)
		if err != nil {
			log.Printf("⚠️ [t3_pager] notify token: %v; page endpoint disabled", err)
		} else {
			a.startT3PagerEndpoint(ctx, settings, svc.Handler(notifyToken))
		}
	}
	log.Printf("📟 T3 pager: delay=%s watched_ids=%d title_patterns=%d all_top_level=%v summary=%v notify=%v",
		settings.Delay, len(settings.Threads), len(settings.TitlePatterns), settings.WatchAllTopLevel, settings.SummaryEnabled, settings.NotifyListen != "")
	if settings.Watchdog {
		log.Printf("📟 T3 pager watchdog: stall_after=%s backfill=%s classifier=%s excluded=%d",
			settings.StallAfter, settings.WatchdogBackfill, watchdogModel, len(settings.WatchdogExclude))
	}
}

// t3PagerCompleter builds the cheap model call that classifies turn endings,
// on the bot's own AI endpoint. Without a usable model the watchdog falls
// back to keywords.
func (a *App) t3PagerCompleter(settings *t3pager.Settings) (t3pager.Completer, string) {
	model := settings.WatchdogModel
	if model == "" {
		model = strings.TrimSpace(a.config.AI.InteractionModel)
	}
	if model == "" {
		model = strings.TrimSpace(a.config.AI.Model)
	}
	if model == "" || strings.TrimSpace(a.config.AI.APIKey) == "" {
		log.Printf("⚠️ [t3_pager] watchdog: no model or API key; using the keyword fallback")
		return nil, ""
	}
	client, err := ai.NewClient(ai.ProviderConfig{
		Name:               a.config.AI.Provider,
		APIKey:             strings.TrimSpace(a.config.AI.APIKey),
		BaseURL:            a.config.AI.BaseURL,
		Model:              model,
		ThinkLevel:         "low",
		ChatGPTAuthFile:    a.config.AI.ChatGPT.AuthFile,
		ChatGPTCodexHome:   a.config.AI.ChatGPT.CodexHome,
		ChatGPTCodexBinary: a.config.AI.ChatGPT.BinaryPath,
	})
	if err != nil {
		log.Printf("⚠️ [t3_pager] watchdog classifier: %v; using the keyword fallback", err)
		return nil, ""
	}
	return func(ctx context.Context, system, user string) (string, error) {
		return client.Complete(ctx, []ai.Message{{Role: "system", Content: system}, {Role: "user", Content: user}})
	}, model
}

func (a *App) startT3PagerEndpoint(ctx context.Context, settings *t3pager.Settings, h http.Handler) {
	addr := settings.NotifyListen
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("⚠️ [t3_pager] page endpoint %s: %v", addr, err)
		return
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	go func() {
		var err error
		if settings.NotifyTLSCertFile != "" {
			err = srv.ServeTLS(ln, settings.NotifyTLSCertFile, settings.NotifyTLSKeyFile)
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[t3_pager] page endpoint: %v", err)
		}
	}()
	context.AfterFunc(ctx, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})
}
