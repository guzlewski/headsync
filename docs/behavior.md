# Behavior

## How groups reach the policy

Every Authentik group whose name starts with `headscale-`, or another
[prefix that you set](configuration.md#configuration), except the access group, becomes a policy group:
`headscale-admins` becomes `group:admins`. It lists every user who meets all of the following conditions:

- They are a direct member of the Authentik group. Members of its child groups don't count.
- Their Authentik account is active.
- They are in the access group or one of its child groups.

Users are listed by their provider ID, the ID that Headscale gives a user at their first sign-in. It consists
of the OIDC issuer and the user's hashed ID in Authentik. Each one is followed by an `@`, which Headscale
requires, and by a comment with the user's email in Authentik, or their username if they have no email.

For example, if Alice and Bob are in the Authentik group `headscale-admins`, the policy gets the
following group:

```jsonc
"group:admins": [
	"https://auth.example.com/application/o/headscale/5f0c9a2e41d7b8c3a6e9f1d2b4c7a8e0f3d6b9c2a5e8f1d4b7c0a3e6f9d2b5c8@", // alice@example.com
	"https://auth.example.com/application/o/headscale/a1b2c3d4e5f60718293a4b5c6d7e8f9011223344556677889900aabbccddeeff@", // bob@example.com
],
```

Headscale matches a provider ID before emails and names, and only Authentik can issue one. So nobody
can take a member's place with an email or a username, and a new member gets their groups the moment
they first sign in. The comments are only for reading: Headscale ignores them. After a user changes
their email or username, the next sync updates their comments.

### What headsync writes

headsync manages the policy's `groups` section as a whole. On each sync, it does the
following:

- It sets the members of every synced group.
- It empties every other group in the section, but keeps its key, so rules that use the group stay
  valid and match nobody.
- It writes the groups sorted by name, each member on its own line. Anything else that you write inside
  the section, such as comments, is replaced.
- It formats the whole policy, with tabs and LF line breaks. Your rules, their order, and comments
  outside the `groups` section stay.
- If the policy has no `groups` section yet, it adds one as the first key.
- It writes nothing when nothing changed.

## When it syncs

headsync syncs when it starts, then a minute after each successful sync and 30 seconds after a failed one. You can
[change both times](configuration.md#configuration).

## What a change in Authentik does

The following table shows how changes in Authentik reach the policy at the next sync:

| In Authentik | In the policy |
|---|---|
| A user is removed from `headscale-X` | The user is removed from `group:X`. |
| A user is deactivated or deleted | The user is removed from every group, and their devices and pre-auth keys are expired. |
| A user is removed from the `ACCESS_GROUP` | The user is removed from every group, even while still in `headscale-X`, and their devices and pre-auth keys are expired. |
| Group `headscale-X` is deleted, renamed, or has no members | `group:X` is `[]`, so rules that use it match nobody. |
| A user is only in a child group of `headscale-X` | The user is left out: only direct members count. |
| A group name has characters other than ASCII letters, digits, `.`, `_`, or `-` after the prefix | The group is skipped, with a warning. |
| `headscale-X` is the `ACCESS_GROUP` | The group isn't synced, with a warning. If the policy has a `group:X`, it's `[]`. Child groups with the prefix are still synced. |

## What a failed sync does

A failed sync is retried after [`RETRY_INTERVAL`](configuration.md#configuration). A sync that keeps failing turns the
container [unhealthy](logs.md#health-check), even if only one of its parts fails. The following table shows what a
failed sync still does:

| Failure | Policy groups | Devices and pre-auth keys |
|---|---|---|
| Any of Authentik's groups that headsync uses, also one that only the policy uses, or Headscale's devices, users, or pre-auth keys can't be read, for example because a server is unreachable, a credential is invalid or expired, the groups change while they're read, the token can't see a child group of the access group, one of Headscale's lists is [too large](maintenance.md#recover-from-an-oversized-list), or a device [expires in the year 0](maintenance.md#recover-from-an-expiry-in-the-year-0) | Not changed | Not expired |
| The `ACCESS_GROUP` doesn't exist, or users have signed in through OIDC but none of them is a member of it | Not changed | Not expired |
| The owner of an untagged device or of a pre-auth key is missing from Headscale's users | Not changed | Not expired |
| Headscale has no policy loaded, its `policy.mode` isn't `database`, or the policy isn't a valid HuJSON object | Not changed | Expired |
| The `groups` key appears twice, or is spelled another way that Headscale reads as `groups`, such as `Groups` or `group_s` | Not changed | Expired |
| Headscale rejects the new policy because an entry in the policy's `tests` fails, for example after a member is removed from a group | Not changed. Removed members stay in their groups until you fix the policy. | Expired |
| Headscale can't expire a device or pre-auth key, or not all of them within a sync's time limit | Synced | The others are expired. The next syncs go on with the rest until all are expired. |

## Policy edits during a sync

Headscale can't reject a write that is based on an outdated read, so if you edit the policy between
headsync reading and writing it, your edit is lost. To keep that window short, it reads the
policy last, right before writing it.
