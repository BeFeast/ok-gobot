package app

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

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
	log.Printf("📟 T3 pager: delay=%s watched_ids=%d title_patterns=%d summary=%v notify=%v",
		settings.Delay, len(settings.Threads), len(settings.TitlePatterns), settings.SummaryEnabled, settings.NotifyListen != "")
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
