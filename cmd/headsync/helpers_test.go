package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"
)

// An empty want means no error is expected.
func errorContains(err error, want string) bool {
	if want == "" {
		return err == nil
	}
	return err != nil && strings.Contains(err.Error(), want)
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const testIssuer = "https://sso.test"

func member(username string) authentik.Member {
	return authentik.Member{UID: username + "-uid", Username: username, Email: username + "@example.com"}
}

func members(usernames ...string) []authentik.Member {
	var ms []authentik.Member
	for _, username := range usernames {
		ms = append(ms, member(username))
	}
	return ms
}

var oidc, byHand = "oidc", "" // the providers. With one pointer for each, the same users are equal.

// oidcUser is the Headscale user of a member who signed in.
func oidcUser(username string) headscale.User {
	return headscale.User{Name: username, Email: username + "@example.com", Provider: &oidc, ProviderID: testIssuer + "/" + username + "-uid"}
}

// localUser is one made with `headscale users create`.
func localUser(username string) headscale.User {
	return headscale.User{Name: username, Email: username + "@example.com", Provider: &byHand}
}

// fakeAuthentik serves the prefix groups, keyed by the name without the prefix (headscale- unless set),
// and the access group, which holds all their members unless access is set. Those in childAccess are only in a
// child group of the access group.
type fakeAuthentik struct {
	prefix      string
	groups      map[string][]authentik.Member
	access      []authentik.Member
	childAccess []authentik.Member
	err         error
	onRead      func()
	asked       []string // the access group and the prefix
}

func (f *fakeAuthentik) Groups(_ context.Context, accessGroup, prefix string) ([]authentik.Group, error) {
	f.asked = []string{accessGroup, prefix}
	if f.onRead != nil {
		f.onRead()
	}
	access := f.access
	if access == nil {
		for _, members := range f.groups {
			access = append(access, members...)
		}
	}
	child := fakeGroup("staff", f.childAccess)
	child.Parents = []string{"pk-headscale"}
	groups := []authentik.Group{fakeGroup("headscale", access), child}
	for suffix, members := range f.groups {
		groups = append(groups, fakeGroup(cmp.Or(f.prefix, "headscale-")+suffix, members))
	}
	return groups, f.err
}

// fakeGroups serves exactly these groups, for tests that need other names or parents than those of fakeAuthentik.
type fakeGroups []authentik.Group

func (f fakeGroups) Groups(context.Context, string, string) ([]authentik.Group, error) { return f, nil }

func fakeGroup(name string, members []authentik.Member) authentik.Group {
	g := authentik.Group{PK: "pk-" + name, Name: name, Users: []authentik.User{}}
	for _, m := range members {
		g.Users = append(g.Users, authentik.User{Member: m, IsActive: new(true)})
	}
	return g
}

type fakeHeadscale struct {
	policy    string
	writes    int
	readErr   error
	writeErr  error
	nodes     []headscale.Node
	nodesErr  error
	users     []headscale.User
	usersErr  error
	expired   []uint64
	expireErr map[uint64]error

	keys         []headscale.PreAuthKey
	keysErr      error
	expiredKeys  []uint64
	expireKeyErr map[uint64]error

	hangs       map[string]bool // the calls that never return by themselves, such as "policy", "node 1" or "key 1"
	expireTakes time.Duration   // for each node
}

func (f *fakeHeadscale) hang(ctx context.Context, call string) error {
	if !f.hangs[call] {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeHeadscale) Policy(ctx context.Context) (string, error) {
	return f.policy, cmp.Or(f.hang(ctx, "policy"), f.readErr)
}

func (f *fakeHeadscale) Nodes(ctx context.Context) ([]headscale.Node, error) {
	return f.nodes, cmp.Or(f.hang(ctx, "nodes"), f.nodesErr)
}

func (f *fakeHeadscale) Users(context.Context) ([]headscale.User, error) { return f.users, f.usersErr }

func (f *fakeHeadscale) PreAuthKeys(context.Context) ([]headscale.PreAuthKey, error) {
	return f.keys, f.keysErr
}

func (f *fakeHeadscale) ExpirePreAuthKey(ctx context.Context, id uint64) error {
	if err := cmp.Or(f.hang(ctx, fmt.Sprint("key ", id)), f.expireKeyErr[id]); err != nil {
		return err
	}
	f.expiredKeys = append(f.expiredKeys, id)
	return nil
}

func (f *fakeHeadscale) ExpireNode(ctx context.Context, id uint64) error {
	time.Sleep(f.expireTakes)
	if err := cmp.Or(f.hang(ctx, fmt.Sprint("node ", id)), f.expireErr[id]); err != nil {
		return err
	}
	f.expired = append(f.expired, id)
	return nil
}

func (f *fakeHeadscale) SetPolicy(_ context.Context, policy string) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.policy = policy
	f.writes++
	return nil
}

func newTestSyncer(ak *fakeAuthentik, hs *fakeHeadscale) (*syncer, *bytes.Buffer) {
	var logs bytes.Buffer
	return &syncer{
		authentik:   ak,
		headscale:   hs,
		issuer:      testIssuer,
		prefix:      "headscale-",
		accessGroup: "headscale",
		log:         slog.New(slog.NewTextHandler(&logs, nil)),
		warned:      map[string]bool{},
	}, &logs
}

// logForDebugging makes s log at every level, to a new buffer.
func logForDebugging(s *syncer) *bytes.Buffer {
	var logs bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &logs
}

func mustSync(t *testing.T, s *syncer) {
	t.Helper()
	if err := s.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
}
