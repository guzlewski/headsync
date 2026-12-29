package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/guzlewski/headsync/internal/headscale"
)

func TestHealthcheckReportsTheLastSync(t *testing.T) {
	status := filepath.Join(t.TempDir(), "status")
	hs := &fakeHeadscale{policy: `{}`}
	s, logs := newTestSyncer(&fakeAuthentik{}, hs)
	if err := healthcheck(status); !errorContains(err, "no sync has finished yet") {
		t.Errorf("before the first sync: error %v", err)
	}
	for _, tt := range []struct {
		name    string
		readErr error
		wantErr string
	}{
		{"success", nil, ""},
		{"failure", errors.New("502 Bad Gateway"), "last sync failed: 502 Bad Gateway"},
		{"another failure", errors.New("401"), "last sync failed: 401"},
		{"recovery", nil, ""},
	} {
		hs.readErr = tt.readErr

		ok, writeErr := syncAndRecord(t.Context(), s, status)

		if err := healthcheck(status); ok != (tt.wantErr == "") || writeErr != nil || !errorContains(err, tt.wantErr) {
			t.Errorf("%s: syncAndRecord returned %v, %v, health check error %v, want %q", tt.name, ok, writeErr, err, tt.wantErr)
		}
	}
	if !strings.Contains(logs.String(), `msg="sync failed" err="502 Bad Gateway"`) {
		t.Errorf("logs lack the failure:\n%s", logs)
	}
	if info, err := os.Stat(status); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("status file %v, %v; want mode 0600", info, err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestTheStatusIsWrittenBeforeTheFailureIsLogged(t *testing.T) {
	status := filepath.Join(t.TempDir(), "status")
	s, _ := newTestSyncer(&fakeAuthentik{err: errors.New("502 Bad Gateway")}, &fakeHeadscale{})
	var health error
	s.log = slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		health = healthcheck(status)
		return len(p), nil
	}), nil))

	_, _ = syncAndRecord(t.Context(), s, status)

	if !errorContains(health, "last sync failed: refusing to sync: 502 Bad Gateway") {
		t.Errorf("health check error %v while the failure is logged", health)
	}
}

// A write that fails halfway can leave the file empty.
func TestHealthcheckFailsOnAnEmptyStatus(t *testing.T) {
	if err := healthcheck(writeFile(t, "status", "")); !errorContains(err, "last sync failed") {
		t.Errorf("error %v, want a failure", err)
	}
}

// runLoop runs one sync per result, and returns when each one started and what was logged about the syncs themselves.
func runLoop(t *testing.T, cfg config, results ...error) (starts []time.Duration, logged []string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ak := &fakeAuthentik{access: members("alice")}
		s, _ := newTestSyncer(ak, &fakeHeadscale{policy: `{}`, users: []headscale.User{oidcUser("alice")}})
		logs := logForDebugging(s)
		begin := time.Now()
		ak.onRead = func() {
			if len(starts) == len(results) {
				t.Fatal("synced again after the context was cancelled")
			}
			ak.err = results[len(starts)]
			starts = append(starts, time.Since(begin))
			if len(starts) == len(results) {
				cancel()
			}
		}

		if err := loop(ctx, cfg, s, filepath.Join(t.TempDir(), "status")); err != nil {
			t.Error(err)
		}

		logged = regexp.MustCompile(`level=\w+ msg="sync [^"]*"`).FindAllString(logs.String(), -1)
	})
	return starts, logged
}

func TestLoopWaitsForTheIntervalOrAfterAFailureTheRetryInterval(t *testing.T) {
	failure := errors.New("502 Bad Gateway")

	got, _ := runLoop(t, config{interval: time.Hour, retryInterval: time.Minute}, nil, nil, failure, failure, nil, nil)

	want := []time.Duration{0, time.Hour, 2 * time.Hour, 2*time.Hour + time.Minute, 2*time.Hour + 2*time.Minute, 3*time.Hour + 2*time.Minute}
	if !slices.Equal(got, want) {
		t.Errorf("syncs started after %v, want %v", got, want)
	}
}

func TestLoopLogsStartsAndRoutineSuccessesForDebugging(t *testing.T) {
	failure := errors.New("502 Bad Gateway")

	_, got := runLoop(t, config{interval: time.Hour, retryInterval: time.Minute}, nil, nil, failure, failure, nil, nil)

	want := []string{
		`level=DEBUG msg="sync started"`, `level=INFO msg="sync succeeded"`,
		`level=DEBUG msg="sync started"`, `level=DEBUG msg="sync succeeded"`,
		`level=DEBUG msg="sync started"`, `level=ERROR msg="sync failed"`,
		`level=DEBUG msg="sync started"`, `level=ERROR msg="sync failed"`,
		`level=DEBUG msg="sync started"`, `level=INFO msg="sync succeeded"`,
		`level=DEBUG msg="sync started"`, `level=DEBUG msg="sync succeeded"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
}

func TestWaitUsesTheRetryIntervalAfterAFailure(t *testing.T) {
	cfg := config{interval: time.Hour, retryInterval: time.Minute}
	for ok, want := range map[bool]time.Duration{true: time.Hour, false: time.Minute} {
		if got := wait(cfg, ok); got != want {
			t.Errorf("wait after success %v = %v, want %v", ok, got, want)
		}
	}
}

// unwritableStatus returns a path that can't be written: an empty directory, which can be removed, or one that isn't
// empty, which can't.
func unwritableStatus(t *testing.T, removable bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "status")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if !removable {
		if err := os.Mkdir(filepath.Join(path, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestAStatusThatCantBeWrittenIsRemovedAndTheSyncStillSucceeds(t *testing.T) {
	s, logs := newTestSyncer(&fakeAuthentik{}, &fakeHeadscale{policy: `{}`})
	status := unwritableStatus(t, true)

	ok, err := syncAndRecord(t.Context(), s, status)

	if !ok || err != nil || !strings.Contains(logs.String(), `msg="writing the sync status"`) {
		t.Errorf("syncAndRecord returned %v, %v, logs:\n%s", ok, err, logs)
	}
	if err := healthcheck(status); !errorContains(err, "its status couldn't be written") {
		t.Errorf("health check error %v, want it to fail without a status", err)
	}
}

// Removing it fails here, and not because it doesn't exist. That must not end headsync.
func TestAMissingStatusThatCantBeWrittenDoesntEndHeadsync(t *testing.T) {
	s, logs := newTestSyncer(&fakeAuthentik{}, &fakeHeadscale{policy: `{}`})
	status := filepath.Join(writeFile(t, "file", ""), "status")

	ok, err := syncAndRecord(t.Context(), s, status)

	if !ok || err != nil || healthcheck(status) == nil {
		t.Errorf("syncAndRecord returned %v, %v, want no error, and a failing health check; logs:\n%s", ok, err, logs)
	}
}

func TestLoopEndsWhenAnOldStatusWouldStay(t *testing.T) {
	s, logs := newTestSyncer(&fakeAuthentik{err: errors.New("502 Bad Gateway")}, &fakeHeadscale{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // ends a loop that goes on, but without an error

	err := loop(ctx, config{interval: time.Hour, retryInterval: time.Hour}, s, unwritableStatus(t, false))

	if !errorContains(err, "removing the old sync status") || !strings.Contains(logs.String(), `msg="sync failed" err="refusing to sync: 502 Bad Gateway"`) {
		t.Errorf("error %v, want the loop to end after it logged the failed sync:\n%s", err, logs)
	}
}

func TestHealthcheckFailsOnAnUnreadableStatus(t *testing.T) {
	if err := healthcheck(t.TempDir()); err == nil {
		t.Error("healthy, want an error")
	}
}
