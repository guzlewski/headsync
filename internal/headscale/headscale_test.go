package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeHeadscale struct {
	policy  string
	expired []string
}

const nodesJSON = `{"nodes": [
	{"id": "1", "name": "Alice-Laptop", "givenName": "alice-laptop", "ipAddresses": ["100.64.0.1"],
	 "user": {"id": "1", "name": "alice", "email": "alice@example.com", "provider": "oidc", "providerId": "https://auth/1"},
	 "expiry": null, "createdAt": "2026-12-01T10:00:00Z", "online": true, "tags": []},
	{"id": "18446744073709551615", "name": "router", "givenName": "router",
	 "user": {"id": "2147455555", "name": "tagged-devices", "email": "", "provider": ""},
	 "expiry": "2027-01-01T00:00:00Z", "tags": ["tag:router"]},
	{"id": "3", "name": "orphan", "givenName": "orphan", "user": null, "expiry": null, "tags": []}
]}`

const usersJSON = `{"users": [
	{"id": "1", "name": "alice", "createdAt": "2026-12-01T10:00:00Z", "displayName": "Alice", "email": "alice@example.com",
	 "providerId": "https://auth/1", "provider": "oidc", "profilePicUrl": ""},
	{"id": "2", "name": "admin", "email": "", "providerId": "", "provider": ""}
]}`

const preAuthKeysJSON = `{"preAuthKeys": [
	{"user": {"id": "1", "name": "alice", "email": "alice@example.com", "providerId": "https://auth/1", "provider": "oidc"},
	 "id": "7", "key": "hskey-auth-abc-***", "reusable": true, "ephemeral": false, "used": false,
	 "expiration": "2027-01-01T00:00:00Z", "createdAt": "2026-12-01T10:00:00Z", "aclTags": []},
	{"user": null, "id": "8", "key": "hskey-auth-def-***", "reusable": false, "used": true, "aclTags": ["tag:ci"]}
]}`

// decodeBody keeps the exact field names: like Headscale, and unlike a struct, a map doesn't ignore their case.
func decodeBody(r *http.Request) map[string]string {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	return body
}

func (f *fakeHeadscale) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer api-key" {
		http.Error(w, "invalid key", http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/node":
		_, _ = w.Write([]byte(nodesJSON))
	case "GET /api/v1/preauthkey":
		_, _ = w.Write([]byte(preAuthKeysJSON))
	case "POST /api/v1/preauthkey/expire":
		f.expired = append(f.expired, "key "+decodeBody(r)["id"])
		_, _ = w.Write([]byte(`{}`))
	case "GET /api/v1/user":
		_, _ = w.Write([]byte(usersJSON))
	case "POST /api/v1/node/18446744073709551615/expire":
		f.expired = append(f.expired, "node 18446744073709551615")
		_, _ = w.Write([]byte(`{"node": {"id": "18446744073709551615"}}`))
	case "GET /api/v1/policy":
		_ = json.NewEncoder(w).Encode(map[string]string{"policy": f.policy, "updatedAt": "2026-12-17T12:00:00Z"})
	case "PUT /api/v1/policy":
		f.policy = decodeBody(r)["policy"]
		_ = json.NewEncoder(w).Encode(map[string]string{"policy": f.policy})
	default:
		http.NotFound(w, r)
	}
}

func newTestClient(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return New(base, "api-key")
}

func TestPolicyRoundTrip(t *testing.T) {
	fake := &fakeHeadscale{policy: `{"groups": {}}`}
	client := newTestClient(t, fake)

	got, err := client.Policy(t.Context())
	if err != nil || got != `{"groups": {}}` {
		t.Fatalf("Policy() = %q, %v", got, err)
	}
	if err := client.SetPolicy(t.Context(), "// new\n{}"); err != nil {
		t.Fatal(err)
	}
	if fake.policy != "// new\n{}" {
		t.Errorf("policy written: %q", fake.policy)
	}
}

func TestNodesDecodesHeadscaleJSON(t *testing.T) {
	client := newTestClient(t, &fakeHeadscale{})

	got, err := client.Nodes(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	expiry := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	want := []Node{
		{ID: 1, GivenName: "alice-laptop", Tags: []string{}, User: &User{Name: "alice", Email: "alice@example.com", Provider: new("oidc"), ProviderID: "https://auth/1"}},
		{ID: 18446744073709551615, GivenName: "router", Tags: []string{"tag:router"}, Expiry: &expiry, User: &User{Name: "tagged-devices", Provider: new("")}},
		{ID: 3, GivenName: "orphan", Tags: []string{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Nodes() = %+v\nwant %+v", got, want)
	}
}

func TestUsersDecodesHeadscaleJSON(t *testing.T) {
	client := newTestClient(t, &fakeHeadscale{})

	got, err := client.Users(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := []User{
		{Name: "alice", Email: "alice@example.com", Provider: new("oidc"), ProviderID: "https://auth/1"},
		{Name: "admin", Provider: new("")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Users() = %+v\nwant %+v", got, want)
	}
}

func TestExpireNode(t *testing.T) {
	fake := &fakeHeadscale{}
	client := newTestClient(t, fake)

	if err := client.ExpireNode(t.Context(), math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	if want := []string{"node 18446744073709551615"}; !slices.Equal(fake.expired, want) {
		t.Errorf("expired %q, want %q", fake.expired, want)
	}
}

func TestPreAuthKeysDecodesHeadscaleJSON(t *testing.T) {
	client := newTestClient(t, &fakeHeadscale{})

	got, err := client.PreAuthKeys(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	expiration := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	want := []PreAuthKey{
		{ID: 7, User: &User{Name: "alice", Email: "alice@example.com", Provider: new("oidc"), ProviderID: "https://auth/1"},
			Tags: []string{}, Reusable: new(true), Expiration: &expiration},
		{ID: 8, Tags: []string{"tag:ci"}, Reusable: new(false), Used: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("PreAuthKeys() = %+v\nwant %+v", got, want)
	}
}

func TestExpirePreAuthKey(t *testing.T) {
	fake := &fakeHeadscale{}
	client := newTestClient(t, fake)

	if err := client.ExpirePreAuthKey(t.Context(), math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	if want := []string{"key 18446744073709551615"}; !slices.Equal(fake.expired, want) {
		t.Errorf("expired %q, want %q", fake.expired, want)
	}
}

func TestExpirePreAuthKeyNamesTheKeyInErrors(t *testing.T) {
	client := newTestClient(t, http.NotFoundHandler())

	if err := client.ExpirePreAuthKey(t.Context(), 7); err == nil || !strings.Contains(err.Error(), "pre-auth key 7: ") {
		t.Errorf("error %v, want one that names key 7", err)
	}
}

const (
	goodUser = `{"provider": ""}`
	goodNode = `{"id": "1", "tags": [], "user": ` + goodUser + `}`
	goodKey  = `{"id": "1", "reusable": false, "user": ` + goodUser + `}`
)

func TestListsFailWithoutTheListOrANeededField(t *testing.T) {
	const noList, incomplete = "no list of ", "entry 2 in Headscale's list of "
	for body, want := range map[string]struct{ nodes, users, keys string }{
		`{}`:   {noList, noList, noList},
		`null`: {noList, noList, noList},
		`{"nodes": null, "users": null, "preAuthKeys": null}`:                                                                                   {noList, noList, noList},
		`{"nodes": [], "users": [], "preAuthKeys": []}`:                                                                                         {},
		`{"nodes": [` + goodNode + `, {"tags": []}], "users": [], "preAuthKeys": [` + goodKey + `, {"reusable": true}]}`:                        {incomplete, "", incomplete},
		`{"nodes": [` + goodNode + `, {"id": "0", "tags": []}], "users": [], "preAuthKeys": [` + goodKey + `, {"id": null, "reusable": true}]}`: {incomplete, "", incomplete},
		`{"nodes": [` + goodNode + `, {"id": "2"}], "users": [], "preAuthKeys": [` + goodKey + `, {"id": "2", "used": true}]}`:                  {incomplete, "", incomplete},
		// A user must have a provider, also as an owner. An owner can be null, which is another case.
		`{"nodes": [` + goodNode + `, {"id": "2", "tags": [], "user": {"name": "bob"}}], "users": [` + goodUser + `, {"name": "bob"}], "preAuthKeys": [` + goodKey + `, {"id": "2", "reusable": true, "user": {"name": "bob"}}]}`:          {incomplete, incomplete, incomplete},
		`{"nodes": [` + goodNode + `, {"id": "2", "tags": [], "user": {"provider": null}}], "users": [` + goodUser + `, {"provider": null}], "preAuthKeys": [` + goodKey + `, {"id": "2", "reusable": true, "user": {"provider": null}}]}`: {incomplete, incomplete, incomplete},
		`{"nodes": [` + goodNode + `, {"id": "2", "tags": [], "user": null}], "users": [` + goodUser + `], "preAuthKeys": [` + goodKey + `, {"id": "2", "reusable": true, "user": null}]}`:                                                 {},
		`{"nodes": [` + goodNode + `], "users": [], "preAuthKeys": [` + goodKey + `]}`: {},
	} {
		client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		_, nodes := client.Nodes(t.Context())
		_, users := client.Users(t.Context())
		_, keys := client.PreAuthKeys(t.Context())
		for _, got := range []struct {
			list, want string
			err        error
		}{{"nodes", want.nodes, nodes}, {"users", want.users, users}, {"pre-auth keys", want.keys, keys}} {
			if (got.err == nil) != (got.want == "") || got.err != nil && !strings.Contains(got.err.Error(), got.want+got.list) {
				t.Errorf("%s: %s: error %v, want %q", body, got.list, got.err, got.want)
			}
		}
	}
}

func TestPreAuthKeyUsable(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		key  PreAuthKey
		want bool
	}{
		{"unused, no expiration", PreAuthKey{Reusable: new(false)}, true},
		{"used once", PreAuthKey{Reusable: new(false), Used: true}, false},
		{"reusable and used", PreAuthKey{Reusable: new(true), Used: true}, true},
		{"expires later", PreAuthKey{Reusable: new(false), Expiration: new(now.Add(time.Minute))}, true},
		{"expires now", PreAuthKey{Reusable: new(false), Expiration: new(now)}, false},
		{"zero expiration, which Headscale treats as passed", PreAuthKey{Reusable: new(false), Expiration: new(time.Time{})}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.key.Usable(now); got != tt.want {
				t.Errorf("Usable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNodeExpired(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name   string
		expiry *time.Time
		want   bool
	}{
		{"no expiry", nil, false},
		{"zero time, which Headscale treats as no expiry", new(time.Time{}), false},
		{"in the future", new(now.Add(time.Minute)), false},
		{"now", new(now), true},
		{"in the past", new(now.Add(-time.Minute)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (Node{Expiry: tt.expiry}).Expired(now); got != tt.want {
				t.Errorf("Expired() = %v, want %v", got, tt.want)
			}
		})
	}
}

// callAll returns the error of every call.
func callAll(ctx context.Context, client *Client) map[string]error {
	_, nodes := client.Nodes(ctx)
	_, users := client.Users(ctx)
	_, keys := client.PreAuthKeys(ctx)
	_, policy := client.Policy(ctx)
	return map[string]error{
		"nodes": nodes, "users": users, "keys": keys, "policy": policy, "set policy": client.SetPolicy(ctx, "{}"),
		"expire node": client.ExpireNode(ctx, math.MaxUint64), "expire key": client.ExpirePreAuthKey(ctx, 7),
	}
}

func TestEveryCallReportsAFailedRequest(t *testing.T) {
	client := newTestClient(t, http.NotFoundHandler())

	for name, err := range callAll(t.Context(), client) {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestOnlyAListThatHeadscaleCantSendPointsToTheREADME(t *testing.T) {
	const (
		oversized = `the list is over 4 MiB, which Headscale 0.29 can't send, see "Recover from an oversized list" in the README: `
		yearZero  = `a node expires in the year 0, which Headscale 0.29 can't send, see "Recover from an expiry in the year 0" in the README: `
	)
	for name, tt := range map[string]struct {
		status int
		body   string
		hint   string
		calls  []string // those that give the hint
	}{
		// The README's steps don't help with a policy that's too large.
		"over 4 MiB":              {429, `{"code":8, "message":"grpc: received message larger than max (4539841 vs. 4194304)", "details":[]}`, oversized, []string{"nodes", "users", "keys"}},
		"0.30, too many requests": {429, `{"code":8,"message":"Too Many Requests","details":[]}`, "", nil},
		"a proxy's rate limit":    {429, "Too Many Requests", "", nil},

		// The space after "proto:" depends on the build.
		"0.29.8, year 0": {500, "{\"code\":2, \"message\":\"proto:\u00a0google.protobuf.Timestamp: seconds out of range -62154086400\", \"details\":[]}", yearZero, []string{"nodes"}},
		"0.29.9, year 0": {500, `{"code":2, "message":"proto: google.protobuf.Timestamp: seconds out of range -62154086400", "details":[]}`, yearZero, []string{"nodes"}},
		"year 10000":     {500, `{"code":2, "message":"proto: google.protobuf.Timestamp: seconds out of range 253402351199", "details":[]}`, "", nil},
		"no policy":      {500, `{"code":2, "message":"loading ACL from database: acl policy not found", "details":[]}`, "", nil},
		"another 500":    {500, `{"code":2, "message":"database is locked", "details":[]}`, "", nil},
		"a proxy's 500":  {500, "Internal Server Error", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))

			for call, err := range callAll(t.Context(), client) {
				hint := ""
				if slices.Contains(tt.calls, call) {
					hint = tt.hint
				}
				msg, answer := fmt.Sprint(err), fmt.Sprintf("%d %s: %q", tt.status, http.StatusText(tt.status), tt.body)
				if !strings.HasPrefix(msg, hint) || strings.Contains(msg, "README") != (hint != "") || !strings.HasSuffix(msg, answer) {
					t.Errorf("%s: error %s, want the hint %q and the answer %s", call, msg, hint, answer)
				}
			}
		})
	}
}

func TestEveryCallStopsWhenItsContextIsCancelled(t *testing.T) {
	client := newTestClient(t, &fakeHeadscale{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for name, err := range callAll(ctx, client) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: error %v, want context.Canceled", name, err)
		}
	}
}
