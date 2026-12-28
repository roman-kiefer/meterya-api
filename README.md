# Meterya API

Meterya API is the Go backend for household energy data. It stores immutable events and current projections in PostgreSQL and supports local authentication or Keycloak sign-in. The Flutter web app is maintained in the separate Meterya App repository.

## Features

- Workspaces, members, roles, and metering points
- Meter readings, tariffs, monthly calculations, and reading photos
- Audit events and operator backup and restore
- Local password and mandatory MFA, or Keycloak authentication

## Local authentication

Set `AUTH_MODE=local` for both the server and CLI. The default is `oidc`. Unknown modes fail at startup. Local mode uses the existing database and requires no provider discovery, client credentials or realm. Use a matching Flutter build and forward `/auth/*` and `/api/*` to the API. Serve `/pilot` through the Flutter SPA. Legacy session cookies and migration callbacks are disabled. The local sign-in entry is `/auth/login`.

| Variable | Local mode |
| --- | --- |
| `DATABASE_URL` | Meterya PostgreSQL database |
| `PUBLIC_ORIGIN` | Exact HTTPS origin without a trailing slash. HTTP is allowed on localhost for tests. |
| `AUTH_ENCRYPTION_KEY` or `AUTH_ENCRYPTION_KEY_FILE` | 32 random bytes encoded in unpadded standard base64. Keep the same key across restarts and replicas. For existing pilot accounts use the original pilot encryption key. |
| `SMTP_ADDR`, `SMTP_FROM` | SMTP host:port supporting STARTTLS and sender mailbox |
| `SMTP_USER`, `SMTP_PASSWORD` | Optional pair for SMTP authentication after TLS |
| `AUTH_MAILPIT=true` | Isolated testing only. Routes all account mail to mailpit:1025 instead of SMTP settings. |
| `OPERATOR_SUBJECT` | Optional explicit subject for privileged backup and restore, independent of the administrator role |

On a new installation run `meterya bootstrap --name Household --email admin@example.com` on the server. No web endpoint can issue the initial link. A second command replaces the pending link. Open the latest message within 15 minutes. Finish the setup form within five minutes and before the link expires. Confirm the password and authenticator setup to create the account, workspace and administrator assignment atomically. Sign in with a fresh authenticator code. No user ID or session is issued to the CLI. Setup is unavailable once initialized.

Back up the authentication schema and key separately from application exports. Local mode accepts accounts already stored in the local authentication schema. It does not import OIDC users. Keep the migration mode for deployments with accounts still requiring migration.

### Migrate multiple Keycloak users

**Upgrade the dedicated client before deploying the API.** Both bridge and single-user migration require a signed ID token with exactly the two AMR entries `meterya-password` and `meterya-passkey`. A missing mapper blocks migration. Existing local login is unaffected.

Use [the Keycloak 26.8 fragment](deploy/keycloak/migration.fragment.json) as the configuration reference. For a fresh realm append its three arrays to the corresponding realm arrays before import. Replace both placeholders privately with the public origin and a unique random client secret. Never import literal placeholders. For an existing realm create the corresponding executions and AMR mapper in the admin console and select the new browser flow by name in the dedicated client override. Use the actual flow ID assigned by that realm. Do not replace the realm or its default browser flow.

Set the reference values only on the indicated successful executions, with a 300-second reference lifetime. Zero can expire during the ceremony. Keycloak can retain AMR values across SSO requests, so the mandatory password form, registered-factor guard and deny fallback are essential. Never substitute static token claims. Keep both WebAuthn user verification policies required. Test with an existing SSO session before rollout. Password-only and OTP-only users must receive Access denied without enrollment. For a user with OTP and a registered passkey, ordinary OTP login must still require fresh password and passkey verification when starting migration. Only then should local setup appear.

Migration 00014 adds a persistent mode record in the authentication schema. Use the same database, origin, operator subject and runtime key throughout. Preserve the original issuer for every bridge start and rollback. For an existing single-user pilot, reuse its encryption key as `AUTH_ENCRYPTION_KEY` or `AUTH_ENCRYPTION_KEY_FILE`. Keep the old provider available during the rollback window.

Set `AUTH_MODE=bridge` and configure the regular OIDC client, explicit `OIDC_ISSUER`, local SMTP and encryption settings, plus the separate `AUTH_PILOT_OIDC_CLIENT_ID` and `AUTH_PILOT_OIDC_CLIENT_SECRET`. Set `AUTH_MIGRATION_SUBJECTS` to comma-separated exact Keycloak subjects. Use `*` to include all active members and the configured operator. Narrowing the list affects new migrations only. Local sign-in remains available for enrolled accounts. New invitations and password resets use local delivery.

Use the dedicated WebAuthn flow described below. For Keycloak 26.8 include the **basic**, **profile**, **email** and **acr** default client scopes and verify that the signed token includes a fresh `auth_time`. Bind the migration client's browser override to required username/password, then a conditional registered-factor subflow with User Configured and alternative WebAuthn authenticators. Follow it with a conditional subflow checking that the registered-factor subflow was **not executed**, then required Deny Access. Require user verification. Do not allow SSO cookie authentication, recovery codes or initial factor registration in the proof flow. Validate this configuration independently before enabling the bridge.

1. Back up the installation and Keycloak. Stop all API replicas before transitions. Run the following commands on a trusted host using the bridge configuration. The report includes personal subject and membership identifiers. Restrict its distribution.

   ```sh
   meterya auth-migration -action begin -confirm
   meterya auth-migration
   ```

2. Start the bridge. Each selected member signs in through Keycloak and opens the local sign-in entry in the profile menu. Verify the password and existing passkey again. Set a local password, confirm TOTP and complete a separate local MFA login. No password or private passkey is copied. Register new local passkeys after login. The immutable subject is the identity binding.
3. Check `meterya auth-migration` during rollout. `pending` means no local account, `enrolled` means the first successful local sign-in is still required, and `verified` means it was recorded. Resolve `locked` and `recovering` accounts through the normal account procedures. Readiness requires a verified active ADMIN, all active members, the configured operator and no unresolved live legacy invitations. Inactive-only memberships are listed but do not block cutover. Review these and any realm users outside Meterya separately. Compare the subject, role, workspace ID and active flag for every membership.
4. Pause writes, make matching application and authentication backups and stop all replicas. Run `meterya auth-migration -action cutover -confirm`. Start with `AUTH_MODE=local` and the same database, origin, operator and key. No OIDC configuration is needed. Verify local MFA and permissions.
5. To roll back, restore provider availability, stop all API replicas and run `meterya auth-migration -action rollback -confirm` using the original bridge configuration. Restart the bridge. Every transition revokes sessions and outstanding sign-in flows. Rollback preserves local credentials and never reopens Keycloak access for migrated subjects. Returning to a pre-bridge release requires a separate coordinated recovery plan.

Do not delete the original realm or database during the rollback window. Preserve the mode record in operational database backups. The portable credential archive deliberately excludes deployment state and security history. A fresh archive restore requires new local login evidence for a subsequent migration report.

### Account limits and password policy

Migration 00010 adds per-account attempt windows. All replicas must run the same release. The old pilot counters remain available for rollback and do not carry over. Usernames and email aliases resolve to one subject. PostgreSQL admits up to 12 password checks and 12 authenticator checks independently per account per five minutes. Checks reserve capacity before verification. Completing MFA and creating a session clears the login counters for that account. Reset email requests have their own budget of three per five minutes and always return the same acknowledgement when throttled. Other operations have separate limits. Unknown identifiers map into 256 separate buckets per operation. Expired windows are reusable without waiting for cleanup.

Each API process allows two concurrent Argon2id calculations (64 MiB each plus runtime overhead) and one in-flight password login per account. Concurrent checks on different accounts still share finite CPU and memory. Size the deployment accordingly and configure aggregate admission controls at the trusted gateway. Account limits do not provide network-level traffic protection.

New passwords must have 15–128 Unicode code points. Enrollment, changes and resets reject account identifiers, blank passwords, repeated characters and selected common patterns. Existing passwords continue to work. Use a maintained offline compromised-password list in production. Set `AUTH_PASSWORD_BLOCKLIST_FILE` to a read-only file visible inside the API container, one hexadecimal SHA-256 digest of a UTF-8 password per line (up to one million entries). Mount it through a Compose override. Restart all replicas after updates. Missing or malformed configured files prevent startup. Without this setting only the built-in checks apply. No external lookup occurs. Password storage continues to use salted Argon2id.

Run `go test -count=1 -run 'TestLocal(AccountLimits|PasswordPolicy)' ./internal/auth` with `TEST_DATABASE_URL` pointing to an isolated PostgreSQL database. The test verifies independent accounts, username and email aliasing, expired windows and the subject of each issued session.

### Local profiles and account locks

Migration 00012 adds local profile names, email verification state and account locks. Open **Profile → Edit profile** after a fresh MFA sign-in. Name changes, email verification and administrative lock changes require a session authenticated within the past five minutes. Sign out and sign in again if that window has expired.

Enter the new address and copy the emailed verification code into the same session. Only a digest of the code is stored. A new request replaces the previous code in that session. Each account can request three messages and attempt eight confirmations per five minutes. Confirmation updates the verified address and workspace contacts, changes an email-based username, and invalidates sessions and pending authentication flows. A separate username stays unchanged. Existing account identifiers and conflicting memberships or pending invitations prevent reassignment. The previous mailbox receives a best-effort warning and the new mailbox receives a queued security notice. If the warning fails, the change remains committed. Profile names and lock status are part of the encrypted credential archive. Pending email confirmations are excluded.

An active system administrator with the ADMIN role can lock and unlock other local accounts under **Local accounts** across all workspaces. Moderators cannot perform these actions. Self-locking and locking the configured operator are prohibited. Locks terminate sessions, invalidate pending authentication flows and prevent new sign-ins and password resets. Unlocking requires a new sign-in and preserves factors, roles and memberships. The journal stores pseudonymous references for both the actor and the affected account. Name edits are journaled without email. Locks and unlocks generate security notices.

### Security journal and notifications

Migration 00011 assigns each local account a random audit reference. The API appends successful sign-ins and committed account changes to `auth.security_events` in the same transaction as the change. The journal stores an event number, UTC instant, fixed event type and pseudonymous account reference. Restrict database access to operators. This reference can be linked back to an account and must be treated as personal data. No automatic journal expiry is configured. Define retention and restricted archival according to the deployment policy. The journal is separate from the workspace event store. Neither application exports nor local credential archives include the journal or queued mail. Restoring credentials to fresh storage generates new references.

Local mode sends notices to the account mailbox for activation, migration, password change or reset, passkey registration, rename or removal, session revocation from security settings, authenticator replacement, generation of recovery codes and both stages of recovery. The combined recovery and password reset produces one completion notice. Successful logins do not trigger mail. Failure and throttling warnings use fixed stages without account identifiers. Protect infrastructure logs separately and disable request body, cookie, query parameter and SQL bind logging.

The API polls `auth.security_mail` every five seconds and resolves the recipient at delivery time. Configure the normal local SMTP settings before starting the API. In the OIDC migration pilot the worker runs only with explicit `AUTH_PILOT_MAILPIT=true`. Pending jobs persist across restarts. Failed deliveries retry after one minute with exponential backoff capped at 64 minutes. Delivery is at least once. A crash after SMTP acceptance may produce a duplicate. Monitor the queue and repeated `security mail deferred` warnings. Never expose the queue or journal through application exports.

```sql
SELECT count(*) AS pending, min(e.occurred_at) AS oldest, max(m.attempts) AS max_attempts
FROM auth.security_mail m JOIN auth.security_events e ON e.id = m.event_id;
```

With disposable PostgreSQL and Mailpit on the isolated test network, run `TEST_MAILPIT=true go test -count=1 -v -run 'TestPilotResetMailpit|TestLocalBootstrapMailpit' ./internal/auth ./internal/httpapi` with `TEST_DATABASE_URL` set. These checks cover recipient routing, event counts, retry, rollback and log minimization.

### Rotate the local runtime encryption key

Migration 00013 enables operator maintenance. Use a trusted host with the current API binary, `AUTH_MODE=local`, `DATABASE_URL` and the current runtime key. Make and verify a fresh encrypted credential backup first. Stop every API replica and migration bridge. Leave PostgreSQL running. Prevent automatic restarts and concurrent maintenance. The API holds a PostgreSQL session advisory lock on a dedicated connection while serving local credentials. Use direct database connections or session pooling. Older releases do not participate in this lock.

```sh
meterya auth-rotate
meterya auth-rotate -confirm -key-out /private/runtime-next.key
```

The preview performs the database changes and rolls back. The confirmed command generates a new 32-byte random key, re-encrypts every account's TOTP secret with its original subject binding, records the rotation and revokes local sessions, pending flows, ceremonies and emergency codes. It preserves passwords, TOTP replay counters, passkeys, ordinary recovery codes, locks and membership. Users keep their current authenticator configuration. Each pending emergency requires a new operator-issued code.

Use a private directory with restrictive permissions and a new filename. The CLI writes and syncs the key before database commit and never prints it. If interrupted, retain both files and check which key passes the offline preview before restarting. Mount the new file on every replica as `AUTH_ENCRYPTION_KEY_FILE`, remove any inline key, then start the API. Startup checks the configured key against stored factors. Test MFA and create a fresh backup before retiring the old runtime key. The independent backup wrapping key stays unchanged. Rotate it separately by creating a new backup with a new `AUTH_BACKUP_KEY_FILE`. Retain the appropriate wrapping keys for retained archives.

### Emergency replacement after losing all second factors

Restrict this CLI to authorized infrastructure operators. Verify identity independently and record the approval outside the account mailbox. Confirm the subject and existing address from trusted records. Do not copy personal command arguments into tickets or shared shell logs. This also works for the only administrator. The account must be unlocked and the user must know their current password and control their verified mailbox. There is no passwordless or MFA-free fallback.

```sh
meterya auth-recover -subject "$SUBJECT" -email "$VERIFIED_EMAIL" -confirm
```

Use the same database, origin, runtime key and SMTP settings as the local API. The command revokes existing sessions, passkeys, recovery codes and pending flows, restricts normal login and disables password reset. The user receives a single-use code by email. The database stores its digest for up to 15 minutes. Sign in with the existing password, select **Use a recovery code**, enter the emailed code, enroll a new authenticator and verify its TOTP within five minutes. Only confirmation authorizes a session. Generate new recovery codes and register replacement passkeys.

An expired code, abandoned enrollment, failed mail delivery or restart never lifts the restriction. Reissue the command after reconfirming identity. Reissuing invalidates previous codes and flows. Backups preserve the restriction and exclude the temporary code. Use a compatible release when restoring. Operator actions are journaled with no end-user actor reference. Maintain separate operator accountability through your host access logs.

To run the isolation test, set `TEST_DATABASE_URL`, `TEST_MAILPIT=true` and `TEST_METERYA_BINARY` to an absolute path to the freshly built executable inside a disposable test network with Mailpit. Run `go test -count=1 -v -run TestLocalMaintenanceMailpit ./cmd/meterya`. The test requires a free loopback port 8080.

### Local authentication disaster recovery

Run the CLI on a trusted host with `AUTH_MODE=local`, `DATABASE_URL` and the original `PUBLIC_ORIGIN`. Back up application data through the MFA-protected operator export. Record the operator subject separately. Keep writes paused between exports because the two snapshots are independent. Finish outstanding account recoveries first.

Generate a separate random wrapping key once, in a private directory outside the deployment. Keep a recoverable copy in a separate secret vault. Never mount this key in the running API. The following example assumes a new file and a POSIX shell.

```sh
(umask 077; set -C; openssl rand -base64 32 | tr -d '=\n' > /private/backup.key)
export AUTH_BACKUP_KEY_FILE=/private/backup.key
meterya auth-backup -file /archive/local.enc
```

Backup requires the normal runtime key. The versioned AES-256-GCM archive (64 MiB maximum) contains that key, subjects, verified account data, salted password hashes, encrypted TOTP seeds and replay counters, passkey registrations and unused recovery code hashes. Device private keys stay on authenticators. Sessions, pending flows, challenges, bootstrap links and rate counters are excluded. Protect the archive even when encrypted. Access to both the archive and wrapping key exposes all stored factors and password hashes.

Use the same API release on an isolated fresh database. Keep the server stopped and skip bootstrap. Only the wrapping key is required for decryption. Normal database migrations run on open. The first command checks the origin and factors, inserts the rows and rolls back. The second requires a new output file in a private directory. Neither command replaces existing accounts or workspaces.

```sh
meterya auth-restore -file /archive/local.enc
meterya auth-restore -file /archive/local.enc -confirm -key-out /private/runtime.key
```

The key file is synced before database commit. If commit fails or is interrupted, inspect the database and protect any leftover file before retrying. On Windows restrict the directory ACL to the service account. Start the API with `AUTH_ENCRYPTION_KEY_FILE=/private/runtime.key`, no inline key, and the original `OPERATOR_SUBJECT`. Sign in with password and MFA. Validate and confirm the matching application backup through the operator endpoints. Sign in again and check memberships before reopening access. An older snapshot can re-enable revoked passkeys, old passwords and spent recovery codes. Reconcile all changes since export and replace affected credentials before admitting users.

## Use with Docker Compose and Keycloak

The API and Keycloak images are publicly available from GHCR:

```text
ghcr.io/roman-kiefer/meterya-api:latest
ghcr.io/roman-kiefer/meterya-keycloak:latest
```

Run them with PostgreSQL 18 and the Meterya web app in a Compose network. An HTTPS reverse proxy routes requests to the services. If the public proxy runs on the host, bind the Compose gateway port only to loopback, for example `127.0.0.1:8080:8080`. Keep the API, Keycloak, and PostgreSQL ports inside the Compose network.

Once your deployment's Compose file and configuration are in place, start the services from that directory:

```sh
docker compose pull
docker compose up -d
docker compose ps
```

Configure the API container with:

| Variable                  | Value                                                                |
| ------------------------- | -------------------------------------------------------------------- |
| `DATABASE_URL`            | PostgreSQL connection URL for the Meterya database                   |
| `PUBLIC_ORIGIN`           | Public HTTPS origin, for example `https://meterya.example.com`       |
| `OIDC_ISSUER`             | `${PUBLIC_ORIGIN}/identity/realms/meterya`                           |
| `OIDC_INTERNAL_BASE`      | Internal Keycloak URL, for example `http://keycloak:8080/identity`   |
| `OIDC_CLIENT_SECRET`      | Secret of the `meterya-web` Keycloak client                          |
| `KEYCLOAK_SERVICE_SECRET` | Secret of the `meterya-invitations` Keycloak client                  |
| `OPERATOR_SUBJECT`        | Verified Keycloak subject authorized for operator backup and restore |

Configure the Keycloak container for PostgreSQL and start it with `start --import-realm`. Set `KC_HOSTNAME` to the public `https://.../identity` URL, `KC_HTTP_RELATIVE_PATH=/identity`, `KC_HTTP_ENABLED=true`, and `KC_PROXY_HEADERS=xforwarded` for TLS termination at the proxy. The [realm template](deploy/keycloak/realm.template.json) contains placeholders for the public origin, client secrets, and SMTP settings; render it with real values **outside the image** and mount it at `/opt/keycloak/data/import/meterya-realm.json` for the first start. It contains no demo user. Keycloak imports a realm only when it does not already exist, so later template edits do not update a running realm.

Use an empty PostgreSQL database for the first release. Older development schemas and backups are unsupported. After creating a real Keycloak user and configuring a second factor, create the first workspace with the API image:

```sh
docker compose exec api meterya bootstrap --name Household --subject '<keycloak-user-id>' --email 'admin@example.com'
```

The exact Compose services, domain, SMTP server, secrets, database volumes, and backup schedule belong to the deployment configuration. Keep secrets and the rendered realm out of Git. The API responds to `GET /health/live` and `GET /health/ready` for health checks.

### Integrated authentication pilot

The pilot migrates one existing Keycloak account in an isolated installation. Use a disposable copy of the Meterya database and a synthetic account. The regular OIDC client continues to serve the pre-migration sign-in. Pilot activation revokes all Meterya sessions for that subject and moves its sign-in to the local path. Keep the four pilot settings together for the lifetime of the installation.

| Variable | Value |
| --- | --- |
| `AUTH_PILOT_SUBJECT` | Exact Keycloak user ID of the pilot account |
| `AUTH_PILOT_OIDC_CLIENT_ID` | Separate confidential client with a dedicated browser-flow override |
| `AUTH_PILOT_OIDC_CLIENT_SECRET` | Secret of the migration client |
| `AUTH_PILOT_ENCRYPTION_KEY` | 32 random bytes encoded as unpadded standard Base64 |

Set `OIDC_CLIENT_ID` only if the existing Keycloak browser client uses a name other than the default `meterya-web`. The migration client's sole redirect URI is `${PUBLIC_ORIGIN}/auth/pilot/callback`. Enable Authorization Code with S256 PKCE. Bind its browser flow to required username/password, then a conditional sub-flow with **Condition - User Configured** and the two WebAuthn authenticators as alternatives. Require user verification in both WebAuthn policies. Follow that sub-flow with a conditional **Deny access** step when it did not succeed. Keep the migration flow limited to these executions and the client limited to Authorization Code. [Keycloak conditional two-factor flows](https://www.keycloak.org/docs/latest/server_admin/index.html#_2fa_conditional_workflow_examples)

Sign in to the existing Meterya installation through Keycloak, then select **Local sign-in (pilot)** in Flutter. Enter the Keycloak password and use an already enrolled passkey again. Set a local password and enroll local TOTP. After activation, sign in with the local password and a new TOTP code. Open **Local sign-in (pilot)** in the profile menu within five minutes of signing in and select **Add passkey**. At the next sign-in, enter the local password and choose **Use passkey** or enter a TOTP code. Local registration uses the hostname of `PUBLIC_ORIGIN` as the relying party ID and requires user verification. The existing Keycloak credential stays in Keycloak. [WebAuthn](https://www.w3.org/TR/webauthn-3/)

The Flutter pilot route is `/pilot`. The API serves its JSON flow under `/auth/pilot/*` and also serves standalone browser forms at `/auth/pilot`. The resulting session works with the existing application API, including `/api/v1/me`. The pilot requires HTTPS outside localhost. Keep the public origin stable after passkey enrollment. For local reset testing only, set `AUTH_PILOT_MAILPIT=true` on the pilot API in the isolated development network. This enables **Forgot password?** in Flutter and sends only to the migrated address through `mailpit:1025`. Keep this disabled outside the test environment.

The link expires in 15 minutes. Submitting a new password exchanges the link for a browser-bound flow lasting at most five minutes. Confirm with a registered passkey or TOTP. A recovery code starts restricted replacement setup and the password only changes after the new TOTP is verified. Reset invalidates all Meterya sessions, pending sign-ins and other reset links for this subject. Sign in again with the new password and MFA.

Run `TEST_MAILPIT=true go test -count=1 -run TestPilotResetMailpit ./internal/auth` with `TEST_DATABASE_URL` set in a disposable network where Mailpit is available at `mailpit:1025` and `mailpit:8025`. The test uses a separate PostgreSQL schema and removes its own messages.

#### Local account security

Open **Account security** in the profile menu. Local accounts see their active sessions, sign-in times, last activity and the current session. Sign in again if more than five minutes have passed before making changes. End a different session individually or sign out normally to end the current one. The list uses public identifiers and never returns session tokens.

Add, rename or remove passkeys. Removing a passkey unregisters it from Meterya. The device or password manager may keep its own copy. Changing the password requires the current password and a different password of 15 to 128 characters. Changing the authenticator requires confirmation with a code from the new setup. Both changes revoke all sessions and pending authentication flows. Registered passkeys and unused recovery codes remain valid.

#### Local invitations in the isolated pilot

Set both `AUTH_PILOT_MAILPIT=true` and `AUTH_PILOT_INVITATIONS=true` alongside the four pilot settings. The API then routes workspace invitations and retries to Mailpit. The default invitation provider remains Keycloak. Use synthetic addresses only. The migration allowlist still applies to Keycloak accounts. Existing workspace members who have not migrated cannot register a second identity through a local invitation.

Invite a new address from workspace management. Open the message in Mailpit and select **Accept invitation** in Flutter. Possession of the link verifies the invited address. The link expires after seven days and the setup form after at most five minutes. Choose a password of 15 to 128 characters and confirm the TOTP setup. The API creates the account and membership together and consumes the invitation. Sign in with the invited email, password and a fresh TOTP code. You can now add a passkey. For a subsequent invitation to another workspace, sign in with the existing local account and reopen the invitation link.

Run `TEST_MAILPIT=true go test -count=1 -run TestPilotInvitationMailpit ./internal/httpapi` in the same disposable test network as the reset test. Use isolated mailboxes for these tests.

From a recent local MFA session, select **Generate recovery codes** in the pilot security screen. Store the eight displayed codes offline. Generating a new set revokes the previous set. To recover, enter the local password, select **Use a recovery code**, and enter an unused code. This revokes existing local sessions and opens a five-minute setup for a replacement TOTP factor. The application opens only after a code from the replacement setup is verified. That confirmation retires the old factors and remaining recovery codes. Generate a fresh set from the security screen after recovery. [NIST guidance on saved recovery codes](https://pages.nist.gov/800-63-4/sp800-63b.html#saved-recovery-codes)

## Running API version

`GET /api/v1/version` is available without authentication and returns HTTP 200
with `Content-Type: application/json` and `Cache-Control: no-store`:

```json
{"version":"v1.2.3"}
```

The version is embedded in the binary at build time. Local builds default to
`dev`. To build a binary or Docker image with a release version:

```sh
go build -ldflags="-X main.version=v1.2.3" -o meterya ./cmd/meterya
docker build --build-arg VERSION=v1.2.3 -t meterya-api:v1.2.3 .
```

Docker builds without `VERSION` also default to `dev`. The release workflow
embeds the release tag and publishes the same image under that tag and `latest`.
An image deployed through `latest` therefore reports its original release tag.
Runtime environment variables do not override the embedded version, and the
response does not include commit IDs.

## GitHub releases

Pushing a version tag such as `v1.0.3` runs the release workflow. After all
checks pass and the API and Keycloak images are published, it creates a GitHub
release for that existing tag with automatically generated release notes.
Rerunning the workflow preserves an existing release. The `contents: write`
permission is limited to the release job.

Tags created before this workflow change do not gain releases automatically;
their missing GitHub releases must be created separately after verifying that
the corresponding image publication succeeded.

## Development checks

```sh
go test ./...
go vet ./...
```

PostgreSQL integration tests require `TEST_DATABASE_URL` pointing to a dedicated test database; they are skipped when it is unset. The release workflow runs them with PostgreSQL.

## Community

See the [contribution guide](CONTRIBUTING.md), [security policy](SECURITY.md), and
[accessibility information](ACCESSIBILITY.md). Please follow the
[Code of Conduct](CODE_OF_CONDUCT.md).

Licensed under [AGPL-3.0-only](LICENSE). Copyright © 2026 Meterya contributors.
