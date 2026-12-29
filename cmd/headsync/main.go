// Command headsync syncs Headscale policy groups from Authentik groups, and expires the devices and
// pre-auth keys of users outside the access group.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"

	_ "golang.org/x/crypto/x509roots/fallback" // the public CA certificates, which the image doesn't have as a file
)

// statusPath is on /dev/shm, a per-container tmpfs that stays writable in a read-only container.
const statusPath = "/dev/shm/headsync.status"

const statusOK = "ok"

// revision is the commit that the image was built from, set at link time.
var revision string

func main() {
	switch args := os.Args[1:]; {
	case len(args) == 0:
	case slices.Equal(args, []string{"healthcheck"}):
		if err := healthcheck(statusPath); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	default: // if it were ignored, an argument like --dry-run would start a live sync
		fmt.Fprintln(os.Stderr, "usage: headsync [healthcheck]\nSettings are environment variables, for example DRY_RUN=true.")
		os.Exit(2)
	}

	var level slog.LevelVar // info, until the settings are read
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: &level}))
	if err := run(log, &level); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger, level *slog.LevelVar) error {
	cfg, err := loadConfig(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	level.Set(cfg.logLevel)
	log.Info("started", "revision", revision, "authentik", cfg.authentikURL, "headscale", cfg.headscaleURL, "oidc_issuer", cfg.issuer,
		"prefix", cfg.prefix, "access_group", cfg.accessGroup, "interval", cfg.interval, "retry_interval", cfg.retryInterval, "log_level", cfg.logLevel, "dry_run", cfg.dryRun)

	s := &syncer{
		authentik:   authentik.New(cfg.authentikURL, cfg.authentikToken),
		headscale:   headscale.New(cfg.headscaleURL, cfg.headscaleKey),
		issuer:      cfg.issuer,
		prefix:      cfg.prefix,
		accessGroup: cfg.accessGroup,
		dryRun:      cfg.dryRun,
		log:         log,
		warned:      map[string]bool{},
	}
	return loop(context.Background(), cfg, s, statusPath)
}

// loop syncs until ctx is cancelled, which only the tests do, or until the health check can't be kept up to date.
func loop(ctx context.Context, cfg config, s *syncer, statusFile string) error {
	lastOK := false
	for {
		s.log.Debug("sync started")
		ok, err := syncAndRecord(ctx, s, statusFile)
		if err != nil {
			return err
		}
		if ok {
			log := s.log.Info
			if lastOK {
				log = s.log.Debug
			}
			log("sync succeeded")
		}
		lastOK = ok
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait(cfg, ok)):
		}
	}
}

// wait keeps a long interval from delaying the retry: removed users can keep their access until a sync succeeds.
func wait(cfg config, ok bool) time.Duration {
	if ok {
		return cfg.interval
	}
	return cfg.retryInterval
}

// syncAndRecord records the result for the health check before it logs a failure, so whoever sees the failure can
// run the check at once. Its error is writeStatus's, not the sync's.
func syncAndRecord(ctx context.Context, s *syncer, statusFile string) (ok bool, err error) {
	syncErr := s.sync(ctx)
	status := statusOK
	if syncErr != nil {
		status = syncErr.Error()
	}
	err = s.writeStatus(statusFile, status)
	if syncErr != nil {
		s.log.Error("sync failed", "err", syncErr)
	}
	return syncErr == nil, err
}

// writeStatus removes an old status that it can't replace, and fails if the health check would still go by it.
func (s *syncer) writeStatus(statusFile, status string) error {
	err := os.WriteFile(statusFile, []byte(status), 0o600)
	if err == nil {
		return nil
	}
	s.log.Error("writing the sync status", "err", err)
	err = os.Remove(statusFile)
	// Remove can also fail without an old status, for example on a read-only file system. If Stat fails, so does the
	// health check.
	if _, statErr := os.Stat(statusFile); err == nil || statErr != nil {
		return nil
	}
	return fmt.Errorf("removing the old sync status: %w", err)
}

func healthcheck(statusFile string) error {
	status, err := os.ReadFile(statusFile) //nolint:gosec // G304: the path is a constant
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("no sync has finished yet, or its status couldn't be written")
	case err != nil:
		return err
	case string(status) != statusOK:
		return fmt.Errorf("last sync failed: %s", status)
	}
	return nil
}
