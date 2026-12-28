# headsync

headsync lets you manage access to your [Headscale](https://github.com/juanfont/headscale) network from
[Authentik](https://goauthentik.io). You put people into groups in Authentik, and Headscale follows, usually within
about a minute.

It's for self-hosted setups where people sign in to Headscale through Authentik.

## What it does

You choose one Authentik group as the *access group*: everyone who may use your network. Then headsync does two things:

- **It keeps your groups in sync.** If Alice is in the access group and in the Authentik group `headscale-admins`, she's
  also in `group:admins` in your Headscale policy. Take her out in Authentik, and she's out in Headscale too.
- **It disconnects people who lose access.** If someone leaves the access group, or their account is deactivated,
  headsync signs out their devices and disables their pre-auth keys, which add devices without a sign-in.

It never creates or deletes users, devices, or pre-auth keys in Headscale.

## Before you start

- **headsync takes over the whole `groups` section of your policy.** A group without a matching group in Authentik
  becomes empty, and comments inside the section are replaced. The rest of the policy is reformatted, but your rules and
  their comments stay. [See how groups reach the policy](docs/behavior.md#how-groups-reach-the-policy).
- **Disconnecting people can't be turned off.** So start with a dry run, which only logs what headsync would do. The
  setup guide begins with one.
- **Some devices are never disconnected,** such as tagged ones. When an admin loses access, you have to clean those up
  by hand. [See which ones, and how](docs/cut-off-users.md#cut-off-users-who-lose-access).

You need Headscale 0.29.8 or a later 0.29 release (0.30 isn't supported yet), Authentik 2026.11 or later, and Docker
Compose. The [full requirements](docs/setup.md#before-you-begin) also name a few settings to check.

## Get started

The [setup guide](docs/setup.md) takes you through each step:

1. Create the access group and your other groups in Authentik.
2. Give headsync a token for Authentik and an API key for Headscale.
3. Let only the access group sign in to Headscale.
4. Start headsync as a dry run, and check in its logs what it would change.
5. If that looks right, turn off the dry run.

## Documentation

| Page | What you find there |
| --- | --- |
| [Setup](docs/setup.md) | Everything from the requirements to a running container |
| [Cut off users who lose access](docs/cut-off-users.md) | Who gets disconnected, who doesn't, and what to do when an admin leaves |
| [Configuration](docs/configuration.md) | All settings, such as how often headsync syncs |
| [Behavior](docs/behavior.md) | How groups reach the policy, and what happens when a sync fails |
| [Logs and health check](docs/logs.md) | What the log messages mean, and how to tell that headsync works |
| [Maintenance](docs/maintenance.md) | Renewing credentials, restoring a backup, updating, and recovering from failed syncs |
| [Security](docs/security.md) | How headsync protects your credentials and your policy |

## If syncs fail

[Logs and health check](docs/logs.md) explains the messages. Two of them send you here:

- [Recover from an oversized list](docs/maintenance.md#recover-from-an-oversized-list)
- [Recover from an expiry in the year 0](docs/maintenance.md#recover-from-an-expiry-in-the-year-0)

## Development

Please open an issue before you send a pull request. headsync is also offered under a commercial license, so code
contributions need a signed agreement first.

[ARCHITECTURE.md](ARCHITECTURE.md) explains why the code is built this way, what it relies on in Headscale and
Authentik, and which trade-offs are deliberate.

To test your changes, run the following commands. The smoke tests need Docker on Linux, because they use
host networking, and Python 3.

```sh
go test -race ./...
golangci-lint run
docker build -t headsync:dev .
tests/smoke.sh headsync:dev
```

## License

Copyright (C) 2026 guzlewski

headsync is free software under the [GNU Affero General Public License](LICENSE), version 3 only.

If the AGPL doesn't work for you, for example because you want to include headsync in a closed-source product, a
commercial license is available. Write to <headsync@guzlewski.com>.
