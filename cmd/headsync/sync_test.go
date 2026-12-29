package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"
)

func TestSyncWritesMembersByTheirProviderIDs(t *testing.T) {
	carol := authentik.Member{UID: "carol-uid", Username: "carol"} // has no email and has never signed in
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{
		"admin": {carol, member("bob"), member("alice"), carol},
		"empty": {},
	}}
	hs := &fakeHeadscale{
		policy: "{\n  \"groups\": {\n    \"group:admin\": [],\n    \"group:server\": [\"old@example.com\", \"https://sso.test/dave-uid@\", // dave\n    ]\n  }\n}",
	}
	s, logs := newTestSyncer(ak, hs)

	mustSync(t, s)

	want := `{
	"groups": {
		"group:admin": [
			"https://sso.test/alice-uid@", // alice@example.com
			"https://sso.test/bob-uid@", // bob@example.com
			"https://sso.test/carol-uid@", // carol
		],
		"group:empty":  [],
		"group:server": [],
	},
}
`
	if hs.policy != want || hs.writes != 1 {
		t.Errorf("policy written %d times:\n%s\nwant:\n%s", hs.writes, hs.policy, want)
	}
	for _, line := range []string{
		`msg="group changed" group=group:admin from=[] to="[alice@example.com bob@example.com carol]"` + "\n",
		`msg="group changed" group=group:server from="[dave old@example.com]" to=[]` + "\n",
	} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("logs lack %q:\n%s", line, logs)
		}
	}
	if got := strings.Count(logs.String(), `msg="group change`); got != 2 {
		t.Errorf("%d changes logged, made or failed, want 2:\n%s", got, logs)
	}
}

// A synced group that the token can't see looks the same.
func TestSyncEmptiesAGroupMissingInAuthentikButExpiresNothing(t *testing.T) {
	s, hs, logs := newNodeSyncer(members("alice"), oidcNode(1, "laptop", "alice"))
	hs.policy = `{"groups": {"group:ops": ["https://sso.test/alice-uid@"]}}`

	mustSync(t, s)

	if !strings.Contains(hs.policy, `"group:ops": []`) || len(hs.expired) != 0 {
		t.Errorf("expired nodes %v, policy:\n%s\nwant no node expired, and no member in group:ops", hs.expired, hs.policy)
	}
	if line := `msg="group changed" group=group:ops from=[https://sso.test/alice-uid@] to=[]`; !strings.Contains(logs.String(), line) {
		t.Errorf("logs lack %q:\n%s", line, logs)
	}
}

func TestSyncUpdatesOutdatedCommentsSilently(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"admin": members("alice")}}
	want := "{\"groups\": {\n\t\"group:admin\": [\n\t\t\"https://sso.test/alice-uid@\", // alice@example.com\n\t],\n}}\n"
	hs := &fakeHeadscale{
		policy: strings.Replace(want, "alice@example.com", "alice@old.example.com", 1),
		users:  []headscale.User{oidcUser("alice")},
	}
	s, logs := newTestSyncer(ak, hs)

	mustSync(t, s)
	mustSync(t, s)

	if hs.policy != want || hs.writes != 1 || logs.Len() != 0 {
		t.Errorf("policy written %d times:\n%s\nwant once:\n%s\nlogs, want none:\n%s", hs.writes, hs.policy, want, logs)
	}
}

func TestSyncDryRunOnlyLogs(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"admin": members("alice")}}
	hs := &fakeHeadscale{policy: `{"groups": {"group:admin": []}}`}
	s, logs := newTestSyncer(ak, hs)
	s.dryRun = true

	mustSync(t, s)

	if hs.writes != 0 {
		t.Errorf("dry run wrote the policy %d times", hs.writes)
	}
	if line := "group=group:admin from=[] to=[alice@example.com] dry_run=true"; !strings.Contains(logs.String(), line) {
		t.Errorf("logs lack %q:\n%s", line, logs)
	}
}

func TestSyncSkipsGroupsWithInvalidNames(t *testing.T) {
	ak := &fakeAuthentik{prefix: "vpn-", groups: map[string][]authentik.Member{
		"":         members("alice"),
		"a/b":      members("alice"),
		"a b":      members("alice"),
		`a"b`:      members("alice"),
		"Ops_1.eu": members("alice"),
	}}
	hs := &fakeHeadscale{policy: `{"groups": {"group:x": []}}`}
	s, logs := newTestSyncer(ak, hs)
	s.prefix = "vpn-"

	mustSync(t, s)

	want := "{\"groups\": {\n\t\"group:Ops_1.eu\": [\n\t\t\"https://sso.test/alice-uid@\", // alice@example.com\n\t],\n\t\"group:x\": [],\n}}\n"
	if hs.policy != want {
		t.Errorf("policy %s, want %s", hs.policy, want)
	}
	if line := `msg="skipping Authentik group: invalid policy group name after the prefix" group=vpn-a/b`; !strings.Contains(logs.String(), line) {
		t.Errorf("logs lack %q:\n%s", line, logs)
	}
	if got := strings.Count(logs.String(), "skipping Authentik group"); got != 4 {
		t.Errorf("%d groups skipped, want 4:\n%s", got, logs)
	}
	if want := []string{"headscale", "vpn-"}; !slices.Equal(ak.asked, want) {
		t.Errorf("asked for the access group and prefix %q, want %q", ak.asked, want)
	}
}

func TestSyncNeverMakesTheAccessGroupAPolicyGroup(t *testing.T) {
	access := fakeGroup("headscale-users", members("alice", "bob"))
	child, otherCase := fakeGroup("headscale-user", members("carol")), fakeGroup("headscale-Users", members("alice"))
	child.Parents = []string{access.PK}
	hs := &fakeHeadscale{policy: `{"groups": {"group:users": ["old@example.com"]}}`}
	s, logs := newTestSyncer(nil, hs)
	s.authentik, s.accessGroup = fakeGroups{access, child, otherCase}, "headscale-users"

	mustSync(t, s)
	mustSync(t, s)

	want := `{"groups": {
	"group:Users": [
		"https://sso.test/alice-uid@", // alice@example.com
	],
	"group:user": [
		"https://sso.test/carol-uid@", // carol@example.com
	],
	"group:users": [],
}}
`
	if hs.policy != want {
		t.Errorf("policy:\n%s\nwant:\n%s", hs.policy, want)
	}
	line := `msg="skipping Authentik group: it's the access group" group=headscale-users`
	if got := strings.Count(logs.String(), line); got != 1 {
		t.Errorf("logged %d times %q, want once:\n%s", got, line, logs)
	}
}

func TestSyncWarnsIfNoPolicyGroupHasAGroupInAuthentik(t *testing.T) {
	tests := map[string]struct {
		prefix, policy string
		want           int
	}{
		"prefix in the wrong case":  {"Headscale-", `{"groups": {"group:admins": ["alice@example.com"]}}`, 1},
		"prefix too short":          {"headscale", `{"groups": {"group:admins": ["alice@example.com"]}}`, 1},
		"policy already emptied":    {"Headscale-", `{"groups": {"group:admins": []}}`, 1},
		"policy without groups":     {"Headscale-", `{}`, 0},
		"one of three has a group":  {"headscale-", `{"groups": {"group:aaa": [], "group:admins": [], "group:retired": []}}`, 0},
		"its group has no members":  {"headscale-", `{"groups": {"group:empty": ["alice@example.com"]}}`, 0},
		"only the access group has": {"heads", `{"groups": {"group:cale": ["alice@example.com"]}}`, 1},
	}
	for name, tt := range tests {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, dry run %v", name, dryRun), func(t *testing.T) {
				ak := &fakeAuthentik{groups: map[string][]authentik.Member{"admins": members("alice"), "empty": {}}}
				s, logs := newTestSyncer(ak, &fakeHeadscale{policy: tt.policy})
				s.prefix, s.dryRun = tt.prefix, dryRun

				mustSync(t, s)
				mustSync(t, s)

				line := `level=WARN msg="none of the policy's groups has a group in Authentik (is GROUP_PREFIX right?)" prefix=` + tt.prefix + "\n"
				if got := strings.Count(logs.String(), line); got != tt.want {
					t.Errorf("%d times %q, want %d:\n%s", got, line, tt.want, logs)
				}
			})
		}
	}
}

func TestSyncLogsEachWarningOnce(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"ops": members("bob"), "dev": members("bob")}, access: members("alice")}
	s, logs := newTestSyncer(ak, &fakeHeadscale{policy: `{}`})

	mustSync(t, s)
	ak.groups["ops"] = members("bob", "carol")
	mustSync(t, s)

	for _, warning := range []string{
		"group=headscale-ops member=bob@example.com",
		"group=headscale-dev member=bob@example.com",
		"group=headscale-ops member=carol@example.com",
	} {
		if got := strings.Count(logs.String(), warning); got != 1 {
			t.Errorf("warned %d times about %s, want once:\n%s", got, warning, logs)
		}
	}
}

func TestSyncLogsARepeatedWarningForDebugging(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"ops": members("bob")}, access: members("alice")}
	s, _ := newTestSyncer(ak, &fakeHeadscale{policy: `{}`})
	logs := logForDebugging(s)

	mustSync(t, s)
	mustSync(t, s)
	mustSync(t, s)

	for level, want := range map[string]int{"WARN": 1, "DEBUG": 2} {
		line := "level=" + level + ` msg="skipping Authentik group member: not in the access group" group=headscale-ops member=bob@example.com` + "\n"
		if got := strings.Count(logs.String(), line); got != want {
			t.Errorf("%d times %q, want %d:\n%s", got, line, want, logs)
		}
	}
}

func TestSyncWarnsAgainIfTheCauseComesBack(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"ops": members("bob"), "dev": members("bob")}, access: members("alice")}
	s, logs := newTestSyncer(ak, &fakeHeadscale{policy: `{}`})

	mustSync(t, s)
	ak.groups["ops"] = nil
	mustSync(t, s)
	ak.groups["ops"] = members("bob")
	mustSync(t, s)

	for group, want := range map[string]int{"ops": 2, "dev": 1} {
		if got := strings.Count(logs.String(), "group=headscale-"+group+" member=bob@example.com"); got != want {
			t.Errorf("warned %d times about %s, want %d:\n%s", got, group, want, logs)
		}
	}
}

// A sync that fails may not get to all of the warnings. Their causes are still there.
func TestFailedSyncsDontRepeatWarnings(t *testing.T) {
	failure := errors.New("502 Bad Gateway")
	for name, fail := range map[string]func(*fakeAuthentik, *fakeHeadscale, error){
		"Authentik can't be read":  func(ak *fakeAuthentik, _ *fakeHeadscale, err error) { ak.err = err },
		"the policy can't be read": func(_ *fakeAuthentik, hs *fakeHeadscale, err error) { hs.readErr = err },
		"the policy is rejected":   func(_ *fakeAuthentik, hs *fakeHeadscale, err error) { hs.policy, hs.writeErr = `{}`, err },
	} {
		t.Run(name, func(t *testing.T) {
			ak := &fakeAuthentik{groups: map[string][]authentik.Member{"ops": members("bob")}, access: members("alice")}
			hs := &fakeHeadscale{policy: `{}`}
			s, logs := newTestSyncer(ak, hs)

			for _, result := range []error{failure, failure, nil, failure, nil} {
				fail(ak, hs, result)
				if err := s.sync(t.Context()); !errors.Is(err, result) {
					t.Fatalf("error %v, want %v", err, result)
				}
			}

			if got := strings.Count(logs.String(), "group=headscale-ops member=bob@example.com"); got != 1 {
				t.Errorf("warned %d times, want once:\n%s", got, logs)
			}
		})
	}
}

func TestSyncLogsARewriteThatChangesNoMembersForDebugging(t *testing.T) {
	const written = "{\"groups\": {\n\t\"group:admin\": [\n\t\t\"https://sso.test/alice-uid@\", // alice@example.com\n\t],\n}}\n"
	tests := map[string]struct {
		policy   string
		writeErr error
		dryRun   bool
		want     string // empty if nothing is to be logged
	}{
		"other format":              {policy: `{"groups": {"group:admin": ["https://sso.test/alice-uid@"]}}`, want: "dry_run=false"},
		"other format in a dry run": {policy: `{"groups": {"group:admin": ["https://sso.test/alice-uid@"]}}`, dryRun: true, want: "dry_run=true"},
		"rejected":                  {policy: `{"groups": {"group:admin": ["https://sso.test/alice-uid@"]}}`, writeErr: errors.New("invalid policy")},
		"other members":             {policy: `{"groups": {"group:admin": []}}`},
		"nothing to write":          {policy: written},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hs := &fakeHeadscale{policy: tt.policy, writeErr: tt.writeErr}
			s, _ := newTestSyncer(&fakeAuthentik{groups: map[string][]authentik.Member{"admin": members("alice")}}, hs)
			s.dryRun = tt.dryRun
			logs := logForDebugging(s)

			if err := s.sync(t.Context()); !errors.Is(err, tt.writeErr) {
				t.Fatal(err)
			}

			const msg = `level=DEBUG msg="policy rewritten, no members changed" `
			if got := strings.Contains(logs.String(), msg+tt.want); got != (tt.want != "") {
				t.Errorf("logged %v, want %q:\n%s", got, tt.want, logs)
			}
		})
	}
}

func TestSyncLogsChangesOnlyOnceWritten(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"admin": members("alice")}}
	hs := &fakeHeadscale{policy: `{"groups": {"group:ops": ["bob@example.com"]}}`, writeErr: errors.New("invalid policy")}
	s, logs := newTestSyncer(ak, hs)

	err := s.sync(t.Context())

	if !errorContains(err, "invalid policy") || strings.Contains(logs.String(), "group changed") {
		t.Errorf("error %v, logs:\n%s\nwant the error and no change logged as made", err, logs)
	}
	for _, change := range []string{"group=group:admin from=[] to=[alice@example.com]", "group=group:ops from=[bob@example.com] to=[]"} {
		if line := `level=ERROR msg="group change may not have been written" ` + change; strings.Count(logs.String(), line) != 1 {
			t.Errorf("want %q logged once:\n%s", line, logs)
		}
	}
}

func TestSyncLeavesMembersOutsideTheAccessGroupOutOfThePolicy(t *testing.T) {
	ak := &fakeAuthentik{
		groups: map[string][]authentik.Member{"admin": members("alice", "bob")},
		access: members("alice"),
	}
	ak.groups["admin"] = append(ak.groups["admin"], authentik.Member{UID: "carol-uid", Username: "carol"})
	hs := &fakeHeadscale{policy: `{"groups": {}}`}
	s, logs := newTestSyncer(ak, hs)

	mustSync(t, s)

	line := `msg="skipping Authentik group member: not in the access group" group=headscale-admin member=bob@example.com`
	if !strings.Contains(logs.String(), line) {
		t.Errorf("logs lack %q:\n%s", line, logs)
	}
	if !strings.Contains(logs.String(), "member=carol\n") {
		t.Errorf("logs lack carol, who has no email:\n%s", logs)
	}
	if strings.Contains(hs.policy, "bob") || !strings.Contains(hs.policy, "alice-uid") {
		t.Errorf("policy:\n%s\nwant only alice", hs.policy)
	}
}

func TestAnEmptyAccessGroupLetsNobodyIntoThePolicyBeforeTheFirstSignIn(t *testing.T) {
	ak := &fakeAuthentik{groups: map[string][]authentik.Member{"admin": members("bob")}, access: []authentik.Member{}}
	hs := &fakeHeadscale{policy: `{"groups": {}}`}
	s, _ := newTestSyncer(ak, hs)

	mustSync(t, s)

	if !strings.Contains(hs.policy, `"group:admin": []`) {
		t.Errorf("policy:\n%s\nwant group:admin empty", hs.policy)
	}
}
