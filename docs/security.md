# Security

- The image is built `FROM scratch` and holds only a static binary, with the public CA certificates in it, and
  license texts, all owned by root, with no shell or package manager. It runs as the unprivileged user
  `65534:65534` and works with a read-only root filesystem, no capabilities, and `no-new-privileges`.
  The licenses of headsync, Go, and the Go modules in the binary are in `/licenses`.
- It opens no ports. Tokens are sent only to the configured URLs: redirects aren't followed, and URLs that
  contain credentials, a query, or a fragment are rejected.
- Responses are limited to 1 GiB, must start within 30 seconds, and end within 2 minutes. Expiring a device or
  pre-auth key times out after 10 seconds, and a sync takes 4 minutes at most.
- If you limit the container's memory, allow at least 512 MiB. Users can store large text in Authentik, and headsync
  has to read past it.
- A comment that contains anything other than ASCII letters, digits, spaces, and `@._+-` is written as a quoted
  string with escapes, so a line break in an email or username can't end the comment and add policy.
- Group names are validated before they're written, and every group name and member is written as an
  escaped JSON string.
- The sync fails if an answer lacks one of the following, rather than counting it as empty: Headscale's lists, the ID of
  a device, pre-auth key, group, or member, a device's tags, whether a pre-auth key is reusable, how a user signed in
  (`provider`), a group's name, members, parent groups, or child groups, or whether a member is active. It also fails if
  Authentik names a child group of the access group, but doesn't list it.
- The Go build image, the Dockerfile frontend, and the BuildKit image are pinned by digest, GitHub
  Actions by commit SHA, golangci-lint and govulncheck by version tag, and Go modules by `go.sum`. CI
  runs `govulncheck` on every change and every week.
