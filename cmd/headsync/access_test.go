package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"
)

func oidcNode(id uint64, name, owner string) headscale.Node {
	u := oidcUser(owner)
	return headscale.Node{ID: id, GivenName: name, User: &u}
}

func expiringAt(n headscale.Node, expiry time.Time) headscale.Node {
	n.Expiry = &expiry
	return n
}

func reusableKey(id uint64, owner string) headscale.PreAuthKey {
	u := oidcUser(owner)
	return headscale.PreAuthKey{ID: id, User: &u, Reusable: new(true)}
}

// newNodeSyncer makes the owners of the nodes Headscale's users.
func newNodeSyncer(accessGroup []authentik.Member, nodes ...headscale.Node) (*syncer, *fakeHeadscale, *bytes.Buffer) {
	hs := &fakeHeadscale{policy: `{}`, nodes: nodes}
	for _, n := range nodes {
		if n.User != nil && !slices.Contains(hs.users, *n.User) {
			hs.users = append(hs.users, *n.User)
		}
	}
	s, logs := newTestSyncer(&fakeAuthentik{access: accessGroup}, hs)
	return s, hs, logs
}

func TestSyncExpiresOnlyTheNodesOfOIDCUsersOutsideTheAccessGroup(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	tagged := oidcNode(3, "router", "bob")
	tagged.Tags = []string{"tag:router"}
	localNode := oidcNode(4, "server", "bob")
	*localNode.User = localUser("bob")
	otherIssuer := oidcNode(5, "other-issuer", "bob")
	otherIssuer.User.ProviderID = "https://other.test/bob-uid"
	otherIssuer.User.Email = ""
	s, hs, logs := newNodeSyncer(members("alice"),
		oidcNode(1, "laptop", "alice"),
		oidcNode(2, "phone", "bob"),
		tagged,
		localNode,
		otherIssuer,
		expiringAt(oidcNode(6, "expired", "bob"), past),
		expiringAt(oidcNode(7, "never-expires", "bob"), time.Time{}),
		expiringAt(oidcNode(8, "tablet", "bob"), future),
	)
	hs.nodes[2].User.ProviderID = "not-listed" // a tagged node's owner isn't checked

	mustSync(t, s)

	if want := []uint64{2, 5, 7, 8}; !slices.Equal(hs.expired, want) {
		t.Errorf("expired nodes %v, want %v", hs.expired, want)
	}
	for _, line := range []string{`msg="node expired" node=phone owner=bob@example.com`, `msg="node expired" node=other-issuer owner=bob`} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("logs lack %q:\n%s", line, logs)
		}
	}
}

func TestSyncExpiresOnlyTheUsableKeysOfOIDCUsersOutsideTheAccessGroup(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	key := func(id uint64, change func(*headscale.PreAuthKey)) headscale.PreAuthKey {
		k := reusableKey(id, "bob")
		change(&k)
		return k
	}
	s, hs, logs := newNodeSyncer(members("alice"))
	hs.users = []headscale.User{oidcUser("alice"), oidcUser("bob")}
	hs.keys = []headscale.PreAuthKey{
		reusableKey(1, "bob"),
		reusableKey(2, "alice"),
		{ID: 3, Tags: []string{"tag:router"}, Reusable: new(true)}, // made without a user
		key(4, func(k *headscale.PreAuthKey) { *k.User = localUser("bob") }),
		key(5, func(k *headscale.PreAuthKey) { k.Reusable, k.Used = new(false), true }),
		key(6, func(k *headscale.PreAuthKey) { k.Used = true }),
		key(7, func(k *headscale.PreAuthKey) { k.Expiration = &past }),
		key(8, func(k *headscale.PreAuthKey) { k.Expiration = &time.Time{} }),
		key(9, func(k *headscale.PreAuthKey) { k.Expiration = &future }),
	}

	mustSync(t, s)

	if want := []uint64{1, 6, 9}; !slices.Equal(hs.expiredKeys, want) {
		t.Errorf("expired keys %v, want %v", hs.expiredKeys, want)
	}
	if line := `msg="pre-auth key expired" key=1 owner=bob@example.com`; !strings.Contains(logs.String(), line) {
		t.Errorf("logs lack %q:\n%s", line, logs)
	}
}

// Headscale doesn't create these. They're only in a database that someone has changed.
func TestSyncWarnsOnceAboutEachUntaggedNodeAndUsableKeyWithoutAUser(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	noUser := func(id uint64, name string, tags ...string) headscale.Node {
		return headscale.Node{ID: id, GivenName: name, Tags: tags}
	}
	key := func(id uint64, expiration *time.Time, tags ...string) headscale.PreAuthKey {
		return headscale.PreAuthKey{ID: id, Tags: tags, Reusable: new(true), Expiration: expiration}
	}
	s, hs, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"),
		noUser(3, "orphan"), noUser(4, "stray"), noUser(5, "router", "tag:router"), expiringAt(noUser(6, "expired"), past))
	hs.keys = []headscale.PreAuthKey{key(55296, nil), key(55297, nil), key(9, nil, "tag:router"), key(10, &past), reusableKey(11, "bob")}

	mustSync(t, s)
	mustSync(t, s)

	for _, want := range []string{
		`msg="not expiring an untagged node without a user" node=orphan`, `msg="not expiring an untagged node without a user" node=stray`,
		`msg="not expiring an untagged pre-auth key without a user" key=55296`, `msg="not expiring an untagged pre-auth key without a user" key=55297`,
	} {
		if strings.Count(logs.String(), "level=WARN "+want+"\n") != 1 {
			t.Errorf("want %q logged once in two syncs:\n%s", want, logs)
		}
	}
	if got := strings.Count(logs.String(), "without a user"); got != 4 {
		t.Errorf("%d warnings, want none about tagged or expired ones:\n%s", got, logs)
	}
	if !slices.Equal(hs.expired, []uint64{2, 2}) || !slices.Equal(hs.expiredKeys, []uint64{11, 11}) {
		t.Errorf("expired nodes %v and keys %v, want only bob's in both syncs: node 2 and key 11", hs.expired, hs.expiredKeys)
	}
}

func TestSyncSparesMembersOfAChildOfTheAccessGroup(t *testing.T) {
	s, hs, _ := newNodeSyncer(members("alice"),
		oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"), oidcNode(3, "tablet", "carol"))
	s.authentik.(*fakeAuthentik).childAccess = members("carol")
	hs.keys = []headscale.PreAuthKey{reusableKey(4, "bob"), reusableKey(5, "carol")}

	mustSync(t, s)

	if !slices.Equal(hs.expired, []uint64{2}) || !slices.Equal(hs.expiredKeys, []uint64{4}) {
		t.Errorf("expired nodes %v and keys %v, want only bob's: node 2 and key 4", hs.expired, hs.expiredKeys)
	}
}

// Otherwise a user who joins the access group and signs in between the reads would be cut off.
func TestSyncReadsHeadscaleBeforeAuthentik(t *testing.T) {
	s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"))
	s.authentik.(*fakeAuthentik).onRead = func() {
		late := errors.New("read after Authentik")
		hs.nodesErr, hs.keysErr, hs.usersErr = late, late, late
	}

	mustSync(t, s)
}

func TestSyncExpiresKeysBeforeNodes(t *testing.T) {
	s, hs, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
	hs.keys = []headscale.PreAuthKey{reusableKey(3, "bob")}

	mustSync(t, s)

	// Each expiry is logged right after it's made.
	key, node := strings.Index(logs.String(), "pre-auth key expired"), strings.Index(logs.String(), "node expired")
	if key < 0 || node < key {
		t.Errorf("want the key expired before the node:\n%s", logs)
	}
}

// Otherwise policy requests that hang would delay the cut-off.
func TestSyncCutsOffAccessBeforeItSyncsTheGroups(t *testing.T) {
	s, _, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
	s.authentik.(*fakeAuthentik).groups = map[string][]authentik.Member{"ops": members("alice")}

	mustSync(t, s)

	// Each change is logged right after it's made.
	node, group := strings.Index(logs.String(), "node expired"), strings.Index(logs.String(), "group changed")
	if node < 0 || group < node {
		t.Errorf("want the node expired before the group changes:\n%s", logs)
	}
}

func TestSyncWarnsWhenNobodySignedInThroughOIDC(t *testing.T) {
	s, hs, logs := newNodeSyncer(members("alice"))
	hs.users = []headscale.User{localUser("admin")}

	mustSync(t, s)
	mustSync(t, s)

	if line := `level=WARN msg="no Headscale user has signed in through OIDC`; strings.Count(logs.String(), line) != 1 {
		t.Errorf("want %q logged once in two syncs:\n%s", line, logs)
	}
}

func TestSyncDryRunOnlyLogsExpiredNodesAndKeys(t *testing.T) {
	s, hs, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
	hs.keys = []headscale.PreAuthKey{reusableKey(3, "bob")}
	s.dryRun = true

	mustSync(t, s)

	if len(hs.expired) != 0 || len(hs.expiredKeys) != 0 {
		t.Errorf("dry run expired nodes %v and keys %v", hs.expired, hs.expiredKeys)
	}
	for _, line := range []string{
		`msg="node expired" node=phone owner=bob@example.com dry_run=true`,
		`msg="pre-auth key expired" key=3 owner=bob@example.com dry_run=true`,
	} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("logs lack %q:\n%s", line, logs)
		}
	}
}

func TestSyncChangesNothingUnlessAMemberIsAHeadscaleUser(t *testing.T) {
	alice, bob := oidcUser("alice"), oidcUser("bob")
	phone := oidcNode(2, "phone", "bob")
	admin, noID := localUser("admin"), headscale.User{Name: "eve", Provider: &oidc}
	tests := map[string]struct {
		accessGroup []authentik.Member
		issuer      string
		users       []headscale.User
		nodes       []headscale.Node
		wantErr     string
		wantExpired []uint64
	}{
		"no members":                      {nil, testIssuer, []headscale.User{alice, bob}, []headscale.Node{phone}, "refusing to sync", nil},
		"another issuer":                  {members("alice"), "https://wrong.test", []headscale.User{alice, bob}, []headscale.Node{phone}, "is OIDC_ISSUER", nil},
		"another issuer, no nodes yet":    {members("alice"), "https://wrong.test", []headscale.User{alice}, nil, "is OIDC_ISSUER", nil},
		"member never signed in":          {members("alice"), testIssuer, []headscale.User{bob}, []headscale.Node{phone}, "refusing to sync", nil},
		"member signed in, without nodes": {members("alice"), testIssuer, []headscale.User{alice, bob}, []headscale.Node{phone}, "", []uint64{2}},
		"nobody signed in through OIDC":   {nil, testIssuer, []headscale.User{admin}, nil, "", nil},
		"user without a provider ID":      {members("alice"), testIssuer, []headscale.User{admin, bob, noID}, []headscale.Node{phone}, "no Headscale user is a member", nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newNodeSyncer(tt.accessGroup, tt.nodes...)
			s.issuer = tt.issuer
			hs.users = tt.users

			err := s.sync(t.Context())

			if !errorContains(err, tt.wantErr) || !slices.Equal(hs.expired, tt.wantExpired) {
				t.Errorf("error %v, expired %v; want %q and %v expired", err, hs.expired, tt.wantErr, tt.wantExpired)
			}
			if wrote := hs.writes > 0; wrote != (tt.wantErr == "") {
				t.Errorf("policy written: %v, want it written only without an error", wrote)
			}
		})
	}
}

func TestSyncChangesNothingUnlessEveryOwnerIsAHeadscaleUser(t *testing.T) {
	alice, bob := oidcUser("alice"), oidcUser("bob")
	noID := oidcNode(1, "laptop", "alice")
	noID.User.ProviderID = ""
	unusable := reusableKey(3, "bob")
	unusable.Reusable, unusable.Used, unusable.Expiration = new(false), true, new(time.Now().Add(-time.Hour))
	tests := map[string]struct {
		users   []headscale.User
		node    headscale.Node
		keys    []headscale.PreAuthKey
		wantErr string
	}{
		"no users":                    {nil, oidcNode(1, "laptop", "alice"), nil, `node laptop: no Headscale user has the provider ID "https://sso.test/alice-uid"`},
		"node owner missing":          {[]headscale.User{alice}, oidcNode(2, "phone", "bob"), nil, "node phone: no Headscale user"},
		"node owner without their ID": {[]headscale.User{alice, bob}, noID, nil, `node laptop: no Headscale user has the provider ID ""`},
		"key owner missing":           {[]headscale.User{alice}, oidcNode(1, "laptop", "alice"), []headscale.PreAuthKey{reusableKey(3, "bob")}, "pre-auth key 3: no Headscale user"},
		"owner of an unusable key":    {[]headscale.User{alice}, oidcNode(1, "laptop", "alice"), []headscale.PreAuthKey{unusable}, "pre-auth key 3: no Headscale user"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newNodeSyncer(members("alice"), tt.node)
			if tt.users != nil { // a good node and key first: the check must go on past them
				hs.nodes = append([]headscale.Node{oidcNode(9, "desktop", "alice")}, hs.nodes...)
				tt.keys = append([]headscale.PreAuthKey{reusableKey(9, "alice")}, tt.keys...)
			}
			hs.users, hs.keys = tt.users, tt.keys

			err := s.sync(t.Context())

			if !errorContains(err, tt.wantErr) || len(hs.expired) != 0 || len(hs.expiredKeys) != 0 || hs.writes != 0 {
				t.Errorf("error %v, expired nodes %v and keys %v, policy written %d times; want %q, nothing expired and no write",
					err, hs.expired, hs.expiredKeys, hs.writes, tt.wantErr)
			}
		})
	}
}

// Headscale can report a node's owner with an old email.
func TestSyncMatchesOwnersByProviderIDNotEmail(t *testing.T) {
	laptop := oidcNode(1, "laptop", "alice")
	laptop.User.Email = "old@example.com"
	s, hs, _ := newNodeSyncer(members("alice"), laptop)
	hs.users = []headscale.User{oidcUser("alice")}

	mustSync(t, s)

	if len(hs.expired) != 0 {
		t.Errorf("expired nodes %v, want none", hs.expired)
	}
}

type editedWhileExpiring struct{ *fakeHeadscale }

func (f editedWhileExpiring) ExpireNode(ctx context.Context, id uint64) error {
	f.policy = `{"acls": []}`
	return f.fakeHeadscale.ExpireNode(ctx, id)
}

func TestSyncKeepsAPolicyEditMadeWhileNodesExpire(t *testing.T) {
	s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
	s.headscale = editedWhileExpiring{hs}

	mustSync(t, s)

	if hs.writes != 1 || !strings.Contains(hs.policy, "acls") {
		t.Errorf("policy written %d times:\n%s\nwant it written once, with the edit", hs.writes, hs.policy)
	}
}

func TestSyncChangesNothingWhenItCantReadWhoHasAccess(t *testing.T) {
	failure := errors.New("502 Bad Gateway")
	tests := map[string]struct {
		fail    func(*syncer, *fakeHeadscale)
		wantErr string
	}{
		"Authentik groups":        {func(s *syncer, _ *fakeHeadscale) { s.authentik.(*fakeAuthentik).err = failure }, "502"},
		"access group missing":    {func(s *syncer, _ *fakeHeadscale) { s.accessGroup = "vpn" }, `group "vpn" not found in Authentik`},
		"Headscale nodes":         {func(_ *syncer, hs *fakeHeadscale) { hs.nodesErr = failure }, "502"},
		"Headscale users":         {func(_ *syncer, hs *fakeHeadscale) { hs.usersErr = failure }, "502"},
		"Headscale pre-auth keys": {func(_ *syncer, hs *fakeHeadscale) { hs.keysErr = failure }, "502"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
			tt.fail(s, hs)

			err := s.sync(t.Context())

			if !errorContains(err, "refusing to sync: "+tt.wantErr) || len(hs.expired) != 0 || len(hs.expiredKeys) != 0 || hs.writes != 0 {
				t.Errorf("error %v, expired nodes %v and keys %v, policy written %d times; want %q, nothing expired and no write",
					err, hs.expired, hs.expiredKeys, hs.writes, tt.wantErr)
			}
		})
	}
}

func TestSyncKeepsExpiringAfterAFailure(t *testing.T) {
	s, hs, logs := newNodeSyncer(members("alice"),
		oidcNode(1, "phone", "bob"), oidcNode(2, "tablet", "bob"), oidcNode(3, "laptop", "alice"))
	hs.expireErr = map[uint64]error{1: errors.New("node not found")}
	hs.keys = []headscale.PreAuthKey{reusableKey(4, "bob"), reusableKey(5, "bob")}
	hs.expireKeyErr = map[uint64]error{4: errors.New("key not found")}

	err := s.sync(t.Context())

	if !errorContains(err, "pre-auth keys to expire: 1 of 2 failed, 0 weren't tried") || !errorContains(err, "nodes to expire: 1 of 2 failed, 0 weren't tried") ||
		!slices.Equal(hs.expired, []uint64{2}) || !slices.Equal(hs.expiredKeys, []uint64{5}) || hs.writes != 1 {
		t.Errorf("error %v, expired nodes %v and keys %v, policy written %d times; want both failures counted, node 2 and key 5 expired and the policy written",
			err, hs.expired, hs.expiredKeys, hs.writes)
	}
	for _, line := range []string{
		`level=ERROR msg="node may not have expired" node=phone owner=bob@example.com err="node not found"`,
		`level=ERROR msg="pre-auth key may not have expired" key=4 owner=bob@example.com err="key not found"`,
	} {
		if strings.Count(logs.String(), line) != 1 {
			t.Errorf("want %q logged once:\n%s", line, logs)
		}
	}
	if strings.Count(logs.String(), " expired\"") != 4 {
		t.Errorf("want two changes and two failures logged:\n%s", logs)
	}
}

func TestOneFailedExpiryFailsTheSync(t *testing.T) {
	failure := map[uint64]error{2: errors.New("502 Bad Gateway")}
	for kind, fail := range map[string]func(*fakeHeadscale){
		"node":         func(hs *fakeHeadscale) { hs.expireErr = failure },
		"pre-auth key": func(hs *fakeHeadscale) { hs.expireKeyErr = failure },
	} {
		s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
		hs.keys = []headscale.PreAuthKey{reusableKey(2, "bob")}
		fail(hs)

		if err := s.sync(t.Context()); err == nil || err.Error() != kind+"s to expire: 1 of 1 failed, 0 weren't tried" {
			t.Errorf("%s: error %v, want one failure", kind, err)
		}
	}
}

func TestSyncExpiresNodesWhenTheGroupSyncFails(t *testing.T) {
	tests := map[string]struct {
		fail    func(*fakeHeadscale)
		wantErr string
	}{
		"no policy loaded":     {func(hs *fakeHeadscale) { hs.policy = "" }, "is one loaded?"},
		"policy can't be read": {func(hs *fakeHeadscale) { hs.readErr = errors.New("500 Internal Server Error") }, "500"},
		"policy rejected":      {func(hs *fakeHeadscale) { hs.writeErr = errors.New("400 Bad Request") }, "400"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
			tt.fail(hs)

			err := s.sync(t.Context())

			if !errorContains(err, tt.wantErr) || !slices.Equal(hs.expired, []uint64{2}) || hs.writes != 0 {
				t.Errorf("error %v, expired %v, policy written %d times; want %q, node 2 expired and no write",
					err, hs.expired, hs.writes, tt.wantErr)
			}
		})
	}
}

type signsInWhileReading struct{ *fakeHeadscale }

func (f signsInWhileReading) Nodes(ctx context.Context) ([]headscale.Node, error) {
	f.users = append(f.users, oidcUser("carol"))
	f.nodes = append(f.nodes, oidcNode(2, "new", "carol"))
	return f.fakeHeadscale.Nodes(ctx)
}

func (f signsInWhileReading) PreAuthKeys(ctx context.Context) ([]headscale.PreAuthKey, error) {
	f.users = append(f.users, oidcUser("dave"))
	f.keys = append(f.keys, reusableKey(3, "dave"))
	return f.fakeHeadscale.PreAuthKeys(ctx)
}

func TestSyncReadsUsersAfterNodesAndKeys(t *testing.T) {
	s, hs, _ := newNodeSyncer(members("alice", "carol", "dave"), oidcNode(1, "laptop", "alice"))
	s.headscale = signsInWhileReading{hs}

	mustSync(t, s)
}

func TestHangingKeysDontKeepTheNodesConnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hs, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(9, "phone", "bob"))
		for id := range uint64(5) {
			hs.keys = append(hs.keys, reusableKey(id+1, "bob"))
		}
		hs.hangs = map[string]bool{"key 1": true, "key 2": true, "key 4": true, "key 5": true}
		start := time.Now()

		err := s.sync(t.Context())

		if took := time.Since(start); took != 20*time.Second || !errorContains(err, "pre-auth keys to expire: 2 of 5 failed, 3 weren't tried") {
			t.Errorf("error %v after %s, want 2 failures and 3 keys left after 20 s", err, took)
		}
		if !slices.Equal(hs.expired, []uint64{9}) || hs.writes != 1 {
			t.Errorf("expired nodes %v, policy written %d times; want node 9 and one write", hs.expired, hs.writes)
		}
		if got := strings.Count(logs.String(), `msg="pre-auth key may not have expired"`); got != 2 {
			t.Errorf("%d failures logged, want 2:\n%s", got, logs)
		}

		// The next sync starts with the keys that this one had no time for, and the one after it comes back to the others.
		err = s.sync(t.Context())

		if !slices.Equal(hs.expiredKeys, []uint64{3}) || !errorContains(err, "pre-auth keys to expire: 2 of 5 failed, 2 weren't tried") {
			t.Errorf("expired keys %v, error %v; want key 3, and 4 and 5 failed", hs.expiredKeys, err)
		}

		hs.hangs = nil
		mustSync(t, s)

		if !slices.Equal(hs.expiredKeys, []uint64{3, 1, 2, 3, 4, 5}) {
			t.Errorf("expired keys %v, want all in the last sync", hs.expiredKeys)
		}
	})
}

func TestHangingNodesDontKeepTheSameOthersConnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
		hs.hangs = map[string]bool{"node 2": true}
		for id := uint64(3); id <= 7; id++ {
			hs.nodes = append(hs.nodes, oidcNode(id, "phone", "bob"))
			hs.hangs[fmt.Sprint("node ", id)] = id != 7
		}

		first, second := s.sync(t.Context()), s.sync(t.Context())

		if !errorContains(first, "nodes to expire: 5 of 6 failed, 1 weren't tried") || second == nil || !slices.Equal(hs.expired, []uint64{7}) {
			t.Errorf("errors %v and %v, expired nodes %v; want node 7 expired by the second sync", first, second, hs.expired)
		}
	})
}

// Headscale takes up to half a second for each node.
func TestTheNextSyncExpiresTheNodeThatThereWasNoTimeFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
		for id := range uint64(100) {
			hs.nodes = append(hs.nodes, oidcNode(id+3, "phone", "bob"))
		}
		hs.expireTakes = 500 * time.Millisecond

		err := s.sync(t.Context())

		if !errorContains(err, "nodes to expire: 0 of 101 failed, 1 weren't tried") || len(hs.expired) != 100 {
			t.Errorf("error %v, %d nodes expired; want an error and 100", err, len(hs.expired))
		}

		hs.nodes = slices.DeleteFunc(hs.nodes, func(n headscale.Node) bool { return slices.Contains(hs.expired, n.ID) })
		mustSync(t, s)

		if len(hs.expired) != 101 || slices.Contains(hs.expired, 1) {
			t.Errorf("expired nodes %v, want all 101 of bob's", hs.expired)
		}
	})
}

func TestASyncTakesFourMinutesAtMost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hs, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"))
		hs.hangs = map[string]bool{"policy": true}
		for id := range uint64(20) {
			hs.nodes, hs.keys = append(hs.nodes, oidcNode(id+2, "phone", "bob")), append(hs.keys, reusableKey(id+2, "bob"))
			hs.hangs[fmt.Sprint("key ", id+2)], hs.hangs[fmt.Sprint("node ", id+2)] = true, true
		}
		hs.users = append(hs.users, oidcUser("bob"))
		s.authentik.(*fakeAuthentik).onRead = func() { time.Sleep(119 * time.Second) } // just in time
		start := time.Now()

		err := s.sync(t.Context())

		if took := time.Since(start); err == nil || took != 3*time.Minute+49*time.Second {
			t.Errorf("error %v after %s, want an error after 119, 50 and 60 s", err, took)
		}

		hs.hangs = map[string]bool{"nodes": true}
		start = time.Now()

		err = s.sync(t.Context())

		if took := time.Since(start); !errorContains(err, "refusing to sync: context deadline exceeded") || took != 2*time.Minute {
			t.Errorf("error %v after %s, want reading to end after 2 minutes", err, took)
		}
	})
}

// looksExpired does what Headscale does: a node looks expired as soon as the request arrives, even if it then fails.
type looksExpired struct {
	*fakeHeadscale
	asked []uint64
}

func (f *looksExpired) ExpireNode(ctx context.Context, id uint64) error {
	f.asked = append(f.asked, id)
	f.node(id).Expiry = new(time.Now())
	return f.fakeHeadscale.ExpireNode(ctx, id)
}

func (f *looksExpired) node(id uint64) *headscale.Node {
	return &f.nodes[slices.IndexFunc(f.nodes, func(n headscale.Node) bool { return n.ID == id })]
}

// newFailedNodeSyncer has made one sync, whose request to expire bob's phone, node 2, failed.
func newFailedNodeSyncer(t *testing.T) (*syncer, *looksExpired, *bytes.Buffer) {
	t.Helper()
	s, fake, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
	hs := &looksExpired{fakeHeadscale: fake}
	s.headscale = hs
	hs.expireErr = map[uint64]error{2: errors.New("database or disk is full")}
	if err := s.sync(t.Context()); err == nil || !slices.Equal(hs.asked, []uint64{2}) {
		t.Fatalf("error %v, asked to expire nodes %v; want an error about node 2", err, hs.asked)
	}
	hs.asked, hs.expireErr = nil, nil
	return s, hs, logs
}

func TestANodeWhoseExpiryFailedIsExpiredAgainOnlyIfItStillShouldBe(t *testing.T) {
	getsAccess := func(s *syncer, _ *looksExpired) { s.authentik.(*fakeAuthentik).access = members("alice", "bob") }
	accountHasOldIssuer := func(_ *syncer, hs *looksExpired) {
		hs.users[1], *hs.node(2).User = oldAccount("bob"), oldAccount("bob")
	}
	signsIn := func(_ *syncer, hs *looksExpired) { hs.node(2).Expiry = nil }
	for name, tt := range map[string]struct {
		changes []func(*syncer, *looksExpired)
		want    []uint64
	}{
		"nothing changed":                          {nil, []uint64{2}},
		"the node is gone":                         {[]func(*syncer, *looksExpired){func(_ *syncer, hs *looksExpired) { hs.nodes = hs.nodes[:1] }}, nil},
		"the node is tagged now":                   {[]func(*syncer, *looksExpired){func(_ *syncer, hs *looksExpired) { hs.node(2).Tags = []string{"tag:server"} }}, nil},
		"its owner has access again":               {[]func(*syncer, *looksExpired){getsAccess}, nil},
		"its owner has access again and signed in": {[]func(*syncer, *looksExpired){getsAccess, signsIn}, nil},
		"it belongs to a member's old account":     {[]func(*syncer, *looksExpired){getsAccess, accountHasOldIssuer}, nil},
		"its owner signed in without access":       {[]func(*syncer, *looksExpired){signsIn}, []uint64{2}},
	} {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newFailedNodeSyncer(t)
			for _, change := range tt.changes {
				change(s, hs)
			}

			mustSync(t, s)

			if !slices.Equal(hs.asked, tt.want) {
				t.Errorf("asked to expire nodes %v, want %v", hs.asked, tt.want)
			}
		})
	}
}

// Headscale may not have told the other nodes.
func TestANodeWhoseExpiryFailedIsExpiredAgainWhenItsOwnerLosesAccessAgain(t *testing.T) {
	s, hs, _ := newFailedNodeSyncer(t)
	s.authentik.(*fakeAuthentik).access = members("alice", "bob")
	mustSync(t, s)
	s.authentik.(*fakeAuthentik).access = members("alice")

	mustSync(t, s)

	if !slices.Equal(hs.asked, []uint64{2}) {
		t.Errorf("asked to expire nodes %v, want node 2", hs.asked)
	}
}

func TestANodeWhoseExpiryFailedIsStillExpiredAgainAfterASyncWithoutTimeForIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hs, _ := newFailedNodeSyncer(t)
		hs.hangs = map[string]bool{}
		for id := uint64(3); id <= 7; id++ {
			hs.nodes, hs.hangs[fmt.Sprint("node ", id)] = append(hs.nodes, oidcNode(id, "phone", "bob")), true
		}
		if err := s.sync(t.Context()); !errorContains(err, "nodes to expire: 5 of 6 failed, 1 weren't tried") || slices.Contains(hs.asked, 2) {
			t.Fatalf("error %v, asked to expire nodes %v; want no time for node 2", err, hs.asked)
		}
		hs.hangs = nil

		mustSync(t, s)

		if !slices.Contains(hs.asked, 2) {
			t.Errorf("asked to expire nodes %v, want also node 2", hs.asked)
		}
	})
}

func TestTheSyncFailsUntilTheNodeWhoseExpiryFailedIsExpired(t *testing.T) {
	s, hs, logs := newFailedNodeSyncer(t)
	hs.expireErr = map[uint64]error{2: errors.New("database or disk is full")}

	second := s.sync(t.Context())
	hs.expireErr = nil
	third, fourth := s.sync(t.Context()), s.sync(t.Context())

	if !errorContains(second, "nodes to expire: 1 of 1 failed") || third != nil || fourth != nil {
		t.Errorf("errors %v, %v and %v; want only the second sync to fail", second, third, fourth)
	}
	if !slices.Equal(hs.asked, []uint64{2, 2}) {
		t.Errorf("asked to expire nodes %v, want node 2 in the second and third sync", hs.asked)
	}
	if failed, made := strings.Count(logs.String(), `msg="node may not have expired"`), strings.Count(logs.String(), `msg="node expired"`); failed != 2 || made != 1 {
		t.Errorf("%d failures and %d changes logged, want 2 and 1:\n%s", failed, made, logs)
	}
}

func TestNodesWhoseExpiryFailedAreForgottenOnceTheyreExpiredGoneOrValidAgain(t *testing.T) {
	for name, change := range map[string]func(*syncer, *looksExpired){
		"expired": func(*syncer, *looksExpired) {},
		"gone":    func(_ *syncer, hs *looksExpired) { hs.nodes = hs.nodes[:1] },
		"valid again": func(s *syncer, hs *looksExpired) {
			s.authentik.(*fakeAuthentik).access = members("alice", "bob")
			hs.node(2).Expiry = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newFailedNodeSyncer(t)
			change(s, hs)

			mustSync(t, s)

			if len(s.failedNodes) != 0 {
				t.Errorf("still remembers nodes %v, want none", s.failedNodes)
			}
		})
	}
}

func TestNodesThatKeepFailingDontKeepANewOneConnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, fake, _ := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"), oidcNode(2, "phone", "bob"))
		hs := &looksExpired{fakeHeadscale: fake}
		s.headscale, hs.hangs = hs, map[string]bool{"node 2": true}
		for id := uint64(3); id <= 8; id++ {
			hs.nodes, hs.hangs[fmt.Sprint("node ", id)] = append(hs.nodes, oidcNode(id, "phone", "bob")), true
		}
		for range 3 { // 5 of the 7 nodes hang in each
			if err := s.sync(t.Context()); err == nil {
				t.Fatal("want the sync to fail")
			}
		}
		hs.nodes = append(hs.nodes, oidcNode(9, "tablet", "bob"))
		start := time.Now()

		first, second := s.sync(t.Context()), s.sync(t.Context())

		if took := time.Since(start); first == nil || second == nil || took != 100*time.Second {
			t.Errorf("errors %v and %v after %s, want two failures after 50 s each", first, second, took)
		}
		if !slices.Equal(hs.expired, []uint64{9}) {
			t.Errorf("expired nodes %v, want node 9 within two syncs", hs.expired)
		}
	})
}

func TestSortAfterStartsAfterTheLastID(t *testing.T) {
	for last, want := range map[uint64][]uint64{
		0: {1, 3, 5, math.MaxUint64}, 1: {3, 5, math.MaxUint64, 1}, 2: {3, 5, math.MaxUint64, 1}, 5: {math.MaxUint64, 1, 3, 5},
		9: {math.MaxUint64, 1, 3, 5}, math.MaxUint64: {1, 3, 5, math.MaxUint64},
	} {
		todo := []expiry{{id: 5}, {id: math.MaxUint64}, {id: 1}, {id: 3}}

		sortAfter(todo, last)

		for i, e := range todo {
			if e.id != want[i] {
				t.Errorf("after %d: %v, want %v", last, todo, want)
				break
			}
		}
	}
}

type groupList []authentik.Group

func (g groupList) Groups(context.Context, string, string) ([]authentik.Group, error) { return g, nil }

const oldIssuer = "https://old.test/application/o/headscale"

func oldAccount(username string) headscale.User {
	u := oidcUser(username)
	u.ProviderID = oldIssuer + "/" + username + "-uid"
	return u
}

// newTwoIssuerSyncer gives each user a node and a key with the same ID, starting at 1. dave is among Headscale's users, so
// the trust check passes once dave is in the access group.
func newTwoIssuerSyncer(groups []authentik.Group, users ...headscale.User) (*syncer, *fakeHeadscale, *bytes.Buffer) {
	hs := &fakeHeadscale{policy: `{}`, users: append([]headscale.User{oidcUser("dave")}, users...)}
	for i, u := range users {
		id := uint64(i + 1)
		hs.nodes = append(hs.nodes, headscale.Node{ID: id, GivenName: fmt.Sprint("node-", id), User: new(u)})
		hs.keys = append(hs.keys, headscale.PreAuthKey{ID: id, User: &u, Reusable: new(true)})
	}
	s, logs := newTestSyncer(nil, hs)
	s.authentik = groupList(groups)
	return s, hs, logs
}

// Each time, everyone is a member at the first sync, and the groups have changed by the second.
func TestSparingAnAccountUnderAnotherIssuerEndsWithAccess(t *testing.T) {
	access := func(usernames ...string) authentik.Group { return fakeGroup("headscale", members(usernames...)) }
	inactive := access("dave", "alice", "carol")
	inactive.Users[2].IsActive = new(false)
	child := fakeGroup("team", members("carol"))
	child.Parents = []string{"pk-headscale"}
	eng := fakeGroup("headscale-eng", members("alice", "carol"))
	carols := []uint64{3, 4}
	for name, tt := range map[string]struct {
		groups []authentik.Group
		want   []uint64
	}{
		"both are members":               {[]authentik.Group{access("dave", "alice", "carol")}, nil},
		"carol is in a child group":      {[]authentik.Group{access("dave", "alice"), child}, nil},
		"carol removed or deleted":       {[]authentik.Group{access("dave", "alice")}, carols},
		"carol deactivated":              {[]authentik.Group{inactive}, carols},
		"carol's group is no child now":  {[]authentik.Group{access("dave", "alice"), fakeGroup("team", members("carol"))}, carols},
		"carol is only in a synced one":  {[]authentik.Group{access("dave", "alice"), fakeGroup("headscale-ops", members("carol"))}, carols},
		"neither alice nor carol is one": {[]authentik.Group{access("dave")}, []uint64{1, 2, 3, 4}},
	} {
		t.Run(name, func(t *testing.T) {
			s, hs, _ := newTwoIssuerSyncer([]authentik.Group{access("dave", "alice", "carol"), eng},
				oldAccount("alice"), oidcUser("alice"), oldAccount("carol"), oidcUser("carol"))
			mustSync(t, s)
			if len(hs.expired) != 0 || len(hs.expiredKeys) != 0 {
				t.Fatalf("expired nodes %v and keys %v of members", hs.expired, hs.expiredKeys)
			}
			s.authentik = groupList(append(tt.groups, eng))

			mustSync(t, s)

			if !slices.Equal(hs.expired, tt.want) || !slices.Equal(hs.expiredKeys, tt.want) {
				t.Errorf("expired nodes %v and keys %v, want %v", hs.expired, hs.expiredKeys, tt.want)
			}
			if strings.Contains(hs.policy, oldIssuer) {
				t.Errorf("an account under the old issuer is in a policy group: %s", hs.policy)
			}
		})
	}
}

// Empty values never match, not even each other. Headscale leaves out an email that isn't verified. In place of a missing
// name, it sends the email or the provider ID.
func TestSparingNeedsTheUIDAndTheUsernameOrEmail(t *testing.T) {
	alice := authentik.Member{UID: "a-uid", Username: "alice", Email: "alice@example.com"}
	const id = oldIssuer + "/a-uid"
	for name, tt := range map[string]struct {
		member                  authentik.Member
		providerID, name, email string
		spared                  bool
	}{
		"username and email match":            {alice, id, "alice", "alice@example.com", true},
		"only the username matches":           {alice, id, "alice", "old@example.com", true},
		"only the email matches":              {alice, id, "old", "alice@example.com", true},
		"username matches, no email":          {alice, id, "alice", "", true},
		"email matches, no name":              {alice, id, "alice@example.com", "alice@example.com", true},
		"issuer starts with OIDC_ISSUER":      {alice, testIssuer + "/application/o/headscale/a-uid", "alice", "alice@example.com", true},
		"neither, as after a restored backup": {alice, id, "eve", "eve@example.com", false},
		"username in another case":            {alice, id, "Alice", "eve@example.com", false},
		"email in another case":               {alice, id, "eve", "Alice@example.com", false},
		"name is the member's email":          {alice, id, "alice@example.com", "eve@example.com", false},
		"email is the member's username":      {authentik.Member{UID: "a-uid", Username: "alice@example.com"}, id, "eve", "alice@example.com", false},
		"another uid":                         {alice, oldIssuer + "/b-uid", "alice", "alice@example.com", false},
		"uid is only the end of another":      {alice, oldIssuer + "/x-a-uid", "alice", "alice@example.com", false},
		"uid without an issuer":               {alice, "a-uid", "alice", "alice@example.com", false},
		"no provider ID":                      {alice, "", "alice", "alice@example.com", false},
		"no name and no email in Headscale":   {alice, id, id, "", false},
		"both without an email":               {authentik.Member{UID: "a-uid", Username: "alice"}, id, "eve", "", false},
		"both without a username":             {authentik.Member{UID: "a-uid", Email: "alice@example.com"}, id, "", "eve@example.com", false},
		"both without either":                 {authentik.Member{UID: "a-uid"}, id, "", "", false},
		"both without a uid":                  {authentik.Member{Username: "alice", Email: "alice@example.com"}, oldIssuer + "/", "alice", "alice@example.com", false},
	} {
		t.Run(name, func(t *testing.T) {
			groups := []authentik.Group{fakeGroup("headscale", append(members("dave"), tt.member))}
			s, hs, logs := newTwoIssuerSyncer(groups, headscale.User{Name: tt.name, Email: tt.email, Provider: &oidc, ProviderID: tt.providerID})

			mustSync(t, s)

			want, warnings := []uint64{1}, 0
			if tt.spared {
				want, warnings = nil, 1
			}
			if !slices.Equal(hs.expired, want) || !slices.Equal(hs.expiredKeys, want) {
				t.Errorf("expired nodes %v and keys %v, want %v", hs.expired, hs.expiredKeys, want)
			}
			if got := strings.Count(logs.String(), "level=WARN"); got != warnings {
				t.Errorf("%d warnings, want %d:\n%s", got, warnings, logs)
			}
		})
	}
}

func TestSyncWarnsOnceAboutEachSparedAccount(t *testing.T) {
	s, _, logs := newTwoIssuerSyncer([]authentik.Group{fakeGroup("headscale", members("dave", "alice", "carol"))},
		oldAccount("alice"), oldAccount("carol"), oidcUser("alice"))

	mustSync(t, s)
	mustSync(t, s)

	for _, owner := range []string{"alice", "carol"} {
		want := `level=WARN msg="not expiring devices and keys of a member's account under another issuer" owner=` + owner + "@example.com issuer=" + oldIssuer + "\n"
		if strings.Count(logs.String(), want) != 1 {
			t.Errorf("want %q logged once in two syncs:\n%s", want, logs)
		}
	}
	if got := strings.Count(logs.String(), "level=WARN"); got != 2 {
		t.Errorf("%d warnings, want none about alice's account under OIDC_ISSUER:\n%s", got, logs)
	}
}

func TestSparingGoesByTheListOfUsersNotByANodesCopyOfItsOwner(t *testing.T) {
	s, hs, _ := newTwoIssuerSyncer([]authentik.Group{fakeGroup("headscale", members("dave", "alice", "carol"))}, oldAccount("alice"), oldAccount("carol"))
	hs.nodes[0].User.Name, hs.nodes[0].User.Email = "old", "old@example.com"
	hs.users[2].Name, hs.users[2].Email = "eve", "eve@example.com"

	mustSync(t, s)

	if want := []uint64{2}; !slices.Equal(hs.expired, want) || !slices.Equal(hs.expiredKeys, want) {
		t.Errorf("expired nodes %v and keys %v, want only those of the account that is now eve's: %v", hs.expired, hs.expiredKeys, want)
	}
}

// Otherwise a wrong OIDC_ISSUER would pass the check, and every policy group would lose its members.
func TestASparedAccountDoesntPassTheTrustCheck(t *testing.T) {
	s, hs, _ := newTwoIssuerSyncer([]authentik.Group{fakeGroup("headscale", members("dave", "alice"))}, oldAccount("alice"), oidcUser("bob"))
	hs.users[0] = oldAccount("dave")

	err := s.sync(t.Context())

	if !errorContains(err, "is OIDC_ISSUER") || len(hs.expired) != 0 || len(hs.expiredKeys) != 0 || hs.writes != 0 {
		t.Errorf("error %v, expired nodes %v and keys %v, policy written %d times; want a refusal", err, hs.expired, hs.expiredKeys, hs.writes)
	}
}
