# Configuration

All settings are environment variables. Credentials are read only from files, never from the
environment. If settings are missing or invalid, the container exits with an error that names each of
them.

| Variable | Default | Description |
|---|---|---|
| `AUTHENTIK_URL` | Required | Authentik base URL, `http` or `https`. |
| `HEADSCALE_URL` | Required | Headscale base URL, `http` or `https`. |
| `OIDC_ISSUER` | Required | The `oidc.issuer` in Headscale's configuration, such as `https://auth.example.com/application/o/headscale/`. |
| `ACCESS_GROUP` | Required | Authentik group whose members, and those of its child groups, keep their devices. Other users' devices and pre-auth keys are expired. Once anyone has signed in to Headscale, at least one member must have, or the sync fails. |
| `AUTHENTIK_TOKEN_FILE` | `/run/secrets/headsync_authentik_token` | File with the Authentik token. |
| `HEADSCALE_API_KEY_FILE` | `/run/secrets/headsync_headscale_api_key` | File with the Headscale API key. |
| `GROUP_PREFIX` | `headscale-` | Prefix of the Authentik groups to sync, case-sensitive. Can't contain quotes, or start or end with a space. |
| `SYNC_INTERVAL` | `1m` | Time until the next sync after a successful one, at least `10s`. |
| `RETRY_INTERVAL` | `30s` | Time until the next sync after a failed one, at least `10s`. |
| `LOG_LEVEL` | `info` | The lowest level to log: `debug`, `info`, `warn`, or `error`, in lower or upper case. `warn` and `error` hide the changes, also those of a dry run, and `sync succeeded`. For what `debug` adds, see [Logs](logs.md#debug-level). |
| `DRY_RUN` | `false` | If `true`, logs the changes instead of writing them or expiring devices and pre-auth keys. An empty value is an error, but `DRY_RUN:` without any value counts as not set, see below. |

- Settings are never arguments: with any argument except `healthcheck`, such as `--dry-run`, headsync only prints
  its usage and exits.
- Always give `DRY_RUN` a value: `DRY_RUN: 'true'`, or `- DRY_RUN=true` if `environment` is a list. With only
  `DRY_RUN:` or `- DRY_RUN`, Compose takes the value from your shell or `.env` file. If neither has one, the variable
  counts as not set, so headsync runs live.
- To preview a change while headsync is live, start a dry run in its own container, and stop it with `Ctrl+C`:
  `docker compose run --rm -e DRY_RUN=true -e LOG_LEVEL=info headsync`.
- If the container has `HTTP_PROXY` set, which Docker's `proxies` setting does for every container,
  requests to `http` URLs go through that proxy, and it can read the tokens. To prevent that, list the
  Authentik and Headscale hosts in `NO_PROXY`.
- headsync trusts the public CAs. For a private CA, mount its certificate file and set `SSL_CERT_FILE` to its path.
  headsync then trusts only the CAs in that file. So if Authentik or Headscale has a certificate from a public CA, add
  that CA's root certificate to the file too.
