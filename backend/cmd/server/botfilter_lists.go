package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// botNetworkReloadEvery is how often the network artefact's mount is checked for a new file. The
// artefact is rebuilt weekly, so an hour is prompt and costs one stat.
const botNetworkReloadEvery = time.Hour

// reloadBotNetwork keeps the bot filter's network list current: it reloads the artefact when the
// mounted file changes, and exports the list's age from its build time on every check, so
// BotfilterListsStale sees a list that stopped being rebuilt as well as one that stopped loading.
func reloadBotNetwork(ctx context.Context, bots *botfilter.Lists, path string) {
	setBotNetworkAge(bots)
	if path == "" {
		return
	}
	var lastMod time.Time
	if st, err := os.Stat(path); err == nil {
		lastMod = st.ModTime()
	}
	t := time.NewTicker(botNetworkReloadEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if st, err := os.Stat(path); err == nil && !st.ModTime().Equal(lastMod) {
			if err := bots.LoadNetwork(path); err != nil {
				slog.Error("bot filter: network artefact reload failed; keeping the current list", "error", err)
			} else {
				lastMod = st.ModTime()
				info := bots.Network()
				slog.Info("bot filter: network list reloaded", "spans", info.Spans, "built_at", info.BuiltAt.Format(time.RFC3339))
			}
		}
		setBotNetworkAge(bots)
	}
}

func setBotNetworkAge(bots *botfilter.Lists) {
	if info := bots.Network(); !info.BuiltAt.IsZero() {
		metrics.BotfilterListAge.WithLabelValues("network").Set(time.Since(info.BuiltAt).Seconds())
	}
}
