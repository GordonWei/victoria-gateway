# Security Policy

## Supported versions

Only the latest release gets security fixes. Fixes ship as a new release;
older versions are not patched.

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Report it privately through GitHub:
[Security → Report a vulnerability](https://github.com/GordonWei/victoria-gateway/security/advisories/new).

Useful things to include:

- the version you run (release tag or commit)
- the relevant part of your configuration, with secrets removed
- steps to reproduce, and what an attacker gains

This project is maintained by one person in their spare time, so there is no
guaranteed response or fix time.

## What we especially want to hear about

- Bypassing authentication that is configured: webhook auth
  (`webhook_auth`, PagerDuty signatures), web UI auth (`webui_auth`), or the
  bearer token on the MCP and A2A endpoints.
- Leaks of credentials, or of log content that should have been masked
  (with `rag.mask_log_excerpt: true`).
- Prompt injection through alert or log content that makes the gateway do
  something beyond writing a summary, such as leaking data or changing what
  gets escalated.
- Reading or changing incident history without authorization.

## Known defaults, not vulnerabilities

These are documented choices. Please configure them before exposing the
gateway to a network you do not trust:

- The webhook endpoints and the web UI have no authentication until you set
  `webhook_auth` and `webui_auth`. See
  [Securing the web UI](docs/incidents-ui.md#securing-the-web-ui).
- `rag.mask_log_excerpt` is off by default, and when on it only redacts
  recognizable credential patterns. It is not a substitute for keeping
  secrets out of logs.
