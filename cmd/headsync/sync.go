package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/guzlewski/headsync/internal/authentik"
	"github.com/guzlewski/headsync/internal/headscale"
	"github.com/guzlewski/headsync/internal/policy"
)

type authentikAPI interface {
	Groups(ctx context.Context, accessGroup, prefix string) ([]authentik.Group, error)
}

type headscaleAPI interface {
	Policy(ctx context.Context) (string, error)
	SetPolicy(ctx context.Context, policy string) error
	Nodes(ctx context.Context) ([]headscale.Node, error)
	Users(ctx context.Context) ([]headscale.User, error)
	ExpireNode(ctx context.Context, id uint64) error
	PreAuthKeys(ctx context.Context) ([]headscale.PreAuthKey, error)
	ExpirePreAuthKey(ctx context.Context, id uint64) error
}

// A sync takes 4 minutes at most: until it ends, the health check shows the result of the previous one, and the older
// the data, the more likely it cuts off someone who is back in the access group.
const (
	readTimeout   = 2 * time.Minute
	cutOffTimeout = time.Minute
	expireTimeout = 10 * time.Second // for one key or node
	policyTimeout = time.Minute
)

type syncer struct {
	authentik   authentikAPI
	headscale   headscaleAPI
	issuer      string
	prefix      string
	accessGroup string
	dryRun      bool
	log         *slog.Logger
	warned      map[string]bool // the warnings to log only for debugging, because they were logged before
	warnings    map[string]bool // those of the current sync
	lastKey     uint64          // the last key that a sync tried to expire
	lastNode    uint64          // the same for nodes
	failedNodes map[uint64]bool // the nodes whose last request to expire them failed
}

// Whatever makes the access group untrustworthy, such as a wrong OIDC_ISSUER or a token that can't see
// groups, would both cut off everybody and empty every group, so neither job runs then. Otherwise they
// run independently: cutting off access mustn't depend on the policy.
func (s *syncer) sync(ctx context.Context) error {
	s.warnings = map[string]bool{}
	snap, err := s.read(ctx)
	if err != nil {
		return fmt.Errorf("refusing to sync: %w", err)
	}
	if err := s.checkTrust(snap); err != nil {
		return fmt.Errorf("refusing to sync: %w", err)
	}
	if err := errors.Join(s.cutOff(ctx, snap), s.syncGroups(ctx, snap)); err != nil {
		return err
	}
	s.warned = s.warnings // not after a failure, because that sync may not have got to all of them
	return nil
}

// syncGroups reads the policy last, right before writing it: Headscale cannot reject a write based
// on a stale read.
func (s *syncer) syncGroups(ctx context.Context, snap snapshot) error {
	ctx, cancel := context.WithTimeout(ctx, policyTimeout)
	defer cancel()
	current, err := s.headscale.Policy(ctx)
	if err != nil {
		return err
	}
	had, err := policy.Groups(current)
	if err != nil {
		return err
	}
	wanted, comments := s.policyGroups(authentik.GroupMembers(snap.groups, s.prefix), snap.allowed)
	inAuthentik := func(group string) bool { return wanted[group] != nil }
	if len(had) > 0 && !slices.ContainsFunc(had, inAuthentik) {
		s.warn("none of the policy's groups has a group in Authentik (is GROUP_PREFIX right?)", "prefix", s.prefix)
	}
	updated, changes, err := policy.SetGroups(current, wanted, comments)
	if err != nil {
		return err
	}
	if updated != current && !s.dryRun {
		if err := s.headscale.SetPolicy(ctx, updated); err != nil {
			for _, change := range changes {
				s.log.Error("group change may not have been written", "group", change.Group, "from", change.From, "to", change.To)
			}
			return err
		}
	}
	for _, change := range changes {
		s.logChange("group changed", "group", change.Group, "from", change.From, "to", change.To)
	}
	if updated != current && len(changes) == 0 {
		s.log.Debug("policy rewritten, no members changed", "dry_run", s.dryRun)
	}
	return nil
}

func (s *syncer) logChange(msg string, attrs ...any) {
	if s.dryRun {
		attrs = append(attrs, "dry_run", true)
	}
	s.log.Info(msg, attrs...)
}

// warn logs a repeated warning only for debugging, until a successful sync no longer has it.
func (s *syncer) warn(msg string, attrs ...any) {
	key := fmt.Sprintf("%q %#v", msg, attrs) // not %q for attrs: it makes high numbers the same
	log := s.log.Warn
	if s.warned[key] {
		log = s.log.Debug
	}
	s.warned[key], s.warnings[key] = true, true
	log(msg, attrs...)
}

// policyGroups lists members by provider ID, which Headscale matches before emails and names. Only
// Authentik can issue one, so nobody can take a member's place, even before the member's first sign-in.
// Members outside the access group are left out, so one who signs in again lands in no group.
func (s *syncer) policyGroups(groups map[string][]authentik.Member, allowed map[string]bool) (map[string][]string, map[string]string) {
	wanted, comments := map[string][]string{}, map[string]string{}
	for suffix, members := range groups {
		if s.prefix+suffix == s.accessGroup {
			s.warn("skipping Authentik group: it's the access group", "group", s.accessGroup)
			continue
		}
		if !policy.ValidGroupName(suffix) {
			s.warn("skipping Authentik group: invalid policy group name after the prefix", "group", s.prefix+suffix)
			continue
		}
		refs := []string{}
		for _, m := range members {
			id := s.providerID(m)
			if !allowed[id] {
				s.warn("skipping Authentik group member: not in the access group", "group", s.prefix+suffix, "member", cmp.Or(m.Email, m.Username))
				continue
			}
			// Headscale requires an "@" in a user reference and strips it before matching.
			ref := id + "@"
			refs = append(refs, ref)
			comments[ref] = cmp.Or(m.Email, m.Username)
		}
		wanted["group:"+suffix] = refs
	}
	return wanted, comments
}

// providerID is the ID that Headscale gives the member at their first sign-in, as long as the
// Authentik provider keeps its default subject mode, the hashed user ID.
func (s *syncer) providerID(m authentik.Member) string {
	return s.issuer + "/" + m.UID
}
