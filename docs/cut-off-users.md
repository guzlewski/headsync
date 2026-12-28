# Cut off users who lose access

Headscale keeps a device connected until its node key expires, even after its user loses access in
Authentik, and a pre-auth key lets a device join without signing in at all. So at each sync,
headsync expires every device and every usable pre-auth key of a user who isn't an active
member of the `ACCESS_GROUP` or one of its child groups. An expired device disconnects and has to sign
in again, and an expired pre-auth key can't add devices.

[Restrict sign-in](setup.md#restrict-sign-in) to the access group, so that an expired device can't sign in
again. Users outside the group are also left out of the policy groups, but without that restriction they
still sign in and get a new device, which the next sync expires.

The following devices and pre-auth keys are never expired:

- Tagged devices, such as subnet routers and exit nodes: they belong to their tags, not to the user who
  added them.
- Pre-auth keys that you created without `--user`, which Headscale allows only for keys with tags.
- Devices and pre-auth keys of users that you created with `headscale users create`.
- Untagged devices and pre-auth keys that have no user. Headscale doesn't create them. headsync logs a
  [warning](logs.md#logs).
- Devices and pre-auth keys that a current member has from another OIDC issuer, for example from before you
  [changed it](maintenance.md#change-the-oidc-issuer). The hashed ID and the email or username must be the member's. headsync logs a
  warning, and expires them once the member loses access.

**Give tags only to admins.** Tagged devices keep their access after the user who added them loses it, and a
tag owner can tag their own devices with `tailscale up --advertise-tags`. So list only admins in the policy's
`tagOwners`, and give tagged pre-auth keys only to admins.

**When an admin loses access, clean up by hand what headsync doesn't expire.** First wait for the next sync,
which expires their untagged devices and the pre-auth keys created for them with `--user`. Then do the
following, in this order:

1. **Headscale API keys:** find any that they may have a copy of with `headscale apikeys list`, and expire each
   with `headscale apikeys expire --id <ID>`. If headsync uses one of them, [renew it](maintenance.md#renew-credentials) first.
2. **Other pre-auth keys:** find any that they may have a copy of with `headscale preauthkeys list`, and expire
   each with `headscale preauthkeys expire --id <ID>`. If you still need one, create a replacement.
3. **Tagged devices:** find their personal ones with `headscale nodes list`, and delete each with
   `headscale nodes delete --identifier <ID>`. Keep the routers and servers that others still use. The list
   doesn't show who added a tagged device, so go by its name and tags.
4. **Untagged devices of other users:** find any that they added under a user made with `headscale users create`, or under
   another member, with `headscale nodes list`. Delete each with `headscale nodes delete --identifier <ID>`.

**Create the pre-auth keys of routers and servers without `--user`,** for example with
`headscale preauthkeys create --tags tag:router`. A tagged key with a user is expired once that user loses
access. The devices that it added stay connected, but one that loses its state can't join with it again.

**In the policy, refer to people only through synced groups,** never by email or username. This includes
`tagOwners`. Headscale rejects a policy in which an email or username matches more than one user, and
Authentik can be set to let users change their own.

Once anyone has signed in to Headscale through OIDC, each sync first checks that at least one of these users is
in the access group. If none is, or if the groups, users, devices, or pre-auth keys can't be read, the sync fails
and changes nothing. This stops the following mistakes before they cut off everybody or empty every group: an
empty access group, a group name that doesn't exist, an `OIDC_ISSUER` that nobody has signed in with, or an Authentik
token that can't see groups.

Some mistakes still get through. Look for them in the dry run's logs:

- `ACCESS_GROUP` is the wrong group, but it exists. The logs list devices of people who should keep access.
- `OIDC_ISSUER` is wrong, but nobody has signed in yet. The logs only warn that it can't be checked, so
  compare it with `oidc.issuer` in Headscale's configuration.
- `OIDC_ISSUER` is still the old issuer after a [change](maintenance.md#change-the-oidc-issuer). Members who sign in again are then in
  no policy group. If Headscale has neither their username nor their email, their new devices also expire after each
  sign-in. The warning about [another issuer](logs.md#logs) is normal after a change, so compare `OIDC_ISSUER` with
  `oidc.issuer`.
- The access group is empty, but nobody has signed in yet. The first live sync empties every policy group, so the
  logs show `to=[]` for each one that has members.
- `GROUP_PREFIX` is wrong, for example `Headscale-` instead of `headscale-`. The logs show `to=[]` for each policy group
  that has members, and a [warning](logs.md#logs) if none of the policy's groups has a group in Authentik. If the prefix is too
  short, they also show new groups, such as `group:-admins`.

The next sync acts on any change, so a user who is out of the access group only briefly can still lose their
devices and pre-auth keys. When you move someone between its child groups, add them to the new one before
you remove them from the old one.

To give a user access again, add them to the group. They sign in again on each device, and need new
pre-auth keys: expired ones stay expired.
