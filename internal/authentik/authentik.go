// Package authentik reads group members from Authentik.
package authentik

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/guzlewski/headsync/internal/api"
)

const pageSize = 100

type Client struct{ api *api.Client }

func New(baseURL *url.URL, token string) *Client {
	return &Client{api.New(baseURL.JoinPath("api/v3"), token)}
}

// Group holds its direct members. Authentik's list of groups has only their numbers, unless it's asked for more.
type Group struct {
	PK        string   `json:"pk"`
	Name      string   `json:"name"`
	Parents   []string `json:"parents"`
	Children  []string `json:"children"`
	MemberPKs []int    `json:"users"`
	Users     []User   `json:"users_obj"`
}

type User struct {
	PK int `json:"pk"`
	Member
	IsActive *bool `json:"is_active"`
}

// Member identifies a user. UID is the default subject of their OIDC tokens.
type Member struct {
	UID      string `json:"uid"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

// GroupMembers picks the groups whose names start with prefix, case-sensitively, and keys their members
// by the rest of the name.
func GroupMembers(groups []Group, prefix string) map[string][]Member {
	members := map[string][]Member{}
	for _, g := range groups {
		if suffix, ok := strings.CutPrefix(g.Name, prefix); ok {
			members[suffix] = activeMembers(g)
		}
	}
	return members
}

// MembersWithSubgroups counts members of child groups, as Authentik's group bindings do. Unlike
// GroupMembers, it fails for a missing group: its caller acts on everyone who isn't a member.
func MembersWithSubgroups(groups []Group, name string) ([]Member, error) {
	tree := subtree(groups, name)
	if tree == nil {
		return nil, fmt.Errorf("group %q not found in Authentik", name)
	}
	var all []Member
	for _, g := range tree {
		all = append(all, activeMembers(g)...)
	}
	slices.SortFunc(all, func(a, b Member) int { return cmp.Compare(a.UID, b.UID) })
	return slices.Compact(all), nil
}

func activeMembers(g Group) []Member {
	members := []Member{}
	for _, u := range g.Users {
		if *u.IsActive {
			members = append(members, u.Member)
		}
	}
	return members
}

func subtree(groups []Group, name string) []Group {
	children := map[string][]Group{}
	var tree []Group
	for _, g := range groups {
		for _, parent := range g.Parents {
			children[parent] = append(children[parent], g)
		}
		if g.Name == name {
			tree = []Group{g}
		}
	}
	if tree == nil {
		return nil
	}
	seen := map[string]bool{tree[0].PK: true}
	for i := 0; i < len(tree); i++ {
		for _, child := range children[tree[i].PK] {
			if !seen[child.PK] {
				seen[child.PK] = true
				tree = append(tree, child)
			}
		}
	}
	return tree
}

// Groups reads the access group, the groups below it, and those whose names start with prefix, with their members. Users
// can make their own details very large, and Authentik would repeat them for each of their groups. So this lists the
// groups without the details, then reads them one group at a time, and skips a group whose members are all known by then.
func (c *Client) Groups(ctx context.Context, accessGroup, prefix string) ([]Group, error) {
	used, err := c.usedGroups(ctx, accessGroup, prefix)
	if err != nil {
		return nil, err
	}
	// A list isn't from a single moment. It misses someone who moves to a group on a page that was already read, and a
	// group that moves to such a page, or that a new one pushes out. Changes in other groups don't matter, so they aren't
	// compared.
	again, err := c.usedGroups(ctx, accessGroup, prefix)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(used, again) {
		return nil, errors.New("core/groups/: the groups or their members changed while they were read")
	}
	users := map[int]User{}
	for _, g := range used {
		if err := c.readMembers(ctx, g, users); err != nil {
			return nil, err
		}
	}
	// Only now, so that a user is the same in all groups, as they were read last.
	for i, g := range used {
		used[i].Users = []User{}
		for _, pk := range g.MemberPKs {
			used[i].Users = append(used[i].Users, users[pk])
		}
	}
	return used, nil
}

// readMembers adds the group's members to users, unless it has them all. It also reads a group that seems to have none:
// Authentik sends an empty list, too, if an administrator's permission check hides the members from the token.
func (c *Client) readMembers(ctx context.Context, g Group, users map[int]User) error {
	unknown := func(pk int) bool { _, ok := users[pk]; return !ok }
	if len(g.MemberPKs) > 0 && !slices.ContainsFunc(g.MemberPKs, unknown) {
		return nil
	}
	var details Group
	if err := c.api.Get(ctx, "core/groups/"+g.PK+"/", url.Values{"include_users": {"true"}}, &details); err != nil {
		return err
	}
	if details.Users == nil {
		return fmt.Errorf("core/groups/: group %q came without its members", g.Name)
	}
	var pks []int
	for _, u := range details.Users {
		// Without one of these, a member would look like a stranger, or inactive.
		if u.UID == "" || u.IsActive == nil {
			return fmt.Errorf("core/groups/: member %q of group %q came without uid or is_active", u.Username, g.Name)
		}
		users[u.PK] = u
		pks = append(pks, u.PK)
	}
	slices.Sort(pks)
	if !slices.Equal(pks, g.MemberPKs) {
		return fmt.Errorf("core/groups/: group %q has other members than in the list, they changed or the token can't see them", g.Name)
	}
	return nil
}

// usedGroups picks the groups for Groups from the list, still without their members' details.
func (c *Client) usedGroups(ctx context.Context, accessGroup, prefix string) ([]Group, error) {
	all, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
	used := subtree(all, accessGroup)
	unused := func(pk string) bool { return !slices.ContainsFunc(used, func(g Group) bool { return g.PK == pk }) }
	for _, g := range used {
		// Authentik leaves out a group that the token can't see, and can hide a group's parents. Its members would be cut
		// off, but its parent still names it.
		if i := slices.IndexFunc(g.Children, unused); i >= 0 {
			return nil, fmt.Errorf("core/groups/: child group %s of %q isn't in the list or came without this parent, it changed or the token can't see it "+
				`(does the token's role have the global permission "Can view Group"?)`, g.Children[i], g.Name)
		}
	}
	for _, g := range all {
		if strings.HasPrefix(g.Name, prefix) && unused(g.PK) {
			used = append(used, g)
		}
	}
	return used, nil
}

// list reads all groups, without their members' details.
func (c *Client) list(ctx context.Context) ([]Group, error) {
	query := url.Values{"include_users": {"false"}, "page_size": {strconv.Itoa(pageSize)}}
	var all []Group
	count := 0
	for page := 1; page != 0; {
		query.Set("page", strconv.Itoa(page))
		var resp struct {
			Results    []Group `json:"results"`
			Pagination struct {
				Next  int `json:"next"`
				Count int `json:"count"`
			} `json:"pagination"`
		}
		if err := c.api.Get(ctx, "core/groups/", query, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Results...)
		if page == 1 {
			count = resp.Pagination.Count
		}
		if next := resp.Pagination.Next; next != 0 && next <= page {
			return nil, fmt.Errorf("core/groups/: page %d points back to page %d", page, next)
		}
		page = resp.Pagination.Next
	}
	// A group removed between two pages moves an unread group onto a page that was already read.
	if len(all) != count {
		return nil, fmt.Errorf("core/groups/: read %d of %d groups, the list changed while it was read", len(all), count)
	}
	seen := map[string]bool{}
	for _, g := range all {
		// Without one of these, a group would look empty, deleted or unrelated.
		if g.PK == "" || g.Name == "" || g.MemberPKs == nil || g.Parents == nil || g.Children == nil {
			return nil, fmt.Errorf("core/groups/: group %q came without its ID, name, members, parents or children", cmp.Or(g.Name, g.PK))
		}
		// Another group that moved to an earlier page pushed this one onto the next page, and could itself be missing.
		if seen[g.PK] {
			return nil, fmt.Errorf("core/groups/: group %q came twice, the list changed while it was read", g.Name)
		}
		seen[g.PK] = true
		slices.Sort(g.MemberPKs)
		slices.Sort(g.Parents)
		slices.Sort(g.Children)
	}
	return all, nil
}
