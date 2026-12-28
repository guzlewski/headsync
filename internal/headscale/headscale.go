// Package headscale is a client for the Headscale API.
package headscale

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/guzlewski/headsync/internal/api"
)

type Client struct{ api *api.Client }

func New(baseURL *url.URL, apiKey string) *Client {
	return &Client{api.New(baseURL.JoinPath("api/v1"), apiKey)}
}

type Node struct {
	ID        uint64     `json:"id,string"`
	GivenName string     `json:"givenName"`
	Tags      []string   `json:"tags"`
	Expiry    *time.Time `json:"expiry"`
	User      *User      `json:"user"` // nil if its database entry lost it
}

type User struct {
	Name       string  `json:"name"`
	Email      string  `json:"email"`
	Provider   *string `json:"provider"` // empty for users who didn't sign in through OIDC
	ProviderID string  `json:"providerId"`
}

// PreAuthKey lets a node join the tailnet without signing in. If the key has tags, the node is tagged, and
// User is the one the key was created for, or nil.
type PreAuthKey struct {
	ID         uint64     `json:"id,string"`
	User       *User      `json:"user"`
	Tags       []string   `json:"aclTags"`
	Reusable   *bool      `json:"reusable"`
	Used       bool       `json:"used"`
	Expiration *time.Time `json:"expiration"`
}

// Usable follows the checks Headscale makes when a node registers with the key. Unlike a node's expiry,
// a zero expiration has passed.
func (k PreAuthKey) Usable(now time.Time) bool {
	return (*k.Reusable || !k.Used) && (k.Expiration == nil || k.Expiration.After(now))
}

// Expired treats the zero time like no expiry, as Headscale does.
func (n Node) Expired(now time.Time) bool {
	return n.Expiry != nil && !n.Expiry.IsZero() && !n.Expiry.After(now)
}

// list says what to do if a user has made the list larger than Headscale 0.29 can send. Only the text tells: Headscale 0.30
// answers too many requests with the same status and code.
func (c *Client) list(ctx context.Context, path string, out any) error {
	err := c.api.Get(ctx, path, nil, out)
	if answer, ok := errors.AsType[*api.StatusError](err); ok && strings.Contains(answer.Body, "received message larger than max") {
		return fmt.Errorf("the list is over 4 MiB, which Headscale 0.29 can't send, see \"Recover from an oversized list\" in the README: %w", err)
	}
	return err
}

func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	var resp struct {
		Nodes []Node `json:"nodes"`
	}
	err := c.list(ctx, "node", &resp)
	// The minus sign means before the year 1, where the JSON format that Headscale uses begins.
	if answer, ok := errors.AsType[*api.StatusError](err); ok && strings.Contains(answer.Body, "seconds out of range -") {
		return nil, fmt.Errorf("a node expires in the year 0, which Headscale 0.29 can't send, see \"Recover from an expiry in the year 0\" in the README: %w", err)
	}
	if err != nil {
		return nil, err
	}
	return complete("nodes", resp.Nodes, func(n Node) bool { return n.ID != 0 && n.Tags != nil && validOwner(n.User) })
}

func (c *Client) Users(ctx context.Context) ([]User, error) {
	var resp struct {
		Users []User `json:"users"`
	}
	if err := c.list(ctx, "user", &resp); err != nil {
		return nil, err
	}
	return complete("users", resp.Users, func(u User) bool { return u.Provider != nil })
}

func (c *Client) ExpireNode(ctx context.Context, id uint64) error {
	return c.api.Post(ctx, "node/"+strconv.FormatUint(id, 10)+"/expire", nil)
}

func (c *Client) PreAuthKeys(ctx context.Context) ([]PreAuthKey, error) {
	var resp struct {
		PreAuthKeys []PreAuthKey `json:"preAuthKeys"`
	}
	if err := c.list(ctx, "preauthkey", &resp); err != nil {
		return nil, err
	}
	return complete("pre-auth keys", resp.PreAuthKeys, func(k PreAuthKey) bool { return k.ID != 0 && k.Reusable != nil && validOwner(k.User) })
}

// validOwner accepts one that's null. But without its provider, an owner from OIDC would look like a user made by hand,
// whose nodes and keys never expire.
func validOwner(u *User) bool { return u == nil || u.Provider != nil }

// complete returns the list, unless it's missing, or an entry isn't ok. Headscale always sends these fields, and
// [] for an empty list, so without them its format has changed, and nothing in the answer can be relied on.
func complete[T any](name string, list []T, ok func(T) bool) ([]T, error) {
	if list == nil {
		return nil, fmt.Errorf("no list of %s in Headscale's answer", name)
	}
	if i := slices.IndexFunc(list, func(item T) bool { return !ok(item) }); i >= 0 {
		return nil, fmt.Errorf("entry %d in Headscale's list of %s lacks a needed field", i+1, name)
	}
	return list, nil
}

func (c *Client) ExpirePreAuthKey(ctx context.Context, id uint64) error {
	// Unlike a node's, the URL in the error doesn't have the ID.
	if err := c.api.Post(ctx, "preauthkey/expire", map[string]string{"id": strconv.FormatUint(id, 10)}); err != nil {
		return fmt.Errorf("pre-auth key %d: %w", id, err)
	}
	return nil
}

func (c *Client) Policy(ctx context.Context) (string, error) {
	var resp struct {
		Policy string `json:"policy"`
	}
	if err := c.api.Get(ctx, "policy", nil, &resp); err != nil {
		return "", err
	}
	return resp.Policy, nil
}

func (c *Client) SetPolicy(ctx context.Context, policy string) error {
	return c.api.Put(ctx, "policy", map[string]string{"policy": policy})
}
