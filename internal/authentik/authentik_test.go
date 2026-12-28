package authentik

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const testToken = "authentik-token"

func member(username string) Member {
	return Member{UID: username + "-uid", Username: username, Email: username + "@example.com"}
}

func user(username string, isActive bool) User {
	return User{PK: int(crc32.ChecksumIEEE([]byte(username))), Member: member(username), IsActive: &isActive}
}

func active(username string) User   { return user(username, true) }
func inactive(username string) User { return user(username, false) }

// group sorts its members by their numbers, as Authentik does.
func group(name string, users ...User) Group {
	slices.SortFunc(users, func(a, b User) int { return cmp.Compare(a.PK, b.PK) })
	g := Group{PK: "pk-" + name, Name: name, Parents: []string{}, MemberPKs: []int{}, Users: append([]User{}, users...)}
	for _, u := range users {
		g.MemberPKs = append(g.MemberPKs, u.PK)
	}
	return g
}

func child(g Group, parents ...string) Group {
	for _, parent := range parents {
		g.Parents = append(g.Parents, "pk-"+parent)
	}
	return g
}

// fakeAuthentik lists the groups two per page, so the list spans several pages, and also serves each one alone. It sends
// the members' details only when asked to, as Authentik does with include_users. A group without Children gets those that
// name it as a parent.
type fakeAuthentik struct {
	groups   map[string]Group
	requests []string
}

func newFakeAuthentik(groups ...Group) *fakeAuthentik {
	f := &fakeAuthentik{groups: map[string]Group{}}
	for _, g := range groups {
		f.groups[g.Name] = g
	}
	return f
}

func (f *fakeAuthentik) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	f.requests = append(f.requests, strings.TrimPrefix(r.URL.Path, "/api/v3/core/groups/")+"?"+r.URL.RawQuery)
	query := r.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	var results []Group
	for _, name := range slices.Sorted(maps.Keys(f.groups)) {
		g := f.groups[name]
		if g.Children == nil {
			g.Children = f.childrenOf(g)
		}
		if query.Get("include_users") != "true" {
			g.Users = nil
		}
		if r.URL.Path == "/api/v3/core/groups/"+g.PK+"/" {
			_ = json.NewEncoder(w).Encode(g)
			return
		}
		results = append(results, g)
	}
	if r.URL.Path != "/api/v3/core/groups/" {
		http.NotFound(w, r)
		return
	}
	page, _ := strconv.Atoi(query.Get("page"))
	start := min((page-1)*2, len(results))
	end := min(start+2, len(results))
	next := 0
	if end < len(results) {
		next = page + 1
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results[start:end], "pagination": map[string]any{"next": next, "count": len(results)}})
}

func (f *fakeAuthentik) childrenOf(g Group) []string {
	children := []string{}
	for _, name := range slices.Sorted(maps.Keys(f.groups)) {
		if slices.Contains(f.groups[name].Parents, g.PK) {
			children = append(children, f.groups[name].PK)
		}
	}
	return children
}

// read reads the groups for the access group headscale and the prefix headscale-.
func read(t *testing.T, handler http.Handler) ([]Group, error) {
	t.Helper()
	return newTestClient(t, handler, testToken).Groups(t.Context(), "headscale", "headscale-")
}

func newTestClient(t *testing.T, handler http.Handler, token string) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return New(base, token)
}

func TestGroupsReadsTheUsedGroupsOfEveryPageWithTheirMembers(t *testing.T) {
	used := []Group{
		child(group("a", active("alice"), inactive("bob")), "headscale"),
		child(group("below-a", active("carol"), active("alice")), "a"),
		group("headscale", active("alice")),
		child(group("headscale-dev", active("dave")), "elsewhere"),
		child(group("headscale-empty"), "headscale"),
	}
	fake := newFakeAuthentik(append(used, group("Headscale", active("erin")), group("other", active("erin")), child(group("z", active("erin")), "other"))...)

	got, err := read(t, fake)

	for i := range got {
		got[i].Children = nil
	}
	if err != nil || !reflect.DeepEqual(sortedByName(got), sortedByName(used)) {
		t.Errorf("Groups() = %v, %v; want %v", got, err, used)
	}
}

// Otherwise a user with very large details, who's in many groups, would make Authentik send them once for each group.
func TestGroupsSkipsTheDetailsOfGroupsWithoutNewMembers(t *testing.T) {
	groups := []Group{group("headscale", active("alice"), active("mallory")), group("other", active("mallory"), active("erin"))}
	for i := range 20 {
		groups = append(groups, child(group(fmt.Sprint("headscale-", i), active("mallory")), "headscale"))
	}
	fake := newFakeAuthentik(append(groups, group("headscale-x", active("mallory"), active("bob")))...)

	_, err := read(t, fake)

	details := slices.DeleteFunc(slices.Clone(fake.requests), func(r string) bool { return strings.HasPrefix(r, "?") })
	if want := []string{"pk-headscale/?include_users=true", "pk-headscale-x/?include_users=true"}; err != nil || !slices.Equal(details, want) {
		t.Errorf("requests for details %q, error %v; want %q", details, err, want)
	}
}

func TestGroupsAsksFor100GroupsPerPageWithoutDetails(t *testing.T) {
	fake := newFakeAuthentik(group("headscale", active("alice")))

	_, err := read(t, fake)

	const list = "?include_users=false&page=1&page_size=100"
	if want := []string{list, list, "pk-headscale/?include_users=true"}; err != nil || !slices.Equal(fake.requests, want) {
		t.Errorf("requests %q, error %v; want %q", fake.requests, err, want)
	}
}

// These have every field that Authentik 2026.11.1 sends, see GroupSerializer in core/api/groups.py. The fake above
// encodes the structs that the client decodes, so it can't notice a wrong JSON name.
const (
	listJSON = `{
	"pagination": {"next": 0, "previous": 0, "count": 2, "current": 1, "total_pages": 1, "start_index": 1, "end_index": 2},
	"results": [
		{"pk": "0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c", "num_pk": 15275, "name": "headscale", "is_superuser": false,
		 "parents": [], "parents_obj": null, "users": [5, 6], "users_obj": null, "attributes": {}, "roles": [],
		 "roles_obj": [], "inherited_roles_obj": null, "children": ["9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f"], "children_obj": null},
		{"pk": "9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f", "num_pk": 20890, "name": "headscale-admins", "is_superuser": false,
		 "parents": ["0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c"], "parents_obj": null, "users": [7], "users_obj": null,
		 "attributes": {}, "roles": [], "roles_obj": [], "inherited_roles_obj": null, "children": [], "children_obj": null}
	],
	"autocomplete": {}
}`
	accessJSON = `{"pk": "0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c", "num_pk": 15275, "name": "headscale", "is_superuser": false,
	"parents": [], "parents_obj": null, "users": [5, 6],
	"users_obj": [
		{"pk": 5, "username": "alice", "name": "Alice", "is_active": true, "last_login": "2026-12-01T10:00:00Z",
		 "email": "alice@example.com", "attributes": {}, "uid": "a1b2"},
		{"pk": 6, "username": "bob", "name": "Bob", "is_active": false, "last_login": null,
		 "email": "bob@example.com", "attributes": {}, "uid": "c3d4"}],
	"attributes": {}, "roles": [], "roles_obj": [], "inherited_roles_obj": null,
	"children": ["9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f"], "children_obj": null}`
	adminsJSON = `{"pk": "9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f", "num_pk": 20890, "name": "headscale-admins", "is_superuser": false,
	"parents": ["0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c"], "parents_obj": null, "users": [7],
	"users_obj": [
		{"pk": 7, "username": "carol", "name": "Carol", "is_active": true, "last_login": null,
		 "email": "", "attributes": {}, "uid": "e5f6"}],
	"attributes": {}, "roles": [], "roles_obj": [], "inherited_roles_obj": null, "children": [], "children_obj": null}`
)

// jsonAuthentik serves the JSON above. In the answer that has field, it's replaced.
func jsonAuthentik(t *testing.T, field, replacement string) http.Handler {
	t.Helper()
	if field != "" && strings.Count(listJSON+accessJSON+adminsJSON, field) != 1 {
		t.Fatalf("want %s in the JSON once", field)
	}
	mux := http.NewServeMux()
	for path, body := range map[string]string{"": listJSON, "0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c/": accessJSON, "9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f/": adminsJSON} {
		mux.HandleFunc("/api/v3/core/groups/"+path+"{$}", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Replace(body, field, replacement, 1)))
		})
	}
	return mux
}

func TestGroupsDecodesAuthentikJSON(t *testing.T) {
	groups, err := read(t, jsonAuthentik(t, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	got, err := MembersWithSubgroups(groups, "headscale")

	want := []Member{{UID: "a1b2", Username: "alice", Email: "alice@example.com"}, {UID: "e5f6", Username: "carol"}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("members %+v, %v; want %+v", got, err, want)
	}
}

// Users can set a locale of many megabytes, which Authentik sends in their attributes.
func TestGroupsReadsPastLargeAttributes(t *testing.T) {
	locale := `"attributes": {"settings": {"locale": "` + strings.Repeat("x", 20<<20) + `"}}, "uid": "a1b2"`

	got, err := read(t, jsonAuthentik(t, `"attributes": {}, "uid": "a1b2"`, locale))

	if err != nil || len(got) != 2 || !slices.Equal(activeMembers(got[0]), []Member{{UID: "a1b2", Username: "alice", Email: "alice@example.com"}}) {
		t.Errorf("Groups() = %d groups, %v; want alice in the access group", len(got), err)
	}
}

func sortedByName(groups []Group) []Group {
	return slices.SortedFunc(slices.Values(groups), func(a, b Group) int { return strings.Compare(a.Name, b.Name) })
}

func TestGroupsFailsOnAnInvalidToken(t *testing.T) {
	client := newTestClient(t, newFakeAuthentik(), "wrong")

	_, err := client.Groups(t.Context(), "headscale", "headscale-")

	if err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Errorf("error %v, want 401", err)
	}
}

func TestGroupsStopsWhenItsContextIsCancelled(t *testing.T) {
	client := newTestClient(t, newFakeAuthentik(), testToken)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := client.Groups(ctx, "headscale", "headscale-"); !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want context.Canceled", err)
	}
}

func TestGroupsRejectPaginationLoops(t *testing.T) {
	for name, next := range map[string]map[string]int{
		"to itself":          {"1": 1},
		"to an earlier page": {"1": 2, "2": 1},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0

			_, err := read(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests++; requests > 10 {
					http.Error(w, "the client keeps paging", http.StatusLoopDetected)
					return
				}
				_, _ = fmt.Fprintf(w, `{"results": [], "pagination": {"next": %d}}`, next[r.URL.Query().Get("page")])
			}))

			if err == nil || !strings.Contains(err.Error(), "points back to page 1") {
				t.Errorf("error %v, want a pagination loop error", err)
			}
		})
	}
}

// changedAfter serves the groups, but they change after this many requests. The first list of three or four groups takes
// two, and the second list the next two.
func changedAfter(requests int, fake *fakeAuthentik, change func(map[string]Group)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(fake.requests) == requests {
			change(fake.groups)
		}
		fake.ServeHTTP(w, r)
	})
}

func TestGroupsFailsWhenTheListChangesWhileItIsRead(t *testing.T) {
	for name, tt := range map[string]struct {
		change  func(map[string]Group)
		wantErr string
	}{
		"group removed": {func(groups map[string]Group) { delete(groups, "a") }, "read 2 of 3 groups"},
		"group added":   {func(groups map[string]Group) { groups["d"] = group("d") }, "read 4 of 3 groups"},
		"group renamed": {func(groups map[string]Group) { c := groups["c"]; delete(groups, "c"); c.Name = "0"; groups["0"] = c }, `group "b" came twice`},
	} {
		for list, requests := range map[string]int{"first list": 1, "second list": 3} {
			t.Run(name+", "+list, func(t *testing.T) {
				fake := newFakeAuthentik(group("a"), group("b"), group("c"))

				got, err := read(t, changedAfter(requests, fake, tt.change))

				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Groups() = %v, %v; want %q", got, err, tt.wantErr)
				}
			})
		}
	}
}

// Otherwise someone who never lost access could be cut off. Each time, bob has it before and after the change, and the
// first page has the first two groups in alphabetical order.
func TestGroupsFailsWhenAMemberOrGroupMovesBetweenPages(t *testing.T) {
	const changed = "the groups or their members changed"
	for name, tt := range map[string]struct {
		groups  []Group
		change  func(map[string]Group)
		wantErr string
	}{
		"a member to another group": {
			[]Group{child(group("a"), "headscale"), group("other"), child(group("z", active("bob")), "headscale")},
			func(groups map[string]Group) {
				groups["a"], groups["z"] = child(group("a", active("bob")), "headscale"), child(group("z"), "headscale")
			},
			changed,
		},
		"a synced group to the first page, because one there was deleted": {
			[]Group{group("a"), group("headscale-i", active("bob")), group("other")},
			func(groups map[string]Group) {
				delete(groups, "a")
				groups["z"] = group("z")
			},
			changed,
		},
		"a child group to the first page, because one there was deleted": {
			[]Group{group("a"), child(group("i", active("bob")), "headscale"), group("other")},
			func(groups map[string]Group) {
				delete(groups, "a")
				groups["z"] = group("z")
			},
			`child group pk-i of "headscale"`,
		},
		"a group to another parent": {
			[]Group{child(group("a", active("bob")), "old"), child(group("new"), "headscale"), child(group("old"), "headscale")},
			func(groups map[string]Group) {
				groups["a"], groups["old"] = child(group("a", active("bob")), "new"), group("old")
			},
			`child group pk-old of "headscale"`,
		},
		"a group to a parent that the member leaves": {
			[]Group{group("headscale-a", active("bob")), group("other"), child(group("z", active("bob")), "headscale")},
			func(groups map[string]Group) {
				groups["headscale-a"], groups["z"] = child(group("headscale-a", active("bob")), "z"), child(group("z"), "headscale")
			},
			`child group pk-headscale-a of "z"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeAuthentik(append(tt.groups, group("headscale", active("alice")))...)

			got, err := read(t, changedAfter(1, fake, tt.change))

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Groups() = %v, %v; want %q", got, err, tt.wantErr)
			}
		})
	}
}

// Authentik counts the groups in one query and reads them in the next. A group created in between pushes out the last one.
func TestGroupsFailsWhenANewGroupPushesTheLastOneOutOfASinglePage(t *testing.T) {
	fake := newFakeAuthentik(group("a"), group("headscale", active("alice"))) // a is new, and z is pushed out

	got, err := read(t, changedAfter(1, fake, func(groups map[string]Group) {
		groups["z"] = child(group("z", active("bob")), "headscale")
	}))

	if err == nil || !strings.Contains(err.Error(), "the groups or their members changed") {
		t.Errorf("Groups() = %v, %v; want an error", got, err)
	}
}

func TestGroupsFailsWhenAUsedGroupChangesBetweenTheLists(t *testing.T) {
	dev := child(group("headscale-dev", active("alice")), "elsewhere")
	for name, change := range map[string]func(g *Group){
		"ID":       func(g *Group) { g.PK = "pk-new" },
		"name":     func(g *Group) { g.Name = "headscale-new" },
		"parents":  func(g *Group) { g.Parents = []string{"pk-elsewhere", "pk-other"} },
		"children": func(g *Group) { g.Children = []string{"pk-other"} },
		"members":  func(g *Group) { *g = child(group(g.Name, active("bob")), "elsewhere") },
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeAuthentik(group("headscale", active("alice")), dev, group("other"))

			got, err := read(t, changedAfter(2, fake, func(groups map[string]Group) {
				changed := dev
				change(&changed)
				groups[dev.Name] = changed
			}))

			if err == nil || !strings.Contains(err.Error(), "the groups or their members changed") {
				t.Errorf("Groups() = %v, %v; want an error", got, err)
			}
		})
	}
}

// Something always changes in a busy Authentik. That mustn't stop the syncs.
func TestGroupsIgnoresChangesInOtherGroupsBetweenTheLists(t *testing.T) {
	fake := newFakeAuthentik(group("headscale", active("alice")), group("other"), group("third"))

	got, err := read(t, changedAfter(2, fake, func(groups map[string]Group) {
		delete(groups, "third")
		groups["other"], groups["a"], groups["b"] = group("other", active("erin")), group("a"), group("b")
	}))

	if err != nil || len(got) != 1 {
		t.Errorf("Groups() = %v, %v; want the access group", got, err)
	}
}

// Authentik promises no order for a group's parents and children.
func TestGroupsIgnoresTheOrderInTheLists(t *testing.T) {
	dev := child(group("headscale-dev", active("alice"), active("bob")), "headscale", "other")
	dev.Children = []string{"pk-x", "pk-y"}
	x, y := child(group("x"), "headscale-dev"), child(group("y"), "headscale-dev")
	fake := newFakeAuthentik(group("headscale", active("alice"), active("bob")), dev, group("other"), x, y)

	got, err := read(t, changedAfter(3, fake, func(groups map[string]Group) {
		reversed := dev
		reversed.Parents, reversed.Children = []string{"pk-other", "pk-headscale"}, []string{"pk-y", "pk-x"}
		reversed.MemberPKs = []int{dev.MemberPKs[1], dev.MemberPKs[0]}
		groups[dev.Name] = reversed
	}))

	if err != nil || len(got) != 4 {
		t.Errorf("Groups() = %v, %v; want four groups", got, err)
	}
}

func TestGroupsListsEveryPageTwiceBeforeItReadsTheDetails(t *testing.T) {
	fake := newFakeAuthentik(group("a"), group("b"), group("headscale", active("alice")))

	_, err := read(t, fake)

	const page1, page2 = "?include_users=false&page=1&page_size=100", "?include_users=false&page=2&page_size=100"
	if want := []string{page1, page2, page1, page2, "pk-headscale/?include_users=true"}; err != nil || !slices.Equal(fake.requests, want) {
		t.Errorf("requests %q, error %v; want %q", fake.requests, err, want)
	}
}

// changedAfterTheList serves the groups, but this one has changed by the time its members' details are read.
func changedAfterTheList(changed Group, groups ...Group) http.Handler {
	fake := newFakeAuthentik(groups...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/core/groups/"+changed.PK+"/" {
			fake.groups[changed.Name] = changed
		}
		fake.ServeHTTP(w, r)
	})
}

func TestGroupsFailsWhenTheMembersChangeBeforeTheirDetailsAreRead(t *testing.T) {
	access, ops := group("headscale", active("alice"), active("dave")), group("headscale-ops", active("alice"), active("bob"))
	for name, members := range map[string][]User{
		"added":                          {active("alice"), active("bob"), active("carol")},
		"removed":                        {active("alice")},
		"replaced":                       {active("alice"), active("carol")},
		"replaced by a known one":        {active("bob"), active("dave")},
		"a known one, by an unknown one": {active("bob"), active("carol")},
		"all removed":                    nil,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := read(t, changedAfterTheList(group("headscale-ops", members...), access, ops))

			if err == nil || !strings.Contains(err.Error(), `group "headscale-ops" has other members than in the list`) {
				t.Errorf("Groups() = %v, %v; want an error", got, err)
			}
		})
	}
}

// Authentik promises no order for the members of a single group.
func TestGroupsIgnoresTheOrderOfTheMembers(t *testing.T) {
	access := group("headscale", active("alice"), active("bob"), active("carol"))
	inTheList := access
	inTheList.MemberPKs = []int{access.MemberPKs[2], access.MemberPKs[0], access.MemberPKs[1]}
	access.Users = []User{access.Users[1], access.Users[2], access.Users[0]}

	got, err := read(t, changedAfterTheList(access, inTheList))

	if err != nil || len(got) != 1 || len(got[0].Users) != 3 {
		t.Errorf("Groups() = %v, %v; want the access group with three members", got, err)
	}
}

// bob changes between the reads of the two groups. An old state in one of them could cut them off, or leave them access.
func TestGroupsUsesTheNewestDetailsOfAMemberInEachGroup(t *testing.T) {
	for name, tt := range map[string]struct {
		before, after User
		want          []Member
	}{
		"reactivated": {inactive("bob"), active("bob"), []Member{member("alice"), member("bob")}},
		"deactivated": {active("bob"), inactive("bob"), []Member{member("alice")}},
	} {
		t.Run(name, func(t *testing.T) {
			access, ops := group("headscale", active("alice"), tt.before), group("headscale-ops", tt.before, active("carol"))

			groups, err := read(t, changedAfterTheList(group("headscale-ops", tt.after, active("carol")), access, ops))
			if err != nil {
				t.Fatal(err)
			}

			if got, err := MembersWithSubgroups(groups, "headscale"); err != nil || !slices.Equal(got, tt.want) {
				t.Errorf("MembersWithSubgroups() = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

// This is how a group comes if an administrator's permission check hides its members from the token.
func TestGroupsFailsWhenMembersOfAGroupAreHidden(t *testing.T) {
	visible := child(group("headscale-admins", active("bob"), active("carol")), "headscale")
	const others, none = `group "headscale-admins" has other members than in the list`, `group "headscale-admins" came without its members`
	for name, tt := range map[string]struct {
		pks     []int
		users   []User
		wantErr string
	}{
		"all in the list":    {[]int{}, visible.Users, others},
		"all in the details": {visible.MemberPKs, nil, none},
		"all in both":        {[]int{}, nil, none},
		"one in the list":    {visible.MemberPKs[:1], visible.Users, others},
		"one in the details": {visible.MemberPKs, visible.Users[:1], others},
	} {
		t.Run(name, func(t *testing.T) {
			hidden := visible
			hidden.MemberPKs, hidden.Users = tt.pks, tt.users

			got, err := read(t, newFakeAuthentik(group("headscale", active("alice")), hidden))

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Groups() = %v, %v; want %q", got, err, tt.wantErr)
			}
		})
	}
}

// Authentik leaves out a group that the token can't see, without an error. An administrator's permission check can also hide
// a group's parents. Either way, its parent still names it.
func TestGroupsFailsWhenTheTokenCantSeeAGroupBelowTheAccessGroup(t *testing.T) {
	chain := []Group{
		group("headscale", active("alice")),
		child(group("team", active("bob")), "headscale"),
		child(group("below", active("carol")), "team"),
		child(group("bottom", active("dave")), "below"),
	}
	for i := range chain[1:] {
		chain[i].Children = []string{chain[i+1].PK}
	}
	visible := []Group{child(group("a"), "headscale"), child(group("z"), "headscale")}
	chain[0].Children = append(chain[0].Children, visible[0].PK, visible[1].PK)
	for depth := 1; depth < len(chain); depth++ {
		hidden, noParents := chain[depth], slices.Clone(chain)
		noParents[depth].Parents = []string{}
		for name, groups := range map[string][]Group{
			hidden.Name:                     slices.Delete(slices.Clone(chain), depth, depth+1),
			"the parents of " + hidden.Name: noParents,
		} {
			t.Run(name, func(t *testing.T) {
				got, err := read(t, newFakeAuthentik(append(groups, visible...)...))

				want := fmt.Sprintf("child group %s of %q isn't in the list or came without this parent", hidden.PK, chain[depth-1].Name)
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), `global permission "Can view Group"`) {
					t.Errorf("Groups() = %v, %v; want %q and the permission", got, err, want)
				}
			})
		}
	}
}

func TestGroupsReadsAChildGroupWithSeveralParents(t *testing.T) {
	shared := child(group("shared", active("bob")), "team", "other", "headscale-ops", "headscale")
	for name, groups := range map[string][]Group{
		"several parents":      {group("headscale"), shared},
		"one of them is below": {child(group("headscale"), "shared"), shared},
	} {
		t.Run(name, func(t *testing.T) {
			groups = append(groups, child(group("team"), "headscale"), group("other"), group("headscale-ops"))

			got, err := read(t, newFakeAuthentik(groups...))

			if members, _ := MembersWithSubgroups(got, "headscale"); err != nil || len(got) != 4 || !slices.Equal(members, []Member{member("bob")}) {
				t.Errorf("Groups() = %v, %v; want four groups, and bob as the only member", got, err)
			}
		})
	}
}

// The first read may fail, but must not miss bob, whose access never changes. The next one always works.
func TestGroupsWorksAgainAfterAChildGroupIsCreatedOrDeletedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(map[string]Group){
		"created":               func(groups map[string]Group) { groups["b"] = child(group("b", active("carol")), "headscale") },
		"created below another": func(groups map[string]Group) { groups["z"] = child(group("z", active("carol")), "team") },
		"deleted":               func(groups map[string]Group) { delete(groups, "a") },
	} {
		for requests := 1; requests <= 6; requests++ {
			t.Run(fmt.Sprintf("%s after %d requests", name, requests), func(t *testing.T) {
				server := changedAfter(requests, newFakeAuthentik(child(group("a", active("alice")), "headscale"), group("headscale"),
					group("other"), child(group("team", active("bob")), "headscale")), change)

				first, firstErr := read(t, server)
				_, err := read(t, server)

				if members, _ := MembersWithSubgroups(first, "headscale"); firstErr == nil && !slices.Contains(members, member("bob")) {
					t.Errorf("the first read misses bob: %v", first)
				}
				if err != nil {
					t.Errorf("the second read failed: %v", err)
				}
			})
		}
	}
}

// Members of a synced group's child groups don't count, so it doesn't matter if the token can't see one.
func TestGroupsIgnoresAMissingChildOfASyncedGroup(t *testing.T) {
	ops := group("headscale-ops", active("alice"))
	ops.Children = []string{"pk-hidden"}

	got, err := read(t, newFakeAuthentik(group("headscale", active("alice")), ops))

	if err != nil || len(got) != 2 {
		t.Errorf("Groups() = %v, %v; want two groups", got, err)
	}
}

// Authentik could stop sending a field, or rename it. Everyone who has access through the group would then be cut off.
func TestGroupsFailsWhenAFieldIsMissing(t *testing.T) {
	const noGroup, noMember = `group "headscale-admins" came without its ID`, `member "carol" of group "headscale-admins" came without`
	const otherMembers = `group "headscale-admins" has other members`
	for name, tt := range map[string]struct{ field, replacement, wantErr string }{
		"pk":        {"\t\t" + `{"pk": "9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f"`, `{"uuid": "9d2e4f60"`, noGroup},
		"name":      {`"name": "headscale-admins", "is_superuser": false,` + "\n\t\t", `"title": "headscale-admins",`, `group "9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f" came without`},
		"parents":   {"\t\t " + `"parents": ["0b7f3c52-6a1e-4d0b-9f57-2c8e1d3a4b5c"]`, `"parents": null`, noGroup},
		"children":  {"\t\t " + `"attributes": {}, "roles": [], "roles_obj": [], "inherited_roles_obj": null, "children": [], "children_obj": null}`, `"children_obj": null}`, noGroup},
		"users":     {`"users": [7], "users_obj": null`, `"users_obj": null`, noGroup},
		"users_obj": {`"users": [7],` + "\n\t" + `"users_obj"`, `"users": [7], "users_obj": null, "members"`, `group "headscale-admins" came without its members`},
		"user pk":   {`{"pk": 7, `, `{"id": 7, `, otherMembers},
		"uid":       {`"uid": "e5f6"`, `"uid": ""`, noMember},
		"is_active": {`"name": "Carol", "is_active": true`, `"name": "Carol"`, noMember},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := read(t, jsonAuthentik(t, tt.field, tt.replacement)); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestGroupMembers(t *testing.T) {
	groups := []Group{
		group("headscale-admin", active("alice"), inactive("bob")),
		group("headscale-empty"),
		group("headscale", active("carol")),
		group("HEADSCALE-upper", active("carol")),
		group("staff-headscale-x", active("carol")),
	}

	got := GroupMembers(groups, "headscale-")

	if want := map[string][]Member{"admin": {member("alice")}, "empty": {}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GroupMembers() = %v, want %v", got, want)
	}
}

func TestMembersWithSubgroupsIncludesTheActiveMembersOfTheGroupsBelow(t *testing.T) {
	groups := []Group{
		group("headscale", active("bob"), inactive("carol")),
		group("Headscale", active("alice")),
		child(group("headscale-admins", active("dave"), active("bob")), "headscale"),
		child(group("headscale-ops", active("erin")), "headscale-admins"),
		child(group("other", active("frank")), "Headscale"),
	}

	got, err := MembersWithSubgroups(groups, "headscale")

	if want := []Member{member("bob"), member("dave"), member("erin")}; err != nil || !slices.Equal(got, want) {
		t.Errorf("MembersWithSubgroups() = %v, %v; want %v", got, err, want)
	}
}

func TestMembersWithSubgroupsFollowsSeveralParentsAndStopsAtCycles(t *testing.T) {
	groups := []Group{
		child(group("headscale", active("alice")), "b"),
		child(group("a", active("bob")), "outside", "headscale", "b"), // a and b are also each other's child
		child(group("b", active("carol")), "a"),
		group("outside", active("dave")),
	}

	got, err := MembersWithSubgroups(groups, "headscale")

	if want := []Member{member("alice"), member("bob"), member("carol")}; err != nil || !slices.Equal(got, want) {
		t.Errorf("MembersWithSubgroups() = %v, %v; want %v", got, err, want)
	}
}
