package main

import (
	"context"
	"log"
	"path/filepath"
	"strings"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// installWebhooks registers (or updates) a forge webhook for every loop so the
// forge delivers events to this daemon at <baseURL>/webhooks/<loop>, signed
// with secret. It runs once at startup; failures are logged, never fatal (the
// hourly resync + periodic tick keep the loop working without webhooks).
func installWebhooks(ctx context.Context, loopDir, baseURL, secret string) {
	base := strings.TrimRight(baseURL, "/")
	configs, err := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	if err != nil {
		log.Printf("daemon: webhook install: glob loops: %v", err)
		return
	}
	for _, cfgPath := range configs {
		l, err := config.LoadLoop(filepath.Dir(cfgPath))
		if err != nil {
			log.Printf("daemon: webhook install: load loop %s: %v", filepath.Dir(cfgPath), err)
			continue
		}
		// A loop may set its own webhookSecret; auto-install must register the
		// hook with whatever secret the receiver will actually verify against.
		loopSecret := secret
		if l.Config.WebhookSecret != "" {
			loopSecret = l.Config.WebhookSecret
		}
		delivery := base + "/webhooks/" + l.Name
		if err := tracker.EnsureWebhook(ctx, l.Config.RepoURL, delivery, loopSecret); err != nil {
			log.Printf("daemon: webhook install for loop %s (%s -> %s): %v", l.Name, l.Config.RepoURL, delivery, err)
			continue
		}
		log.Printf("daemon: webhook installed for loop %s: %s -> %s", l.Name, l.Config.RepoURL, delivery)
	}
}
