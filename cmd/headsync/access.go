package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"
)

// snapshot is what a sync reads before it changes anything.
type snapshot struct {
	nodes   []headscale.Node
	keys    []headscale.PreAuthKey
	users   []headscale.User
	groups  []authentik.Group
	allowed map[string]bool             // the provider IDs of the access group's members
	members map[string]authentik.Member // the same members, by uid
}

// read reads Headscale first, so a user who joins the access group and signs in between the reads isn't
// cut off. It reads the users after the nodes and keys, so that the owner of a new one is among them.
func (s *syncer) read(ctx context.Context) (snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var snap snapshot
	var err error
	if snap.nodes, err = s.headscale.Nodes(ctx); err != nil {
		return snapshot{}, err
	}
	if snap.keys, err = s.headscale.PreAuthKeys(ctx); err != nil {
		return snapshot{}, err
	}
	if snap.users, err = s.headscale.Users(ctx); err != nil {
		return snapshot{}, err
	}
	if snap.groups, err = s.authentik.Groups(ctx, s.accessGroup, s.prefix); err != nil {
		return snapshot{}, err
	}
	members, err := authentik.MembersWithSubgroups(snap.groups, s.accessGroup)
	if err != nil {
		return snapshot{}, err
	}
	snap.allowed, snap.members = map[string]bool{}, map[string]authentik.Member{}
	for _, m := range members {
		snap.allowed[s.providerID(m)] = true
		snap.members[m.UID] = m
	}
	return snap, nil
}

// checkTrust fails unless the snapshot can be relied on to tell who to cut off.
func (s *syncer) checkTrust(snap snapshot) error {
	oidcIDs, memberSignedIn := oidcUsers(snap.users, snap.allowed)
	if err := checkOwners(snap, oidcIDs); err != nil {
		return err
	}
	switch {
	case len(oidcIDs) == 0:
		// Normal before the first sign-in, but it would also hide a change in Headscale's API.
		s.warn("no Headscale user has signed in through OIDC: can't check OIDC_ISSUER")
	case !memberSignedIn:
		return fmt.Errorf("no Headscale user is a member of access group %q (is OIDC_ISSUER Headscale's oidc.issuer?)", s.accessGroup)
	}
	return nil
}

// oidcUsers returns the provider IDs of the users who signed in through OIDC, and whether a member of the
// access group is one of them. A member proves the provider IDs right: an empty access group, a wrong
// OIDC_ISSUER or another subject mode matches no Headscale user.
func oidcUsers(users []headscale.User, allowed map[string]bool) (ids map[string]bool, member bool) {
	ids = map[string]bool{}
	for _, u := range users {
		if *u.Provider == "oidc" {
			ids[u.ProviderID] = true
			member = member || allowed[u.ProviderID]
		}
	}
	return ids, member
}

// checkOwners fails if the OIDC owner of an untagged node or of a key isn't one of the OIDC users: the member
// check covers only the users, but nodes and keys expire by their owner's provider ID.
func checkOwners(snap snapshot, oidcIDs map[string]bool) error {
	unknown := func(u *headscale.User) bool { return u != nil && *u.Provider == "oidc" && !oidcIDs[u.ProviderID] }
	for _, n := range snap.nodes {
		if len(n.Tags) == 0 && unknown(n.User) {
			return fmt.Errorf("node %s: no Headscale user has the provider ID %q of its owner %s", n.GivenName, n.User.ProviderID, owner(*n.User))
		}
	}
	for _, k := range snap.keys {
		if unknown(k.User) {
			return fmt.Errorf("pre-auth key %d: no Headscale user has the provider ID %q of its owner %s", k.ID, k.User.ProviderID, owner(*k.User))
		}
	}
	return nil
}

// expiry is a pre-auth key or node to expire, with the attributes that name it in the log.
type expiry struct {
	id    uint64
	attrs []any
}

// cutOff expires the keys first, so an expired node can't register again with one in between, unless that key failed or
// wasn't tried. They only get half of the time, so that keys whose requests hang leave some for the nodes.
func (s *syncer) cutOff(ctx context.Context, snap snapshot) error {
	now := time.Now()
	var keys, nodes []expiry
	for _, k := range snap.keys {
		if len(k.Tags) == 0 && k.User == nil && k.Usable(now) {
			s.warn("not expiring an untagged pre-auth key without a user", "key", k.ID)
		}
		if revocable(k, snap.allowed, now) && !s.spare(snap, k.User.ProviderID) {
			keys = append(keys, expiry{k.ID, []any{"key", k.ID, "owner", owner(*k.User)}})
		}
	}
	failed := s.failedNodes
	s.failedNodes = map[uint64]bool{}
	for _, n := range snap.nodes {
		if n.Expired(now) {
			if !failed[n.ID] {
				continue
			}
			// Also if this sync has no time for it, or its owner has access again: they can lose it before they sign in.
			s.failedNodes[n.ID] = true
		}
		if len(n.Tags) == 0 && n.User == nil {
			s.warn("not expiring an untagged node without a user", "node", n.GivenName)
		}
		if expirable(n, snap.allowed) && !s.spare(snap, n.User.ProviderID) {
			nodes = append(nodes, expiry{n.ID, []any{"node", n.GivenName, "owner", owner(*n.User)}})
		}
	}
	return errors.Join(
		s.expireAll(ctx, now.Add(cutOffTimeout/2), "pre-auth key", keys, s.headscale.ExpirePreAuthKey, &s.lastKey),
		s.expireAll(ctx, now.Add(cutOffTimeout), "node", nodes, s.expireNode, &s.lastNode))
}

// expireNode remembers a node whose request failed. It can look expired from then on, although Headscale didn't tell the
// other nodes, which still accept it.
func (s *syncer) expireNode(ctx context.Context, id uint64) error {
	err := s.headscale.ExpireNode(ctx, id)
	if err != nil {
		s.failedNodes[id] = true
	} else {
		delete(s.failedNodes, id)
	}
	return err
}

// expireAll goes on after last, the ID that the previous sync got to. Otherwise, requests that hang could use up the
// time at every sync, and the same others would never be tried. One that is tried always has its full time: if the
// deadline cut it short, that could happen to the same one at every sync.
func (s *syncer) expireAll(ctx context.Context, deadline time.Time, kind string, todo []expiry,
	call func(context.Context, uint64) error, last *uint64) error {
	sortAfter(todo, *last)
	failed, untried := 0, 0
	for i, e := range todo {
		if time.Until(deadline) <= expireTimeout {
			untried = len(todo) - i
			break
		}
		*last = e.id
		if !s.expire(ctx, kind, e, call) {
			failed++
		}
	}
	if failed+untried > 0 {
		return fmt.Errorf("%ss to expire: %d of %d failed, %d weren't tried", kind, failed, len(todo), untried)
	}
	return nil
}

// sortAfter sorts by ID, but starts after last: for last and the IDs before it, the difference wraps around to a huge
// number.
func sortAfter(todo []expiry, last uint64) {
	slices.SortFunc(todo, func(a, b expiry) int { return cmp.Compare(a.id-last-1, b.id-last-1) })
}

// expire logs the change only once it's made, or instead of making it in a dry run. A change whose request fails may
// still have been made. For a key, the next sync then finds nothing left to log.
func (s *syncer) expire(ctx context.Context, kind string, e expiry, call func(context.Context, uint64) error) (ok bool) {
	if !s.dryRun {
		ctx, cancel := context.WithTimeout(ctx, expireTimeout)
		defer cancel()
		if err := call(ctx, e.id); err != nil {
			s.log.Error(kind+" may not have expired", append(e.attrs, "err", err)...)
			return false
		}
	}
	s.logChange(kind+" expired", e.attrs...)
	return true
}

// spare reports whether a current member has this account under another issuer, and warns if so. The uid alone doesn't
// prove it: after Authentik is restored from a backup, a new user can get the uid of someone who had joined later. The
// name and email come from the list of users, because a node's copy of its owner can be old.
func (s *syncer) spare(snap snapshot, providerID string) bool {
	issuer, uid, _ := strings.CutLast(providerID, "/")
	i := slices.IndexFunc(snap.users, func(u headscale.User) bool { return u.ProviderID == providerID })
	if uid == "" || i < 0 {
		return false
	}
	u, m := snap.users[i], snap.members[uid]
	sameEmail, sameName := u.Email != "" && u.Email == m.Email, u.Name != "" && u.Name == m.Username
	if !sameEmail && !sameName {
		return false
	}
	s.warn("not expiring devices and keys of a member's account under another issuer", "owner", owner(u), "issuer", issuer)
	return true
}

func owner(u headscale.User) string {
	return cmp.Or(u.Email, u.Name)
}

// Tagged nodes belong to their tags, not to the user who added them.
func expirable(n headscale.Node, allowed map[string]bool) bool {
	return len(n.Tags) == 0 && n.User != nil && *n.User.Provider == "oidc" && !allowed[n.User.ProviderID]
}

// Tags don't protect a key: with it, its user could keep adding nodes.
func revocable(k headscale.PreAuthKey, allowed map[string]bool, now time.Time) bool {
	return k.User != nil && *k.User.Provider == "oidc" && !allowed[k.User.ProviderID] && k.Usable(now)
}
