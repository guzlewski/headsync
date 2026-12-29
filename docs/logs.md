# Logs

When it starts, headsync logs `msg=started` with its settings, except the secrets. `revision` is the commit that the image
was built from. If settings are missing or invalid, it logs `invalid configuration` with each of them, and exits.

If you set [`LOG_LEVEL`](configuration.md#configuration) to `warn` or `error`, the lines with `level=INFO` are missing:
`started`, `sync succeeded`, and every change, also in dry-run mode.

headsync logs each change after it's written, or instead of writing it in dry-run mode, with
one line per changed group. A list with more than one member is quoted:

```text
time=2026-12-18T10:00:00.000Z level=INFO msg="group changed" group=group:ops from=[alice@example.com] to="[alice@example.com bob@example.com]"
time=2026-12-18T10:00:00.000Z level=INFO msg="group changed" group=group:server from=[alice@example.com] to=[]
```

Logs name users as the policy's comments do: a removed user by the comment after their provider ID. Emails and usernames
that you wrote yourself are logged as they are, without your comments. Rewrites that change no members, such as updated
comments or formatting, are only logged at [debug level](#debug-level).

It also logs each device and pre-auth key that it expires. Logs call devices nodes, as Headscale does,
and name a pre-auth key by its ID, as `headscale preauthkeys list` shows it:

```text
time=2026-12-18T10:00:00.000Z level=INFO msg="node expired" node=bob-phone owner=bob@example.com
time=2026-12-18T10:00:00.000Z level=INFO msg="pre-auth key expired" key=7 owner=bob@example.com
```

In dry-run mode, all these lines end with `dry_run=true`, and every sync repeats them, because nothing was
changed.

If the request for a change fails, Headscale may have made the change anyway, for example if only its answer was lost.
The next sync makes only the changes that are still needed, and logs nothing about the others. So headsync logs each
change whose request failed. A device can then look expired in Headscale but stay connected. So as long as its user has no
access, each sync expires it again until that works, and fails until then:

```text
time=2026-12-18T10:00:00.000Z level=ERROR msg="node may not have expired" node=bob-phone owner=bob@example.com err="POST http://headscale:8080/api/v1/node/2/expire: 502 Bad Gateway: \"\""
time=2026-12-18T10:00:00.000Z level=ERROR msg="pre-auth key may not have expired" key=7 owner=bob@example.com err="pre-auth key 7: POST http://headscale:8080/api/v1/preauthkey/expire: 502 Bad Gateway: \"\""
time=2026-12-18T10:00:00.000Z level=ERROR msg="group change may not have been written" group=group:ops from=[bob@example.com] to=[]
```

headsync forgets these devices when it restarts. If that happens before it has logged `node expired` for one, and its user
still has no access, expire it by hand with `headscale nodes expire --identifier <ID>`. The error has the ID, here `2`.

The first successful sync, and the first one after a failure, logs `msg="sync succeeded"`. Other successful
syncs log only changes and new warnings. Each warning is logged once, and again after a restart, or if its cause comes
back after a successful sync without it.

Until someone signs in to Headscale through OIDC, a warning says that `OIDC_ISSUER` can't be checked.
Skipped groups and members are logged as follows:

```text
time=2026-12-18T10:00:00.000Z level=WARN msg="skipping Authentik group: invalid policy group name after the prefix" group=headscale-a/b
time=2026-12-18T10:00:00.000Z level=WARN msg="skipping Authentik group: it's the access group" group=headscale-users
time=2026-12-18T10:00:00.000Z level=WARN msg="skipping Authentik group member: not in the access group" group=headscale-ops member=bob@example.com
```

If the policy has groups, but none of them has a group in Authentik, all of them become empty. A warning then asks
whether the prefix is right. Skipped groups, such as the access group, don't count:

```text
time=2026-12-18T10:00:00.000Z level=WARN msg="none of the policy's groups has a group in Authentik (is GROUP_PREFIX right?)" prefix=Headscale-
```

If a member has devices or pre-auth keys from [another issuer](maintenance.md#change-the-oidc-issuer), a warning names both:

```text
time=2026-12-18T10:00:00.000Z level=WARN msg="not expiring devices and keys of a member's account under another issuer" owner=alice@example.com issuer=https://old.example.com/application/o/headscale
```

If an untagged device that hasn't expired, or a usable untagged pre-auth key, has no user, headsync can't tell whose it
is, and never expires it. Headscale doesn't create such entries, so look for what changed its database:

```text
time=2026-12-18T10:00:00.000Z level=WARN msg="not expiring an untagged node without a user" node=bob-phone
time=2026-12-18T10:00:00.000Z level=WARN msg="not expiring an untagged pre-auth key without a user" key=7
```

A failed sync logs `msg="sync failed"` with the reason:

```text
time=2026-12-18T10:00:00.000Z level=ERROR msg="sync failed" err="refusing to sync: no Headscale user is a member of access group \"headscale\" (is OIDC_ISSUER Headscale's oidc.issuer?)"
```

If the token can't see a child group of the access group, or gets it without its parent groups, the reason names the
group's ID. The group's address in Authentik's admin interface ends with that ID:

```text
time=2026-12-18T10:00:00.000Z level=ERROR msg="sync failed" err="refusing to sync: core/groups/: child group 9d2e4f60-8b3a-4c7d-a5e1-7f6b0c9d8e2f of \"headscale\" isn't in the list or came without this parent, it changed or the token can't see it (does the token's role have the global permission \"Can view Group\"?)"
```

If a user has made a list that Headscale can't send, because it's [too large](maintenance.md#recover-from-an-oversized-list) or a
device in it [expires in the year 0](maintenance.md#recover-from-an-expiry-in-the-year-0), the reason names the section that helps:

```text
time=2026-12-18T10:00:00.000Z level=ERROR msg="sync failed" err="refusing to sync: the list is over 4 MiB, which Headscale 0.29 can't send, see \"Recover from an oversized list\" in the README: GET http://headscale:8080/api/v1/node: 429 Too Many Requests: …"
time=2026-12-18T10:00:00.000Z level=ERROR msg="sync failed" err="refusing to sync: a node expires in the year 0, which Headscale 0.29 can't send, see \"Recover from an expiry in the year 0\" in the README: GET http://headscale:8080/api/v1/node: 500 Internal Server Error: …"
```

If devices or pre-auth keys couldn't be expired, it only gives their numbers. Each failure has its own line, and the next
sync goes on with those that this one had no time to try:

```text
time=2026-12-18T10:00:00.000Z level=ERROR msg="sync failed" err="nodes to expire: 1 of 2 failed, 0 weren't tried"
```

## Debug level

With [`LOG_LEVEL=debug`](configuration.md#configuration), headsync also logs:

- the start of each sync, and each success
- each repeated warning, at every sync and sometimes more than once in a sync, for example for each device of the same user
- each rewrite of the policy that changes no members

```text
time=2026-12-18T10:00:00.000Z level=DEBUG msg="sync started"
time=2026-12-18T10:00:00.000Z level=DEBUG msg="skipping Authentik group member: not in the access group" group=headscale-ops member=bob@example.com
time=2026-12-18T10:00:00.000Z level=DEBUG msg="policy rewritten, no members changed" dry_run=false
time=2026-12-18T10:00:00.000Z level=DEBUG msg="sync succeeded"
```

## Health check

The container is healthy if its last sync succeeded. A sync counts as successful only if every part of it
succeeds: the access check, expiring devices and pre-auth keys, and the group sync. The image's
`HEALTHCHECK` runs `headsync healthcheck` every minute.

Docker reports the container's health as follows:

- `starting` until the first successful sync, which normally takes a few seconds.
- `healthy` from then on, while syncs succeed.
- `unhealthy` after 3 failed checks in a row: about 2 to 3 minutes after syncs start failing, or about 4
  minutes after the container starts if none succeeds. A server that hangs can delay this by up to 4 minutes, because
  a sync's result is only known when it ends. A failure doesn't show if a retry succeeds within 2 minutes, see
  [`RETRY_INTERVAL`](configuration.md#configuration).

To see why the container is unhealthy, run the check yourself. It prints the last sync's error:

```sh
docker exec headsync /headsync healthcheck
```

If headsync can't write a sync's result, it logs `msg="writing the sync status"` and removes the old result, so that the
check fails, and keeps syncing. If it can't remove the old result either, it exits with an error, and Docker starts it
again, because of `restart` in the Compose file.

Don't start a second headsync with `docker exec`. It shares the health check's status with the first one, so a dry
run can make the container look healthy while its live syncs fail. Running `/headsync healthcheck` that way is fine.

Docker doesn't restart an unhealthy container, and tells nobody about it. To get an alert,
[watch the container](setup.md#watch-the-container).
