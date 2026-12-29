# Maintenance

## Renew credentials

The Headscale API key expires after 365 days, and the Authentik token on the expiry date that you chose
when you created it. Renew each one before it expires: an expired credential makes every sync fail. To renew one, do the
following:

1. Create a new token or key as in the setup steps.
2. Run the [command that stores both](setup.md#store-the-credentials) again, with your own number if you chose one. Press Enter
   for the one that stays.
3. Restart the container with `docker compose restart headsync`.

## Change the OIDC issuer

The issuer changes with Authentik's domain, the application's slug, or the provider's **Issuer mode**. Headscale then
creates a new user for everyone at their next sign-in, and keeps the old ones with their devices and pre-auth keys. Do
the following:

1. In `compose.yaml`, set [`OIDC_ISSUER`](configuration.md#configuration) to the new issuer and `DRY_RUN` to `'true'`. If
   `LOG_LEVEL` is there, set it to `info`, or the changes may not be logged. Run `docker compose up -d headsync`. Then
   set `oidc.issuer` in Headscale's configuration to the new issuer too, and restart Headscale. Until step 3 is done,
   users who lose access stay connected.
2. Sign in to Headscale again as a member of the access group. Until someone does, every sync fails.
3. Check the [logs](logs.md#logs) for members' devices. An old device stays connected only if its user in
   `headscale users list` has the member's username or email in Authentik. Headscale leaves out usernames that it
   doesn't allow and, by default, emails that aren't verified. If a member's device is logged as `node expired`, going
   live disconnects it until they sign in again. To go live, remove `DRY_RUN` and run `docker compose up -d headsync`
   again.
4. Let the other members sign in again on each of their devices. Until then, their old devices are in no policy group.
5. Delete the old users, in this order: expire their pre-auth keys with `headscale preauthkeys expire --id <ID>`, delete
   their devices with `headscale nodes delete --identifier <ID>`, then delete each user with
   `headscale users destroy --identifier <ID>`. Otherwise, a device that has such a key stored can join again by itself,
   and its user can't be deleted. An old user can have the same name and email as the new one, so go by the
   `provider_id` that `headscale preauthkeys list`, `headscale nodes list`, and `headscale users list` show with
   `--output json`. Everything before its last `/` is the issuer. Compare all of that part, because the new issuer can
   start with the old one.

If someone else may have signed in as a member, for example after a break-in at Authentik, delete all old users, with
their keys and devices as in step 5, at once, because headsync keeps those of current members.

## Restore Authentik from a backup

A restore gives access and groups back to everyone who lost them after the backup was made, and takes them from those who
got them since. Authentik can also give a new user the same ID as someone who joined after the backup. Headscale and
headsync then take both for the same person, and the earlier one's devices keep access if no sync has expired them
before. So do the following, and create no accounts in Authentik until step 4 is done:

1. Before the restore, set `DRY_RUN` to `'true'` in `compose.yaml`. If `LOG_LEVEL` is there, set it to `info`, or the
   changes may not be logged. Run `docker compose up -d headsync` to apply it, and then `docker compose stop headsync`.
   Headscale then keeps the last policy, and nobody loses devices, even if something starts headsync again too early. But
   until step 4 is done, nobody is cut off either.
2. Once Authentik is back, repeat what changed since the backup, in the access group, its child groups, and every group
   that headsync syncs: remove everyone who had lost access or a group, and add those who had joined and still have an
   account. Also deactivate the accounts that had been deactivated or deleted.
3. Delete the Headscale users who were created after the backup: first expire their pre-auth keys, then delete their
   devices, then each user, as in [step 5 above](#change-the-oidc-issuer). `headscale users list` shows when each was
   created. Keep those without a `provider_id` in `headscale users list --output json`: they were made with
   `headscale users create`.
4. Run `docker compose up -d headsync`, and check the [logs](logs.md#logs) for `group changed`, `node expired`, and
   `pre-auth key expired`. They show what still differs from before the restore. If that's right, remove `DRY_RUN` from
   `compose.yaml` and run `docker compose up -d headsync` again.

Then create the accounts that are still missing. Those who should have access then sign in again.

## Recover from an oversized list

Headscale 0.29 can't send a list over 4 MiB. Any user can make one that large: with a very long name, or with a few
dozen devices that announce thousands of routes each. No setting of Headscale prevents the routes.

Every sync then fails with `the list is over 4 MiB` and changes nothing, so **users who lose access stay connected**
until you do the following:

1. Find the user in Headscale's database, because `headscale nodes list` can fail too. Look for a very long name, or for
   many devices of one user with much more data than others:

   ```sql
   select id, user_id, tags, auth_key_id, length(host_info) from nodes order by length(host_info) desc limit 10;
   select id, name, length(display_name) from users order by length(display_name) desc limit 10;
   ```

   A tagged device has no `user_id`. If it joined with a pre-auth key, look up that key's user:
   `select user_id from pre_auth_keys where id = <auth_key_id>;`.

   **Make sure that you have the right user:** the next steps can't be undone. A subnet router that announces many routes
   for a good reason is large too.

2. Deactivate the user in Authentik, so that they can't sign in again. If their name is long, also shorten it there, so
   that it doesn't come back when you reactivate them.
3. Expire each of their pre-auth keys with `headscale preauthkeys expire --id <ID>`. Otherwise, a device that you delete
   can join again. This finds the IDs: `select id from pre_auth_keys where user_id = <USER ID>;`.
4. Restart Headscale. Otherwise, a sign-in that the user had already started can still add devices again: by default,
   Headscale keeps it for 15 minutes, and doesn't ask Authentik again when the user confirms it.
5. Delete their devices with `headscale nodes delete --identifier <ID> --force`. This finds the IDs, also those of tagged
   devices that joined with one of their keys:

   ```sql
   select id, given_name, tags from nodes where user_id = <USER ID>
     or user_id is null and auth_key_id in (select id from pre_auth_keys where user_id = <USER ID>);
   ```

   Keep a tagged device that others need, also a large one that has a good reason for its routes. Delete a tagged device
   whose size has no good reason, even if you can't tell whose it is. If it joined with a pre-auth key, first expire that
   key with `headscale preauthkeys expire --id <auth_key_id>`. Otherwise, the device can join again by itself.

6. If `headscale nodes list`, `headscale preauthkeys list`, or `headscale users list` still fails, delete the user with
   `headscale users destroy --identifier <USER ID> --force`, then restart Headscale again. That also deletes their keys,
   which count for the size even when they're expired. Without this restart, Headscale still sends the name with each
   tagged device that joined with one of the keys.
7. If one of these commands fails with `received message larger than max`, use Headscale's API with an API key instead:
   `DELETE /api/v1/node/<ID>` or `DELETE /api/v1/user/<USER ID>`.
8. Wait until headsync logs `msg="sync succeeded"`, which it only does if
   [`LOG_LEVEL`](configuration.md#configuration) is `info` or `debug`. Only that sync cuts off everyone who has lost
   access in the meantime.
   If the syncs still fail with `the list is over 4 MiB`, start again: there can be more than one such user or device.

If the user was an admin, also [clean up by hand](cut-off-users.md#cut-off-users-who-lose-access) what headsync doesn't expire.

## Recover from an expiry in the year 0

A device can ask Headscale for its own expiry date. Headscale 0.29 accepts one in the year 0, but then can't send its
list of devices. Any user can cause this with a changed Tailscale client, on a new device or on one that they already
have.

Every sync then fails with `a node expires in the year 0` and changes nothing, so **users who lose access stay
connected** until you do the following:

1. Find every device with an expiration in the year 0, such as `0000-06-01`, and its user with `headscale nodes list`.
2. Deactivate the user in Authentik and remove them from the access group, so that they can't sign in again.
3. Expire each of their pre-auth keys with `headscale preauthkeys expire --id <ID>`. Otherwise, they can add such a
   device again. `headscale preauthkeys list` shows the IDs.
4. Restart Headscale. Otherwise, a sign-in that the user had already started can still add such a device again: by
   default, Headscale keeps it for 15 minutes, and doesn't ask Authentik again when the user confirms it.
5. Run `headscale nodes list` again, because there can be more of these devices by now. Expire each one with
   `headscale nodes expire --identifier <ID>`, which replaces the date.
6. Wait until headsync logs `msg="sync succeeded"`, which it only does if
   [`LOG_LEVEL`](configuration.md#configuration) is `info` or `debug`. Only that sync cuts off everyone who has lost
   access in the meantime.
   If the syncs fail with `a node expires in the year 0` again, start again.

If the user was an admin, also [clean up by hand](cut-off-users.md#cut-off-users-who-lose-access) what headsync doesn't expire.

## Headscale 0.30

headsync doesn't support Headscale 0.30 yet: only the beta 0.30.0-beta.1 was tested, and the stable version can differ.
In the beta, neither a list over 4 MiB nor a device that expires in the year 0 stops the syncs, but the following is
new:

- **When an admin loses access, also delete their OAuth clients.** These never expire, can add devices or change the
  policy, and still work after the user is deleted. headsync can't see them. So after step 1 of the
  [cleanup](cut-off-users.md#cut-off-users-who-lose-access), find any that the admin may have a copy of with
  `headscale api oauth-clients list`, and delete each with `headscale api oauth-clients delete <ID>`.
- **Before you delete a user, delete the tagged pre-auth keys that they may have a copy of.** On 0.29, deleting the user
  also deletes the tagged keys created with their `--user`. On 0.30, these keys stay without a user, and headsync never
  expires them. `headscale auth keys list` doesn't show whose they were.
- **Let headsync reach Headscale directly, as in the [setup](setup.md#start-the-container), and list every reverse proxy
  in front of Headscale in its `trusted_proxies`.** By default, Headscale answers at most 100 API requests in 10 seconds
  from one IPv4 address or IPv6 /64 network, and counts those without a valid API key too. Everyone behind an unlisted
  proxy shares its address, so if headsync goes through it too, a stranger could use up the limit and stop every sync. A
  listed proxy must add the client's address to `X-Forwarded-For`, the only header that Headscale reads for this.
- If more than about 90 pre-auth keys must be expired at once, the limit stops the rest, all devices, and the policy
  groups. The next syncs go on with them.
- Headscale refuses a policy of about 1 MiB or more. The sync then fails: devices and pre-auth keys still expire, but
  removed members stay in their policy groups until the policy is smaller.
- An API key or pre-auth key from Headscale 0.29 stops working in 0.32, unless it was used on 0.30 or 0.31.

The commands in these docs also change. Those that delete ask first, unless you add `--force`:

| On 0.29 | On 0.30 |
|---|---|
| `headscale apikeys create --expiration 365d` | `headscale api keys create --expiry 365d` |
| `headscale apikeys list` | `headscale api keys list` |
| `headscale apikeys expire --id <ID>` | `headscale api keys delete <ID>` |
| `headscale preauthkeys create --tags tag:router` | `headscale auth keys create tag:router` |
| `headscale preauthkeys create --user <ID>` | `headscale auth keys create <ID>`, never with tags |
| `headscale preauthkeys list` | `headscale auth keys list` |
| `headscale preauthkeys expire --id <ID>` | `headscale auth keys delete <ID>` |
| `headscale nodes delete --identifier <ID>` | `headscale nodes delete <ID>` |
| `headscale nodes expire --identifier <ID>` | `headscale nodes expire <ID>` |
| `headscale users destroy --identifier <ID>` | `headscale users delete <ID>` |
| `headscale users list`, to see when each was created | `headscale users list --columns='*'` |
| `provider_id` in `headscale users list --output json` | `providerId`, empty for users made with `headscale users create` |
| `provider_id` in `headscale nodes list --output json` or `headscale preauthkeys list --output json` | Only the user's ID, as `id` in `owner.user` |

## Updates and image tags

The image is published for `linux/amd64` and `linux/arm64` with the following tags:

- `ghcr.io/guzlewski/headsync:1`: the latest release with the major version 1. The [setup](setup.md#start-the-container)
  uses this one.
- `ghcr.io/guzlewski/headsync:latest`: the latest release.
- `ghcr.io/guzlewski/headsync:VERSION`: a specific release, for example `1.0.0`.
- `ghcr.io/guzlewski/headsync:sha-COMMIT`: the release built from a specific commit, for example
  `sha-1a2b3c4`.

Every image carries BuildKit build provenance that records the commit and workflow it was built from.
The provenance isn't signed, so it shows how an image was built but doesn't prove it. To read it, run
the following command:

```sh
docker buildx imagetools inspect ghcr.io/guzlewski/headsync:latest --format '{{json .Provenance}}'
```

To update, run the following command:

```sh
docker compose pull headsync && docker compose up -d headsync
```

`1` and `latest` include dependency updates and security fixes that are released automatically, without a manual
approval. To stay on one release, use its version as the tag. When a release needs a change to your setup, the
first number of its version goes up. `latest` then installs it anyway, but `1` stays on the last release before it and
gets no more updates, so change the tag once you've changed your setup.
