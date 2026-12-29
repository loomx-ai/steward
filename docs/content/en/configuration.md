---
title: "Configuration reference"
description: "Environment variables for the listen address, database, sign-in, roles, scan concurrency, scheduled scans, OIDC, and release checks, with their defaults."
navTitle: "Configuration"
---

Steward is configured with environment variables. `steward server start` also accepts the most common ones as flags; run `steward server start --help` to list them.

## Server settings

| Variable | Purpose | Default |
| --- | --- | --- |
| `STEWARD_ADDR` | Listen address | `127.0.0.1:8585` |
| `STEWARD_HOME` | Data directory for the SQLite database, credential key, and server status file | `~/.steward` |
| `STEWARD_AUTH_MODE` | `local` (no sign-in, loopback only) or `token` | `local`, or `token` when a token is set |
| `STEWARD_AUTH_TOKEN` | Sign-in token for token mode | — |
| `STEWARD_AUTH_ROLE` | Role granted to the token: `viewer`, `operator`, or `admin` | `admin` |
| `STEWARD_AUTH_SUBJECT` | Name recorded in audit events for actions taken with the token | `local-admin` |
| `STEWARD_CREDENTIAL_MASTER_KEY` | Base64-encoded 32-byte key that encrypts stored cloud credentials. Local mode with SQLite creates `credential-master-key` in the data directory automatically; token mode and PostgreSQL need this variable. Keep it for as long as you keep the data. | — |
| `STEWARD_DB_DRIVER` | `sqlite` or `postgres` | `sqlite` |
| `STEWARD_DB_DSN` | SQLite file path or PostgreSQL connection string | `steward.db` in the data directory |
| `STEWARD_DB_MAX_CONNS` | PostgreSQL connection pool limit, a positive integer. Keep it below the database role's connection limit. | 20 |
| `STEWARD_SCAN_CONCURRENCY` | Number of scan items run at the same time, a positive integer | `4` |
| `STEWARD_PUBLIC_URL` | The address people use to open Steward, such as `https://steward.example.com`. [Failure notifications](./schedules.md#notifications) link to the scan when it is set | — |

[OIDC connections](./oidc.md) use `STEWARD_OIDC_ISSUER_URL`, `STEWARD_OIDC_WORKSPACE_ID`, and `STEWARD_OIDC_SIGNING_KEY_FILE`.

The command line uses Chinese when `LC_ALL`, `LC_MESSAGES`, or `LANG` selects a Chinese locale, and English otherwise.

<span id="roles"></span>

## Roles

| Role | Can do |
| --- | --- |
| `viewer` | Read connections, scans, inventory, relationships, cleanup tasks, and audit events |
| `operator` | Everything a viewer can, plus start and control scans, manage scheduled scans, mark resources, and create, execute, pause, and resume cleanup tasks |
| `admin` | Everything an operator can, plus add, rename, validate, replace credentials for, and delete cloud connections, and change scheduled-scan settings and notification channels |

In local mode you are always an admin.

<span id="schedules"></span>

## Scheduled scans

The server schedules [scheduled scans](./schedules.md) itself; there is nothing to configure:

- Runs must be at least one hour apart, and six hours apart on Steward Cloud.
- When several Steward instances share a PostgreSQL database, only one of them starts the scan for each planned time.
- Notification webhooks may point at private addresses; on Steward Cloud they can only reach public ones.

## Release checks

Steward asks `checkpoint.loomx.ai` whether a newer release exists and whether a security advisory applies to the version you run. `steward version` shows the answer, every command shows an applicable advisory, and a running server checks again once a day.

The only query parameter is the running version. Steward leaves any previous `checkpoint_signature` file untouched and no longer sends it. The response is cached in `checkpoint_cache` for 24 hours or until the version changes. A failed check times out after three seconds by default and does not stop the command.

| Variable | Purpose | Default |
| --- | --- | --- |
| `STEWARD_CHECKPOINT_DISABLE` | A nonempty value other than `0` turns off checks and statistics | — |
| `DO_NOT_TRACK` | Same as above | — |
| `STEWARD_CHECKPOINT_SIGNATURE_DISABLE` | Pause statistics and keep checking for releases | — |
| `STEWARD_TELEMETRY_DISABLE` | Same as above | — |
| `STEWARD_CHECKPOINT_URL` | Endpoint to ask | `https://checkpoint.loomx.ai` |
| `STEWARD_CHECKPOINT_TIMEOUT` | Request timeout as a Go duration | `3s` |

Checks and statistics are off in continuous integration. Steward detects `CI`, `TF_BUILD`, `JENKINS_URL`, `TEAMCITY_VERSION` and `CODEBUILD_BUILD_ID`. Empty values, `0` and `false` do not count as CI.

`steward update` downloads from GitHub Releases directly, so updating still works with checks turned off.

## Installation statistics

Official stable releases enable basic statistics by default. To opt out before first use, set `STEWARD_TELEMETRY_DISABLE=1` for both the server and CLI. These environment switches pause sending and collection for the current process. A custom checkpoint service also pauses statistics. Source builds, previews and Steward Cloud servers do not participate.

Steward sends a random installation ID, version, operating system, architecture, event ID and time to PostHog in the US over HTTPS at `us.i.posthog.com`. The ID belongs to a data directory. Multiple people using one server count as one installation. A command or the daily check-in of a running server can contribute one check-in per UTC day and version. PostHog discards client IPs. Geolocation and person profiles are disabled. The production project currently retains events for two years.

An administrator can turn off **Settings → General → Privacy → Share installation statistics**. This applies to all commands using the same data directory, persists across restarts and clears the local queue and ID. Enabling it again creates a new ID. It does not recall events already sent. Offline events in `statistics/production/usage.sqlite` can be retried for up to 24 hours from creation. Expired rows are removed when the sender runs.

**Include feature usage** starts off. If enabled, Steward records which features the server handled each day and whether the API accepted or rejected a request or returned a server error. A successful request to start a scan or cleanup does not establish its final outcome. Turning this option off removes pending feature events. Statistics exclude commands, request text, accounts, credentials, connections, inventory, resource identifiers, scan results and audit contents.

[Network access and sign-in →](./deployment.md#network)
