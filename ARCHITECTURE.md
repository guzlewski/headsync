# headsync: architecture

For anyone who changes or reviews the code. The [README](README.md) and `docs/` describe what headsync does,
with its settings, logs, failures, and health check. This file holds only what neither they nor the code says:
why it works this way, what it relies on in Headscale and Authentik, what must always hold, and which
trade-offs are deliberate.

## Scope and load

- It never writes to Authentik.
- One container runs per Headscale instance. Nothing coordinates several.
- It's made for tens of users and groups, and tens to hundreds of nodes and pre-auth keys. Syncs run one after
  another, without goroutines.
- Authentik and Headscale are the operator's own services, so their responses are checked, and limited in size
  and time, but not treated as hostile. Text that users can choose themselves, such as a name or an email, is
  treated as hostile.

## Map

```text
cmd/headsync/
  main.go           entry point, sync loop, status file, `healthcheck` subcommand
  config.go         settings and secret files
  sync.go           the order of one sync, policy groups, provider IDs, logging
  access.go         what a sync reads, the trust check, expiring nodes and pre-auth keys
internal/api        HTTP client for JSON: token, timeout, size limit, no redirects
internal/authentik  lists all groups, and reads the members of the access group, the groups below it, and the synced groups
internal/headscale  nodes, users, pre-auth keys, and the policy
internal/policy     rewrites the policy's groups section, without any I/O
tests/smoke.sh      tests the built image against tests/fake_api.py
```

`cmd/headsync` uses `authentik`, `headscale`, and `policy`, and the first two use `api`. The interfaces
`authentikAPI` and `headscaleAPI` in `sync.go` have one real implementation each, on purpose: the tests use
in-memory fakes.

## One sync, and why in this order

1. **`read`** reads Headscale's nodes, pre-auth keys, and users, then Authentik's groups.
   - Headscale comes first. Otherwise a user who joins the access group and signs in between the reads would
     be cut off.
   - Users come after nodes and keys. Otherwise the owner of a new node could be missing from the users.
   - All groups are listed first, with only their members' numbers. The members' details follow one group at a time,
     only from the access group, the groups below it, and the synced groups, and not from a group whose members are all
     known by then. A group that seems to have no members is always read, because hidden ones also come as an empty list.
     Users can make their own details very large, and Authentik builds its whole answer in memory, with a
     copy for each group. So one user in many groups could get it killed, and every sync would fail.
   - A list isn't from a single moment. Someone who moves to a group on a page that was already read would be in none,
     and be cut off. So the list is read twice, before any details, and the groups named above must have the same ID,
     name, parents, children, and members both times. The other groups aren't compared, because something always changes
     in a busy Authentik.
2. **`checkTrust`** decides whether these lists can be relied on to tell who to cut off. It goes by the OIDC
   users, which are the Headscale users with `provider == "oidc"`:
   - The OIDC owner of every untagged node and of every key must be one of the OIDC users. Step 3 goes by the owner's
     provider ID, which the second check never looks at. Emails aren't compared, because Headscale can report a
     node's owner with an old one.
   - At least one OIDC user must be a member of the access group. An empty group, a wrong issuer, or another
     subject mode matches nobody. If there are no OIDC users, there's nobody to cut off, so the check passes. It
     logs a warning, because a Headscale that sent another `provider` for them would look the same.
3. **`cutOff`** expires pre-auth keys, then nodes, so that an expired node can't register again with a key in
   between. One failure doesn't stop the others. If a key fails or there's no time for it, the nodes still expire, and one
   that registers again with it is expired by a later sync. A node whose request failed is expired again by the next syncs
   until that works, even if it looks expired by then.
4. **`syncGroups`** reads the policy, rewrites its groups, and writes it back. It reads the policy only now,
   because Headscale can't reject a write that's based on an old read.

Step 1 takes 2 minutes at most, and steps 3 and 4 a minute each. Pre-auth keys get only half of step 3's minute, so that
keys whose requests hang leave time for the nodes. Expiring one key or node is given up after 10 seconds, and isn't
started with less time left. The next sync goes on after the last key and node that this one tried.

If step 1 or 2 fails, nothing is expired or written, not even the groups: whatever makes the access group wrong
makes the policy groups wrong too. Step 1 also fails if a group can't be read that only the policy uses, on purpose, see
the [trade-offs](#deliberate-trade-offs). Steps 3 and 4 run even if the other one fails, so cutting off access never
depends on writing the policy.

## What the code relies on

This was checked in the source of Headscale v0.29.8 and of Authentik 2026.11, and on 2026-12-25 also against real
servers of these versions: sign-in, group sync, and cutting off access. Check it again before you support a new
Headscale version, and for each new Authentik release, because the README already allows those.

### Headscale

In `hscontrol/`: `policy/v2/types.go`, `types/users.go`, `types/node.go`, `types/preauth_key.go`, `db/users.go`,
`db/preauth_keys.go`, `state/state.go`, `oidc.go`, and `grpcv1.go`.

- The code uses `/api/v1`, which Headscale 0.30 deprecates and 0.33 removes.
- A user who signed in through OIDC has `provider == "oidc"`. For one created with `headscale users create`, and for
  `tagged-devices`, it's empty, but still sent. The same goes for the owner of a node or key.
- A provider ID is `CleanIdentifier(TrimSuffix(iss, "/") + "/" + sub)`, and never changes. It matches
  `<OIDC_ISSUER>/<uid>`, because Authentik's default subject mode sends the user's `uid` as `sub`.
- A user reference in the policy needs an `@`. Headscale strips a trailing one, then looks for a provider ID, and
  then for an email or a name in one step, all exact. So a reference that is one user's email and another's name matches
  both. At an OIDC sign-in, names can't contain `/` or `:`, and emails must be valid, so no user can imitate a provider
  ID. For users that an admin creates, Headscale checks neither.
- A reference that matches nobody is valid and matches no nodes. One that matches several users makes Headscale
  reject the policy.
- Group names are case-sensitive. The policy's top-level keys aren't, and `-` and `_` in them are ignored
  (`json.MatchCaseInsensitiveNames` in `github.com/go-json-experiment/json`), so `Groups` and `group_s` also
  count as `groups`.
- A user who still has nodes can't be deleted, and deleting a user deletes their keys, so every owner is in the
  list of users. The owner in a node is a cached copy, so its name and email can be old.
- Headscale finds a user only by the whole provider ID. So after the issuer changes, everyone gets a new user at their
  next sign-in, and the old one keeps its nodes and keys.
- Headscale leaves out a username that it doesn't allow and, by default, an email that isn't verified. In place of a
  missing name, the API sends the email or the provider ID.
- A tagged key's `user` is the one given with `--user`, or `null`. A tagged node's `user` is always
  `tagged-devices`. An untagged node or key without a user also has `null`, but Headscale doesn't create one. This was
  tried by changing its database.
- Expiring a pre-auth key leaves the nodes that it added alone, and doesn't fail if the key has already expired or
  doesn't exist.
- Every field is always sent. An empty list comes as `[]`, also in a node's `tags`.
- Expiring a node takes up to 0.5 seconds, because Headscale collects changes to nodes for that long.
- If Headscale can't write a node's expiry to its database, for example because the disk is full, the request fails and the
  other nodes aren't told. But the node looks expired from then on, until Headscale restarts. A check that runs every 5
  seconds usually tells the others, but missed 16 of 160 nodes in a test, and they still accepted those. A second request
  that works tells them. Pre-auth keys don't have this problem, because Headscale reads them from the database.
- A response over 4 MiB, the default limit of gRPC, fails with `429`, code 8, and `received message larger than max`.
  0.30.0-beta.1 has no such limit, but answers too many requests with the same status and code. So the error text decides
  whether a failed sync points to the README's recovery. It decides nothing else.
- A client chooses its node's expiry, also when it signs in again. Headscale 0.29.8 and 0.29.9 store one in the year 0,
  but protobuf's JSON starts at the year 1. So the list of nodes, or that node alone, then fails with `500`, code 2, and
  `seconds out of range` with a negative number. The text before it differs between the two versions. 0.30.0-beta.1
  refuses such an expiry, and can send one that 0.29.8 stored. Here too, the text only decides whether to point to the
  README.
- Without a loaded policy, reading it fails with `500` and `acl policy not found`. With `policy.mode: file`,
  reading works and writing fails.
- A policy whose own `tests` fail is rejected before it's stored, and the previous one stays active. The SSH rules
  are checked only after the new policy is applied in memory. If that check fails, nothing is stored, but the
  new policy may stay active until the next reload or restart. This was only seen in the source, never
  reproduced.

### Authentik

In `authentik/`: `admin/models.py`, `api/pagination.py`, `core/api/groups.py`, `core/models.py`,
`providers/oauth2/id_token.py`, `rbac/endpoint_checks.py`, `rbac/field_rules.py`, and `rbac/filters.py`.

- Group names are unique, and the list is ordered by name, so a group comes twice only if the list changes between two
  pages. The system setting `pagination_max_page_size`, 100 by default, caps the page size.
- Each page takes one query that counts the groups, and another that reads them. A group created between the two can
  push the last one out of the list, and the count still fits.
- `users` holds the numbers of all of the group's direct members, active or not, and `users_obj` their details.
  Neither is paginated, or filtered by the token's permissions for users. `users_obj` is null unless `include_users` is
  true, which is the default. `users`, `parents`, and `children` are always sent. A single group has the same fields as
  one in the list, but its members in no particular order.
- The numbers of a page's members come from a single query, so they fit together. Those of different pages, and the
  details of a single group, are read later.
- An administrator can write permission checks that hide fields from the token. They're off by default. A hidden
  `users`, `parents`, or `children` comes as `[]`, and a hidden `users_obj` as null. Single members can be hidden in
  `users_obj`, but not in `users`.
- Without permission to view groups, the list fails with `403`. With permission for some groups only, or if a permission
  check narrows the list, the others are left out without an error. But a group's `children` still name one that is left
  out, or whose `parents` are hidden.
- A `uid` is a hash of the user's number and the installation's ID, which both come from the database. So it stays the
  same under another issuer. After a restored backup, a new user can get the number, and the `uid`, of someone who was
  created after the backup.
- By default, users can change their display name and their locale, but not their username or email. Authentik takes
  requests of up to 32 MiB, so a name or a locale can be that long.

## What must always hold

Each of these has a test.

1. Tokens go only to the configured hosts, or to an [`HTTP_PROXY`](docs/configuration.md#configuration) that the operator sets.
   One set with `HTTPS_PROXY` only tunnels `https` requests, so it can't read the tokens.
2. Secrets are never read from the environment, and never appear in logs or in the health check.
3. A policy member is always a provider ID made from an Authentik `uid`, and no group name, member, or comment can
   add anything else to the policy.
4. The read fails if one of Headscale's lists is missing, the ID of a node, key, or group, a node's tags, a key's
   `reusable`, the `provider` of a user, also as the owner of a node or key, a group's name, members, parents, or children,
   or a member's `uid` or `is_active`, instead of counting as empty, untagged, used up, made by hand, unrelated, or
   inactive. It also fails if Authentik hides a group's members, or a group below the access group, from the token, unless
   a permission check also hides the `children` that name the group. Inactive members don't count.
5. A list that changes length while it's read or has a group twice, a page that points back to itself or an earlier one,
   a group that headsync uses and that isn't the same when the list is read again, or one whose details are about other
   members than the list, fails the read.
6. If it can't be read or trusted who has access, nothing is expired and nothing is written.
7. A tagged node, a node or key without a user, and one whose owner didn't sign in through OIDC are never expired.
   Neither are those of a current member's account under another issuer, if the `uid` and the username or email match.
   Such an account never counts for the trust check.
8. A dry run never writes or expires anything.
9. A change is logged as made only after it's made, or in a dry run. If its request fails, the log says that it may
   have been made.
10. Setting the same groups again changes nothing, and an unchanged policy isn't written.
11. The image holds only the files that the docs list under [Security](docs/security.md#security), and runs as the
    unprivileged user named there.
12. The health check never shows an older result than that of the last sync. If headsync has to end for that, it
    relies on `/dev/shm` being empty after a restart.
13. A sync takes 4 minutes at most. Requests that hang can delay the expiry of other nodes and keys, but not at every
    sync.
14. A node whose request to expire it failed is expired again until that works, and each sync fails until then. It isn't if
    it's gone, its owner has access again, or item 7 protects it. It's remembered only while it's in the list and looks
    expired.
15. The access group is never synced as a policy group, even if its name has the prefix. Otherwise, all of its direct
    members would get what the rules allow that group.

## Deliberate trade-offs

These are decisions. Reopen one only if the expected load or a new fact breaks its premise.

- **A policy edit made during a sync [can be lost](docs/behavior.md#policy-edits-during-a-sync).** Step 4 only keeps that window short.
- **The whole policy is reformatted.** Its layout isn't kept, on purpose.
- **All groups can become empty.** That's a valid state, which can't be told from a mistake. So a sync only warns if none
  of the policy's groups has a group in Authentik. It doesn't ask whether any group has the prefix: with one that's too
  short, `headscale-admins` still matches, but as `group:-admins`.
- **Some mistakes pass the trust check.** The docs [list them](docs/cut-off-users.md#cut-off-users-who-lose-access). A sync
  can at most warn about them, because it can't tell them for sure from a valid setup.
- **Every sync fails until a member of the access group has signed in**, once anyone else has.
- **A group that only the policy uses can stop the cut-off** if it can't be read. It says nothing about who has access, but
  the cause is rare, the failure is visible, and one rule for all groups is easier to rely on.
- **A member's devices and keys under another issuer stay, with only a warning.** Expiring them would cut off members
  when the issuer changes, or at every new sign-in if only `OIDC_ISSUER` is still the old one. Failing would block every
  sync for as long as Headscale has old users. The `uid` alone doesn't prove who it is, so the username or email must
  match too. If Headscale has neither a member's current username nor their email, their old devices and keys expire.
- **A restart of headsync forgets which nodes failed to expire.** One that looks expired can then stay connected until the
  policy changes, its owner signs in on it, or Headscale restarts. That takes a failed write, a missed check, and a restart
  before the next sync that works. Keeping the list would need a writable volume, and expiring all expired nodes again at
  every start would log each of them.
- **Tagged nodes are never expired.** Headscale can name the user who added one only if it joined with a key, and
  expiring it could take down a router that others rely on.
- **Child groups count only for the access group,** to match Authentik's group bindings.
- **Some hidden groups look deleted.** That's one that only the policy uses, or one below the access group if a
  permission check hides the `children` of the group above it, and the token can't see the group or its `parents`.
  Other groups can still have its ID in `children` or `parents`, but that doesn't show whether headsync needs it.
  With `include_children=true`, each listed group's `children_obj` would name its child groups, also those that the
  token can't see, unless a permission check hides that field too. But the list would then repeat every child group,
  with its attributes, under each of its parents, and a hidden group without a listed parent would still look deleted.
- **Every sync reads everything again.** At the expected load, a cache isn't worth its state.
- **Two changes at exactly the right moments can hide someone** for one sync. They then lose a policy group until the
  next one, or their devices and pre-auth keys expire, and they have to sign in again. Both lists of the groups must
  miss them or their group, which takes at least one change during each, with any number of pages.
- **On Headscale 0.29, a user can stop every sync** with
  [a list that's too large](docs/maintenance.md#recover-from-an-oversized-list) or with
  [a device that expires in the year 0](docs/maintenance.md#recover-from-an-expiry-in-the-year-0). Reading each device by its ID
  would help with both, but needs about 150 lines, and Headscale 0.30.0-beta.1 has neither problem. The owner chose this
  on 2026-12-26.
- **headsync reads up to 1 GiB per response.** The limit is only for a server that never stops sending. Users can store
  32 MiB of text in Authentik, so with a lower limit, a few of them could stop every sync. headsync skips text that it
  doesn't need, so it keeps only one such text at a time in memory.
- **Many users together can still stop every sync.** With 32 MiB of text each, 20 to 30 users in one of the groups that
  headsync reads got an Authentik with 2 GiB of memory killed. Only Authentik could limit what users store.
- **A repeated warning is only logged at debug level,** until a successful sync no longer has it. Otherwise a skipped
  group would log a line at every sync. A failed sync may not have got to all warnings, so none is forgotten then, and
  they can add up until a sync succeeds.
- **There's no signal handling.** Expiring twice does no harm, and the policy is written in a single request, so
  the next sync completes one that was cut short. The log can miss the one change that was being made.
- **There's no check for a stuck process.** Syncs run one after another, and every request and every sync has a time
  limit.
- **Updates are released without approval.** Once CI passes, Renovate merges updates other than major ones 3 days
  after their release, and security fixes at once. The owner chose this on 2026-12-18. Go's patch releases don't wait
  either, because Renovate doesn't recognize the security fixes in them. They also get their own pull request, so that a
  new minor version that can't be merged yet doesn't hold them back.
- **The public CA certificates are compiled in,** from the Go module `x509roots/fallback`, not copied from Alpine. The
  module follows Mozilla's date limits for CAs that are being phased out, which a certificate file can't hold, and
  `govulncheck` reports when it's too old. But Go uses its certificates only if it finds no others, so `SSL_CERT_FILE`
  replaces them instead of adding to them.
- **CI builds the image without a cache.** The commit hash is compiled into the binary, so the slow step runs for
  every commit anyway, and writing the cache took longer than using it saved.

## Testing, build, and release

- Unit tests use no framework: the HTTP clients talk to `httptest` servers, and `cmd/headsync` to the in-memory fakes
  in `helpers_test.go`. The fake Authentik server lists two groups per page, to test paging, and sends the members'
  details only when asked to, as Authentik does.
- CI runs the commands in the README's [Development](README.md#development) section, and also `go mod tidy -diff`
  and `govulncheck`. The run's summary shows the unit tests' coverage. It's only for information: no minimum is enforced.
- With Podman, build with `podman build --format docker`, because its default format drops the `HEALTHCHECK`, and
  put a `docker` wrapper that runs `podman` on the `PATH`. Without Go, use the images
  `golang:<version from go.mod>` and `golangci/golangci-lint:<version from ci.yml>-alpine`.
- A new input of the image must be added to `.dockerignore`, which lists what the build may use, and to the paths
  that the release job compares.
- A new Go module needs a permissive license, such as MIT, BSD, or Apache 2.0, because headsync is also offered under a
  commercial license. Its text goes into the image's `/licenses`, named after the last part of the module's path,
  without a version such as `/v2`. The smoke tests fail if one is missing.
- The image is built once, for both platforms. The smoke tests run it on each platform, and the release pushes
  the same archive, so what's released is what was tested. Both download it by its artifact ID, because any job of the
  run, such as one that runs a linter, could replace it under its name.
- A push to `master` releases if an input of the image changed since the last tag, or if there's no tag yet. To release
  anyway, run the CI workflow by hand on `master`. If a push cancels a manual run that is still waiting, start it again.
  A rerun of an older commit can't release over a newer tag or `latest`.
- The images are pushed first, `latest` as the last one, and then the tag is made. If `latest` isn't from the commit of
  the newest tag, the next push to `master` releases even without a change, so that `latest` never keeps code that was
  reverted. That also undoes a `latest` that was moved by hand, so revert the change instead. A version that the registry
  already has is never used again, so some versions can be missing from the releases. If the registry doesn't say what's
  published, or has no `latest` although there's a tag, the job fails and releases nothing.
- `SERIES` in `ci.yml` is the lowest major and minor version of the next release. A pull request with a breaking
  change raises the major version, and one with a new feature the minor version. A change is breaking if operators
  must change their setup for it. It also needs the new major version as the image tag in `docs/`. Check at the merge
  that `SERIES` is above the latest release's major and minor version. Otherwise the change is released as a patch.
  Raising it alone releases nothing.
- The untagged versions in the registry belong to tagged images: they're the platforms and the provenance. Don't
  delete them.

## Conventions

- Priorities, in this order: correct, safe, holds under the expected load, tested, fast, lean.
- Short, idiomatic Go on the newest version. Defaults and the standard library come before custom code.
- Comments only for a *why* that isn't obvious, such as a security reason or surprising behavior upstream. A
  clearer name beats a comment.
- Errors get context where the callee doesn't already give it. API errors already name the method and the URL.
  Independent failures are joined. When access is in doubt, nothing changes.
- Tests: arrange, act, assert. Each covers one behavior and is named after it. Fakes, not mocks.
- Each `//nolint` names the rule and the reason.
- A reported problem needs a concrete failing case.
