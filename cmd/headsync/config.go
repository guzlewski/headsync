package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultInterval      = time.Minute
	defaultRetryInterval = 30 * time.Second
	minInterval          = 10 * time.Second
)

type config struct {
	authentikURL   *url.URL
	headscaleURL   *url.URL
	authentikToken string
	headscaleKey   string
	issuer         string
	prefix         string
	accessGroup    string
	interval       time.Duration
	retryInterval  time.Duration
	logLevel       slog.Level
	dryRun         bool
}

func loadConfig(lookupEnv func(string) (string, bool)) (config, error) {
	getenv := func(key string) string { value, _ := lookupEnv(key); return value }
	env := func(key, fallback string) string { return cmp.Or(getenv(key), fallback) }
	var cfg config
	var err error
	var errs []error

	if cfg.authentikURL, err = parseBaseURL(getenv("AUTHENTIK_URL")); err != nil {
		errs = append(errs, fmt.Errorf("AUTHENTIK_URL: %w", err))
	}
	if cfg.headscaleURL, err = parseBaseURL(getenv("HEADSCALE_URL")); err != nil {
		errs = append(errs, fmt.Errorf("HEADSCALE_URL: %w", err))
	}
	if cfg.issuer, err = parseIssuer(getenv("OIDC_ISSUER")); err != nil {
		errs = append(errs, fmt.Errorf("OIDC_ISSUER: %w", err))
	}
	if cfg.authentikToken, err = readSecret(env("AUTHENTIK_TOKEN_FILE", "/run/secrets/headsync_authentik_token")); err != nil {
		errs = append(errs, fmt.Errorf("AUTHENTIK_TOKEN_FILE: %w", err))
	}
	if cfg.headscaleKey, err = readSecret(env("HEADSCALE_API_KEY_FILE", "/run/secrets/headsync_headscale_api_key")); err != nil {
		errs = append(errs, fmt.Errorf("HEADSCALE_API_KEY_FILE: %w", err))
	}
	if cfg.interval, err = parseInterval(getenv("SYNC_INTERVAL"), defaultInterval); err != nil {
		errs = append(errs, fmt.Errorf("SYNC_INTERVAL: %w", err))
	}
	if cfg.retryInterval, err = parseInterval(getenv("RETRY_INTERVAL"), defaultRetryInterval); err != nil {
		errs = append(errs, fmt.Errorf("RETRY_INTERVAL: %w", err))
	}
	if cfg.logLevel, err = parseLogLevel(getenv("LOG_LEVEL")); err != nil {
		errs = append(errs, fmt.Errorf("LOG_LEVEL: %w", err))
	}
	// Compose passes DRY_RUN: ${DRY_RUN} as an empty value if the variable isn't set. That must not start a live sync.
	if dryRun, ok := lookupEnv("DRY_RUN"); ok {
		if cfg.dryRun, err = strconv.ParseBool(dryRun); err != nil {
			errs = append(errs, fmt.Errorf("DRY_RUN: %q is not a boolean", dryRun))
		}
	}
	if cfg.accessGroup = getenv("ACCESS_GROUP"); cfg.accessGroup == "" {
		errs = append(errs, errors.New("ACCESS_GROUP: is required"))
	}
	cfg.prefix = env("GROUP_PREFIX", "headscale-")
	// Compose's list syntax keeps the quotes of GROUP_PREFIX="vpn-". No group would match, and all would be emptied.
	if strings.ContainsAny(cfg.prefix, `"'`) || strings.TrimSpace(cfg.prefix) != cfg.prefix {
		errs = append(errs, errors.New("GROUP_PREFIX: must not have quotes, or spaces at its start or end"))
	}
	return cfg, errors.Join(errs...)
}

func parseInterval(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval < minInterval {
		return 0, fmt.Errorf("%q is not a duration of at least %v", raw, minInterval)
	}
	return interval, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	if raw == "" {
		return slog.LevelInfo, nil
	}
	var level slog.Level
	// INFO+1 is a level too, but it would hide the changes.
	if err := level.UnmarshalText([]byte(raw)); err != nil || strings.ContainsAny(raw, "+-") {
		return 0, fmt.Errorf("%q is not debug, info, warn, or error", raw)
	}
	return level, nil
}

// parseBaseURL never repeats the value in its errors: a rejected URL may hold credentials.
func parseBaseURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("is required")
	}
	if strings.TrimSpace(raw) != raw {
		return nil, errors.New("must not start or end with a space")
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, errors.New("is not a valid URL")
	case u.User != nil || strings.Contains(u.Path, "@"): // http://admin:123/456@host has a port and a path, but no user
		return nil, errors.New("credentials belong in the secret files, not in the URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("must start with http:// or https://")
	case u.Hostname() == "": // Host still has the port of http://:8080
		return nil, errors.New("has no host")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, errors.New("must not have a query or a fragment")
	}
	return u, nil
}

// parseIssuer drops the trailing slash, as Headscale does when it builds provider IDs.
func parseIssuer(raw string) (string, error) {
	u, err := parseBaseURL(raw)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// readSecret never repeats the path in its errors: it may be the secret itself, given by mistake.
func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the operator's configuration
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}
	if err != nil {
		return "", fmt.Errorf("can't read the file: %w", err)
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", errors.New("the file is empty")
	}
	return secret, nil
}
