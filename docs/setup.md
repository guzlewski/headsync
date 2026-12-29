# Setup

## Before you begin

You need the following:

- Headscale 0.29.8 or a later 0.29 release. [Headscale 0.30](maintenance.md#headscale-030) isn't supported yet. On 0.29, any user
  can stop every sync, and with it the cut-off, by making [a list too large](maintenance.md#recover-from-an-oversized-list), or with
  [a device that expires in the year 0](maintenance.md#recover-from-an-expiry-in-the-year-0).
- `policy.mode: database` in Headscale's configuration, and a policy loaded with `headscale policy set`. In
  the default mode, `file`, the dry run succeeds, but the first live sync expires devices and then can't
  write the policy.
- Authentik 2026.11 or later.
- Headscale users who sign in through Authentik (OIDC), with the default **Subject Mode** of the
  Headscale provider in Authentik: **Based on the User's hashed ID**. headsync computes each
  member's provider ID from it.
- Docker Compose, with Authentik and Headscale on a network that the new container can join.

## Set up

### Create the groups

In Authentik, go to **Directory > Groups** and do the following:

1. Create the access group, such as `headscale`, and add everyone who may use the tailnet. Once users have
   signed in to Headscale, at least one of them must be in this group. Otherwise every sync fails and
   changes nothing.
2. For each group that your ACL rules use, create a group named `headscale-` plus its name, such as
   `headscale-admins` for `group:admins`. Add its members.
3. Optional: Make these groups child groups of the access group. Their members then count as members of the
   access group, so you don't need to add them twice.

### Create an Authentik API token

1. In Authentik, go to **Directory > Users**, click **New User**, and select **Service Account**.
2. Name the account `headsync`, turn off **Create group**, and finish. You don't need the
   password that Authentik shows.
3. Go to **Directory > Roles** and create a role named `headsync`.
4. On the role's **Permissions** tab, assign the global permission **Can view Group**. Authentik lists
   each group's members with it. Don't grant it for single groups instead: every sync fails if the access group or a
   group below it is missing, and any other missing `headscale-` group looks deleted, which empties it in the policy.
5. Go to **Directory > Users**, open `headsync`, and on its **Roles** tab click **Add to
   existing role** and select the role.
6. Go to **Directory > Tokens and App passwords** and create a token for the user `headsync`,
   with **Intent** set to **API Token** and an expiry date that suits you.
7. Copy the token's value.

### Store the credentials

1. Create a Headscale API key:

   ```sh
   docker compose exec headscale headscale apikeys create --expiration 365d
   ```

2. Optional: Choose another user for the container. It runs as `65534`, which most systems call `nobody`. Other
   programs on the host that run as `nobody` can then read the secret files too, for example a monitoring container
   that sees the host's files. To prevent that, use a number that nothing else on the host uses, such as `28417`:
   - In the commands of the next step, write `28417:28417` instead of `65534:65534`.
   - In the [Compose file](#start-the-container), add `user: '28417:28417'` to the `headsync` service.

3. Store both secrets in files that the container's user can read:

   ```sh
   {
     dir=/srv/appdata/headsync/secrets
     sudo install -d -m 0700 "$dir"
     for name in headsync_authentik_token headsync_headscale_api_key; do
       printf '%s: ' "$name"; stty -echo; read -r secret; stty echo; echo
       [ -n "$secret" ] || continue
       (umask 077 && printf %s "$secret" | sudo tee "$dir/$name" >/dev/null)
     done
     unset secret
     sudo chown -R 65534:65534 "$dir"
     sudo sh -c 'chmod 0400 "$1"/* && chmod 0500 "$1"' _ "$dir"
   }
   ```

   Paste the Authentik token first, then the Headscale API key from step 1. The prompts don't echo them,
   and they stay out of your shell history.

### Restrict sign-in

Let only members of the access group sign in, so that a user who loses access can't sign in again. Use
one of the following:

- **Headscale:** add the access group, such as `headscale`, to `oidc.allowed_groups` in Headscale's
  configuration. Authentik must send it in the `groups` claim. Members of its child groups might need
  their group listed too.
- **Authentik:** bind the access group to the Headscale application:
  1. Go to **Applications > Applications** and open the Headscale application.
  2. On the **Policy / Group / User Bindings** tab, click **Bind existing policy/group/user**.
  3. On the **Group** tab, select the access group and click **Create**.
  4. Make sure that this is the application's only binding. Otherwise, anyone who passes another one can sign in too,
     unless you edit the application and set its **Policy engine mode** to **ALL**. Everyone then has to pass all of them.

### Stop users from changing their name

In Authentik, go to **System > Settings** and turn off **Allow users to change name**.

By default, any user can give themselves a name of many megabytes. Headscale takes it over when they sign in, and
repeats it for each of their devices and pre-auth keys. On Headscale 0.29, every sync can then
[fail](maintenance.md#recover-from-an-oversized-list), and users who lose access stay connected until you remove the name, also from
Headscale. On any version, a few dozen such users together can get Authentik itself killed, and then every sync fails
too.

### Move devices off users made by hand

headsync never expires devices of users that you created with `headscale users create`. If people have devices there, for
example from before you set up OIDC, those stay connected when they lose access. These users have no `provider_id` in
`headscale users list --output json`. Do the following, in this order:

1. Find the pre-auth keys of these users with `headscale preauthkeys list`, and expire each that a person or their
   device may have a copy of with `headscale preauthkeys expire --id <ID>`. Otherwise, a device that you delete can join
   again by itself, and people can add devices that never expire.
2. On each device that belongs to a person, let its owner sign in again through Authentik, with
   `tailscale up --force-reauth --login-server <HEADSCALE URL>`. If the device has other settings, the command fails, and
   prints the full one to use. It can interrupt the connection, so don't run it on a remote device that you can only reach
   through Tailscale. Headscale then adds the device a second time, under the user that belongs to its owner's Authentik
   account, with another name and address. Skip this step if the owner shouldn't have access any more.
3. Delete the old entry with `headscale nodes delete --identifier <ID>`. `headscale nodes list` shows both, with their
   users.

### Start the container

1. Add the service to the `compose.yaml` that runs Headscale:

   ```yaml
   services:
     headsync:
       image: ghcr.io/guzlewski/headsync:1
       container_name: headsync
       restart: unless-stopped
       read_only: true
       cap_drop: [ALL]
       security_opt: ['no-new-privileges:true']
       environment:
         AUTHENTIK_URL: http://authentik:9000
         HEADSCALE_URL: http://headscale:8080
         OIDC_ISSUER: https://auth.example.com/application/o/headscale/
         ACCESS_GROUP: headscale
         DRY_RUN: 'true'
       secrets: [headsync_authentik_token, headsync_headscale_api_key]
       networks: [NETWORK]
       depends_on: [headscale]

   secrets:
     headsync_authentik_token:
       file: /srv/appdata/headsync/secrets/headsync_authentik_token
     headsync_headscale_api_key:
       file: /srv/appdata/headsync/secrets/headsync_headscale_api_key
   ```

2. Replace the example values in the service:

   - `NETWORK`: the network that reaches Authentik and Headscale. With `http` URLs, the tokens cross it
     unencrypted, so keep containers that you don't trust off it. If this `compose.yaml` doesn't define the network,
     because another one creates it, also add it at the top level, with its name from `docker network ls`:

     ```yaml
     networks:
       NETWORK:
         external: true
     ```

   - `AUTHENTIK_URL` and `HEADSCALE_URL`: their addresses on that network.
   - `OIDC_ISSUER`: the `oidc.issuer` in Headscale's configuration.
   - `ACCESS_GROUP`: the name of the access group.

3. If Authentik's server container has an underscore in its name, such as `authentik_server`, give it a
   network alias: Authentik answers `400 Bad Request` to a hostname that contains an underscore. To reach it as
   `authentik`, add the following to its service:

   ```yaml
   networks:
     NETWORK:
       aliases: [authentik]
   ```

4. Start the container in dry-run mode and watch its logs:

   ```sh
   docker compose up -d headsync && docker compose logs -f headsync
   ```

   In dry-run mode, headsync only [logs](logs.md#logs) the changes that it would make. Check these lines:

   - `node expired` and `pre-auth key expired`: the first live sync disconnects these devices and disables
     these keys. If someone should keep access, add them to the access group first.
   - `group changed`: a group with `to=[]` becomes empty. To keep its members, add them to the matching
     Authentik group, such as `headscale-ops` for `group:ops`. If that's the access group, which is never synced, use
     another group in your rules. If `from` and `to` show the same names, provider IDs replace the emails that you
     wrote.

5. Optional: Back up the policy. The first live sync also formats the whole policy, which a dry run
   doesn't show. A dry run also doesn't show whether Headscale accepts the new policy, for example if one of its `tests`
   would fail. To back it up, run the following command:

   ```sh
   docker compose exec headscale headscale policy get > policy-backup.hujson
   ```

6. If the changes are what you expect, remove `DRY_RUN` from `compose.yaml` and run
   `docker compose up -d headsync` again.

To confirm that it works, check the container's health:

```sh
docker inspect --format '{{.State.Health.Status}}' headsync
```

The command prints `healthy` after the first successful sync.

### Watch the container

If syncs fail for good, for example because a credential has expired, users who lose access stay connected, and nothing
else breaks that you would notice. So let a monitoring service tell you:

1. In a service that alerts you when an expected signal doesn't come, such as
   [Healthchecks](https://healthchecks.io) or a push monitor in [Uptime Kuma](https://uptime.kuma.pet), create a check
   that expects a signal every 5 minutes, and alerts you after 15 minutes without one. The service should run on
   another host, so that it also notices if this one is down.
2. On the host, run `sudo crontab -e` and add this line, with the URL that the service gives you:

   ```text
   */5 * * * * [ "$(docker inspect --format '{{.State.Health.Status}}' headsync)" = healthy ] && curl -fsS -m 10 --retry 3 -o /dev/null 'https://monitoring.example.com/YOUR-CHECK'
   ```

   It sends the signal only while the container runs and its syncs succeed. That includes dry runs, so you get no alert if
   you leave `DRY_RUN` on.
3. Test the alert: run `docker compose stop headsync`, wait until the service alerts you, and run
   `docker compose start headsync`.

Also put the expiry dates of both credentials in your calendar, and [renew each one](maintenance.md#renew-credentials) before.
