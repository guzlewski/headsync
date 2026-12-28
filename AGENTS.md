# Instructions for agents

headsync decides who keeps access to a tailnet. A mistake can disconnect everyone, or leave access to someone who
lost it. When access is in doubt, a sync must fail and change nothing.

## Before you change code

Read [ARCHITECTURE.md](ARCHITECTURE.md), above all these sections:

- [What must always hold](ARCHITECTURE.md#what-must-always-hold): each item has a test. Keep it that way.
- [Deliberate trade-offs](ARCHITECTURE.md#deliberate-trade-offs): these are decisions, not bugs to fix.
- [What the code relies on](ARCHITECTURE.md#what-the-code-relies-on): how Headscale and Authentik behave. Check a
  new assumption in their source, for the versions named there, and add it.
- [Conventions](ARCHITECTURE.md#conventions): follow them.

## Never

- Push to `master`, unless you were asked to release. A push can release a new version. Work on a branch.
- Try out broken code in the repository. Use a copy outside it.
- Run headsync against a real tailnet. Without `DRY_RUN`, the first sync cuts people off. Use the smoke tests, or
  throwaway servers with made-up users.

## Before you finish

- Run the commands in the README's [Development](README.md#development) section, `go mod tidy -diff`, and `govulncheck`
  as in `ci.yml`. If a tool is missing, [Testing, build, and release](ARCHITECTURE.md#testing-build-and-release)
  names the images to use instead. Say which commands you couldn't run.
- Update the docs in the same change. The [README](README.md) and `docs/` own what operators see: setup, settings,
  behavior, and logs. ARCHITECTURE.md owns the reasons. Don't repeat one in the other.
- If you change a log message or its keys, update `docs/` and `tests/smoke.sh`, which quote them.
- If you add a feature, a breaking change, a Go module, or an input of the image, follow
  [Testing, build, and release](ARCHITECTURE.md#testing-build-and-release).
