package main

import (
	"log/slog"
	"maps"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testEnv(t *testing.T, overrides map[string]string) func(string) (string, bool) {
	t.Helper()
	env := map[string]string{
		"AUTHENTIK_URL":          "http://authentik:9000",
		"HEADSCALE_URL":          "http://headscale:8080",
		"OIDC_ISSUER":            "https://sso.example.com/application/o/headscale/",
		"ACCESS_GROUP":           "headscale",
		"AUTHENTIK_TOKEN_FILE":   writeFile(t, "authentik_token", "ak-token\n"),
		"HEADSCALE_API_KEY_FILE": writeFile(t, "headscale_api_key", "hs-key"),
	}
	maps.Copy(env, overrides)
	return func(key string) (string, bool) { value, ok := env[key]; return value, ok }
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestLoadConfigDefaults(t *testing.T) {
	// Secrets set in the environment are ignored.
	cfg, err := loadConfig(testEnv(t, map[string]string{"AUTHENTIK_TOKEN": "env", "HEADSCALE_API_KEY": "env"}))
	if err != nil {
		t.Fatal(err)
	}

	want := config{
		authentikURL:   mustParseURL(t, "http://authentik:9000"),
		headscaleURL:   mustParseURL(t, "http://headscale:8080"),
		authentikToken: "ak-token",
		headscaleKey:   "hs-key",
		issuer:         "https://sso.example.com/application/o/headscale",
		prefix:         "headscale-",
		accessGroup:    "headscale",
		interval:       time.Minute,
		retryInterval:  30 * time.Second,
		logLevel:       slog.LevelInfo,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config %+v\nwant %+v", cfg, want)
	}
}

func TestLoadConfigFromTheEnvironment(t *testing.T) {
	cfg, err := loadConfig(testEnv(t, map[string]string{
		"AUTHENTIK_URL":  "https://auth.example.com/sub",
		"HEADSCALE_URL":  "https://hs.example.com",
		"OIDC_ISSUER":    "https://sso.example.com",
		"GROUP_PREFIX":   "VPN-",
		"ACCESS_GROUP":   "vpn",
		"SYNC_INTERVAL":  "10m",
		"RETRY_INTERVAL": "2m",
		"LOG_LEVEL":      "debug",
		"DRY_RUN":        "1",
	}))
	if err != nil {
		t.Fatal(err)
	}

	want := config{
		authentikURL:   mustParseURL(t, "https://auth.example.com/sub"),
		headscaleURL:   mustParseURL(t, "https://hs.example.com"),
		authentikToken: "ak-token",
		headscaleKey:   "hs-key",
		issuer:         "https://sso.example.com",
		prefix:         "VPN-",
		accessGroup:    "vpn",
		interval:       10 * time.Minute,
		retryInterval:  2 * time.Minute,
		logLevel:       slog.LevelDebug,
		dryRun:         true,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config %+v\nwant %+v", cfg, want)
	}
}

func TestLoadConfigTreatsOtherEmptyValuesAsNotSet(t *testing.T) {
	cfg, err := loadConfig(testEnv(t, map[string]string{"GROUP_PREFIX": "", "SYNC_INTERVAL": "", "RETRY_INTERVAL": "", "LOG_LEVEL": ""}))

	if err != nil || cfg.prefix != "headscale-" || cfg.interval != defaultInterval || cfg.retryInterval != defaultRetryInterval || cfg.logLevel != slog.LevelInfo {
		t.Errorf("config %+v, error %v; want the defaults", cfg, err)
	}
}

func TestLoadConfigValidatesValues(t *testing.T) {
	tests := []struct{ key, value, wantErr string }{
		{"AUTHENTIK_URL", "", "AUTHENTIK_URL: is required"},
		{"HEADSCALE_URL", "", "HEADSCALE_URL: is required"},
		{"AUTHENTIK_URL", "ftp://auth", "must start with http:// or https://"},
		{"AUTHENTIK_URL", "authentik:9000", "must start with http:// or https://"},
		{"HEADSCALE_URL", "http://", "has no host"},
		{"HEADSCALE_URL", "http://:8080", "HEADSCALE_URL: has no host"},
		{"AUTHENTIK_URL", "http://authentik:9000/sub ", "AUTHENTIK_URL: must not start or end with a space"},
		{"OIDC_ISSUER", "https://sso.test/a/ ", "OIDC_ISSUER: must not start or end with a space"},
		{"OIDC_ISSUER", " https://sso.test/a/", "OIDC_ISSUER: must not start or end with a space"},
		{"HEADSCALE_URL", "http://user:pass@headscale", "credentials belong in the secret files"},
		{"HEADSCALE_URL", "http://s3cret@headscale", "credentials belong in the secret files"},
		{"HEADSCALE_URL", "http://admin:123/456@headscale", "credentials belong in the secret files"},
		{"HEADSCALE_URL", "http://admin:123/456%40headscale", "credentials belong in the secret files"},
		{"HEADSCALE_URL", "http://admin:4%406@headscale", "credentials belong in the secret files"},
		{"AUTHENTIK_URL", "https://auth.example.com:9443/sub/", ""},
		{"HEADSCALE_URL", "http://[fd00::1]", ""},
		{"HEADSCALE_URL", "http://[fd00::1]:8080/sub", ""},
		{"AUTHENTIK_URL", "http://authentik?token=x", "AUTHENTIK_URL: must not have a query or a fragment"},
		{"HEADSCALE_URL", "http://headscale?", "HEADSCALE_URL: must not have a query or a fragment"},
		{"OIDC_ISSUER", "https://sso.test/#frag", "OIDC_ISSUER: must not have a query or a fragment"},
		{"HEADSCALE_URL", "http://headscale:port", "HEADSCALE_URL: is not a valid URL"},
		{"AUTHENTIK_TOKEN_FILE", "/nonexistent", "AUTHENTIK_TOKEN_FILE: can't read the file: no such file or directory"},
		{"HEADSCALE_API_KEY_FILE", "/nonexistent", "HEADSCALE_API_KEY_FILE: can't read the file: no such file or directory"},
		{"SYNC_INTERVAL", "15", "is not a duration of at least 10s"},
		{"SYNC_INTERVAL", "9s", "is not a duration of at least 10s"},
		{"SYNC_INTERVAL", "-1m", "is not a duration of at least 10s"},
		{"SYNC_INTERVAL", "10s", ""},
		{"RETRY_INTERVAL", "9s", `RETRY_INTERVAL: "9s" is not a duration of at least 10s`},
		{"RETRY_INTERVAL", "10s", ""},
		{"LOG_LEVEL", "WARN", ""},
		{"LOG_LEVEL", "error", ""},
		{"LOG_LEVEL", "trace", `LOG_LEVEL: "trace" is not debug, info, warn, or error`},
		{"LOG_LEVEL", " info", `LOG_LEVEL: " info" is not debug, info, warn, or error`},
		{"LOG_LEVEL", "INFO+1", `LOG_LEVEL: "INFO+1" is not debug, info, warn, or error`}, // would hide the changes
		{"LOG_LEVEL", "error-1", `LOG_LEVEL: "error-1" is not debug, info, warn, or error`},
		{"LOG_LEVEL", "ERROR+1", `LOG_LEVEL: "ERROR+1" is not debug, info, warn, or error`},
		{"DRY_RUN", "yes", `DRY_RUN: "yes" is not a boolean`},
		{"DRY_RUN", "", `DRY_RUN: "" is not a boolean`},
		{"OIDC_ISSUER", "", "OIDC_ISSUER: is required"},
		{"ACCESS_GROUP", "", "ACCESS_GROUP: is required"},
		{"OIDC_ISSUER", "sso.example.com", "must start with http:// or https://"},
		{"GROUP_PREFIX", `"vpn-"`, "GROUP_PREFIX: must not have quotes"},
		{"GROUP_PREFIX", "bob's-", "GROUP_PREFIX: must not have quotes"},
		{"GROUP_PREFIX", "vpn- ", "GROUP_PREFIX: must not have quotes, or spaces at its start or end"},
		{"GROUP_PREFIX", "\tvpn-", "GROUP_PREFIX: must not have quotes, or spaces at its start or end"},
		{"GROUP_PREFIX", "my vpn-", ""},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			_, err := loadConfig(testEnv(t, map[string]string{tt.key: tt.value}))

			if !errorContains(err, tt.wantErr) {
				t.Errorf("error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadConfigKeepsCredentialsOutOfErrors(t *testing.T) {
	for _, raw := range []string{
		"ftp://admin:s3cret@auth",
		"https://admin:s3cret@auth:port",
		"https://admin:s3cr%zz@auth",
		"admin:s3cret@auth",
		"https://admin:s3cret@/",
		"https://s3cret@auth",
		"https:///path?token=s3cret",
		"https://admin:s3cret@auth ",
		"https://admin:s3/cr3t@auth",
		"https://admin:123/s3cret@auth:9000/sub",
		"https://admin/s3:cr3t@auth",
		"https://admin:s3cr%40et@auth",
		"https://admin:123/s3cr%40et@auth",
		"https://admin:123/s3cret%40auth",
		"https://admin:123?s3cret@auth",
		"https://admin:123#s3cret@auth",
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := loadConfig(testEnv(t, map[string]string{"AUTHENTIK_URL": raw, "HEADSCALE_URL": raw, "OIDC_ISSUER": raw}))

			for _, key := range []string{"AUTHENTIK_URL: ", "HEADSCALE_URL: ", "OIDC_ISSUER: "} {
				if !errorContains(err, key) {
					t.Errorf("error %v, want one that names %s", err, key)
				}
			}
			for _, part := range strings.FieldsFunc(strings.TrimPrefix(raw, "https://"), func(r rune) bool { return strings.ContainsRune(":/?#=@% ", r) }) {
				if errorContains(err, part) {
					t.Errorf("error %v, want one without %q", err, part)
				}
			}
		})
	}
}

func TestLoadConfigKeepsASecretGivenInsteadOfItsFileOutOfErrors(t *testing.T) {
	folder, emptyFile := t.TempDir(), writeFile(t, "s3cret", "")
	for name, value := range map[string]string{
		"token":      "s3cret",
		"too long":   strings.Repeat("s3cret", 1000),
		"folder":     folder,
		"empty file": emptyFile,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(testEnv(t, map[string]string{"AUTHENTIK_TOKEN_FILE": value, "HEADSCALE_API_KEY_FILE": value}))

			for _, key := range []string{"AUTHENTIK_TOKEN_FILE: ", "HEADSCALE_API_KEY_FILE: "} {
				if !errorContains(err, key) || strings.Contains(err.Error(), value) {
					t.Errorf("error %v, want one that names %s but not its value", err, key)
				}
			}
		})
	}
}

func TestLoadConfigReportsEveryError(t *testing.T) {
	_, err := loadConfig(testEnv(t, map[string]string{"DRY_RUN": "x", "SYNC_INTERVAL": "x"}))

	if err == nil || !strings.Contains(err.Error(), "DRY_RUN") || !strings.Contains(err.Error(), "SYNC_INTERVAL") {
		t.Errorf("error %v, want both DRY_RUN and SYNC_INTERVAL", err)
	}
}

func TestReadSecret(t *testing.T) {
	tests := []struct{ name, content, want, wantErr string }{
		{"trailing newline", "token\n", "token", ""},
		{"surrounding spaces", "  token \r\n", "token", ""},
		{"empty", "", "", "is empty"},
		{"only whitespace", " \n", "", "is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readSecret(writeFile(t, "secret", tt.content))

			if got != tt.want || !errorContains(err, tt.wantErr) {
				t.Errorf("readSecret() = %q, %v; want %q, error containing %q", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
