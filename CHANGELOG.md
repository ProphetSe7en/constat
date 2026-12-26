# Changelog

## v0.12.0

Constat can now give containers their network back when the container they share it with restarts, watch CPU use, update itself and show the load on each disk. Your settings carry over, and nothing new acts on its own until you turn it on.

### Highlights

- Network Repair: apps behind a VPN container get their network back when the VPN container restarts or is replaced.
- CPU Watch: warn or restart a container that uses too much CPU for too long.
- Constat can update itself.
- New Disks tab: the load on each disk, and on Unraid the disk names, spin status and temperature.
- Ports view: every port your containers use, and whether a port is free.
- A calmer network map.

### New: Network Repair

Some containers use the network of another container, for example qBittorrent behind a VPN container. When that container restarts, or is replaced by Unraid, an update or Docker Compose, the others lose their network and stay offline until someone restarts them. Constat can now fix that. It is the same job ContainerNetwork AutoFix (CNAF) does, and containers that CNAF looks after are left to it.

Turn on **Repair automatically** under **Tools > Network Repair**. Constat waits until the container is healthy, so a VPN has connected first, and then reconnects the containers that depend on it. A container that could not start while the other one was down is started. **Repair when Constat starts** also fixes what broke while Constat was not running. It is off by default.

**Network > Network Repair** shows each container whose network others use, with the state of each container that depends on it, and a **Repair now** button. A container that lost its network gets a **No network** badge in the table. **Activity** shows each repair step by step, and **Log** keeps the last 1000 lines.

### New: CPU Watch

Add a rule under **Tools > CPU Watch**, or from a container's detail panel: a limit in cores, a time window, and what to do: **Warn**, **Restart** or **Warn then restart**. One core is 100% in the CPU column. Constat uses the average over the window, so short bursts do not count. You can limit the number of restarts, for example 3 in 24 hours. When a container reaches that limit, Constat stops it and sends you a message. **Pause all rules** turns every rule off without removing it.

### New: Constat updates itself

Constat can now update its own container: with its **Update** button, with **Update all**, or with automatic updates when you tick **Update Constat itself too**. Constat cannot replace its own container while it runs, so a small helper container does it and is removed afterwards. The page loses its connection for a minute or two and comes back by itself. If the new version does not work, the previous one is put back. Update all and automatic updates do Constat last.

### New: Disks tab

The Disks tab shows how much each disk in the server reads and writes and how busy it is, with a chart from 1 hour up to 7 days. On Unraid, the disks have their Unraid names and are grouped by parity, array and pool, with spin status and temperature. A small helper container reads these from Unraid when Constat starts, and once a minute while the tab is open. Measuring the load does not wake disks that have spun down. To hide the tab, turn off **Show the Disks tab** under **Config > Display**. Constat then stops measuring the disks.

### New: Ports

**Network > Ports** lists every port your containers publish on the server, stopped containers included, with a search that tells you whether a port is free. For a VPN container it also shows the containers that use its network.

### Changed

- **Memory watch** has a new action, **Warn then restart**: a warning first, and a restart if memory is still above the limit after the same time again. Restart counts are kept when Constat restarts. Existing rules work as before.
- **Network map:** one card per network. Containers that use another container's network are drawn under it. Stopped containers are hidden until you ask for them, and there is a search and a switch for IP addresses.
- **Containers tab:** a **Check for updates** button sits next to **Update all**. A check by hand shows its results even when scheduled checks are off. The gear menu chooses which filter buttons show. Healthy and No Health are hidden by default, since the header already counts them.

### Fixed

- A memory watch limit with decimals, such as `1.5g`, was rounded down to whole gigabytes.
- Right after an update, the Containers tab could show the old state for up to 13 seconds.

## v0.11.0

Constat can now update your containers: one at a time, several at once, or on a schedule. Nothing is updated until you click Update or turn on automatic updates.

### Highlights

- Update a container from the Web UI. If the new version does not work, the previous one is put back.
- Update several containers at once, or on a schedule.
- When Constat updates a VPN container, it reconnects the containers that run through it.
- Optional: Unraid's Docker page shows containers updated by Constat as up to date.
- Volume cleanup never removes volumes that have a name.

### New: Container updates

**Update button.** An outdated container has an **Update** button. Constat downloads the new image while the container keeps running and creates a new container with the same settings, networks and volumes. It stops the old container before it starts the new one, so the two never run at the same time. When the new one passes its healthcheck, or stays up for 20 seconds if it has none, the old one is removed. If the new one does not work, the old one is put back.

**Containers that share a network.** Apps that use another container's network, such as apps behind a VPN container, are connected again after that container is updated. The dialog lists them before you start. If ContainerNetwork AutoFix looks after that container, Constat leaves the job to it.

**Update all.** Choose among all outdated containers and update them one at a time. If one fails, the rest continue. **Stop after this one** ends the run after the current container.

**Automatic updates.** Choose the time, the days and the containers: only the ones you select, or all except the ones you select. Stopped containers are skipped. So is a version that did not work last time, until there is a newer one. **Last run** shows what was updated, what was skipped and why.

**Remove the old image.** Turn on **Remove the old image** to delete the image a container used before, once its update has worked. Without it, old images stay until the image cleanup removes them. An image that another container still uses is kept.

**One message per update.** Discord and Gotify get one message when an update or a run of several is done.

**Docker Compose.** An updated container keeps the labels Compose uses, so `docker compose up` still recognizes it.

**Unraid's update status.** Unraid's Docker page only knows about updates it has done itself, and keeps saying **update ready** after an update from another tool. Turn on **Update Unraid's status** under **Tools > Image Updates**, and Constat corrects it after each update. A small helper container makes the change and is removed right away.

[Updating containers](docs/UPDATES.md) explains how it works and what Constat cannot update.

### Changed

- **Faster update check.** Four containers are checked at the same time, and an image used by several containers is looked up once. On a server with 70 containers the check takes about 15 seconds instead of a minute.
- **Volume cleanup keeps named volumes.** The scheduled cleanup and **Delete all unnamed** only remove unused volumes without a name, on every Docker version. You can still delete a named volume yourself. Before a bulk delete, the dialog lists what will be removed.
- **Container table:** a container without a newer image shows a quiet **Current** badge instead of a coloured one. Numbers no longer wrap, and Network and Disk I/O show one direction per line. The Groups view uses the same layout.

## v0.10.0

Sequences are rebuilt around stages, auto-restart is more predictable, and the Containers tab shows process memory and disk use. Existing sequences, memory rules and settings carry over without any changes on your side.

### Highlights

- Sequences start containers in stages and can react on their own when a critical container goes down.
- Run history and notifications for every sequence run.
- Memory column and memory watch can follow what the program itself uses.
- New Disk I/O column and chart.
- Image cleanup keeps local builds, recent images and anything on your keep list.

### New: Sequences in stages

**Stages instead of steps.** Containers in the same stage start together, and the next stage waits until they are ready. For each container you choose whether it is ready as soon as it has started or when its healthcheck passes, and you can add extra wait time. A sequence stops in reverse order, last stage first, and each container gets its own stop timeout. Your existing sequences are converted to stages the first time Constat starts, and a copy of the old file is kept as `sequences.json.v1.bak`.

**Edit in place.** The Sequences tab is a set of cards you edit directly: drag containers between stages, add a stage, change settings per container. Containers that are no longer installed are flagged.

**Critical containers.** Mark a container as critical and the stages after it are skipped when it fails to start. Containers marked **Runs anyway** start even then.

**Automatic reactions.** Choose what happens when a critical container goes down (stop the stages after it) and when it comes back up (restart them). A reaction that arrives while another run is busy waits in the queue instead of being dropped.

**Shared containers stay up.** When you stop a sequence, a container that another running sequence still uses is left running. The confirm dialog shows which ones, and lets you stop them anyway.

**Chains.** Start another sequence when this one is done, and choose what happens if a sequence in the chain fails: stop the chain, go on, or try again.

**Run queue.** Start, stop or restart a sequence while another runs, and it waits its turn.

**Run history.** **Recent runs** lists the last 20 runs of each sequence: who or what started it, how long it took, and what happened to each container.

**Notifications.** Get a Discord or Gotify message when a run fails, or after every run.

**Sequences in the Containers tab.** The Groups view can now show your sequences instead of your own groups, with totals, charts and start, stop and restart buttons per sequence.

### New: Process memory

The memory column now shows what the program itself uses. Hover it to see the rest: page cache, kernel memory and the total that `docker stats` shows. For torrent clients the total can be several times larger than what the program uses. The container chart shows the total as a faint dashed line behind it.

Each memory watch rule can now measure process memory or the total. Existing rules keep measuring the total, so nothing changes until you edit them. New rules measure process memory.

### New: Disk I/O

A Disk I/O column shows how much each container reads and writes, and the detail panel has a disk chart. It counts what the container does on its own storage: appdata, pools and its image. On Unraid, files read or written through `/mnt/user` are handled by the host and are not counted per container.

### Improved: Image cleanup

The scheduled cleanup and **Delete all unused** now keep:

- images that match a keep list you set under **Tools > Cleanup** (for example `myapp`, `*:dev` or `ghcr.io/me/*`),
- images with the label `constat.keep=true`,
- images built on this machine, which cannot be downloaded again,
- images newer than an age limit (3 days by default).

The list of unused images shows why each kept image was kept. Deleting a single image still works for any image.

### Improved: Auto-restart

- **Cooldown is respected.** A container that turns unhealthy again during the cooldown is restarted when the cooldown is over, if it is still unhealthy.
- **A limit that stops.** After the set number of restarts without recovery, Constat stops the container, marks it in the table and sends a message to Discord and Gotify. Set the limit to 0 to keep trying without end.
- **A fresh start after recovery.** The count starts over once the container has stayed healthy for a full cooldown.

### Changed

- **Text size** under **Config > Display**: Compact, Default, Large or Larger, saved per browser.
- **Search by label:** type `label:heal` in the search field to see the containers that have a label with `heal` in its name, like `docker ps --filter label=heal` (#2).
- **The default time zone is UTC** instead of Europe/Oslo. Unraid passes your own time zone to the container; with plain Docker, set `TZ`, for example `TZ=Europe/Berlin`.
- **Support Constat:** a Support project link under the version opens a section at the bottom of **Config** with GitHub Sponsors and Ko-fi.
- **Header:** shows the Constat app icon. The permanent Live badge is gone; instead a Reconnecting notice appears when the live connection to Constat drops.

### Fixed

- **Unhealthy containers are restarted once.** Two parts of Constat could both restart the same container, sometimes stopping it right after the other part had restarted it.
- **`MAX_RESTARTS=0` means no limit,** as the config file says. It used to count as 3.
- **Containers in `EXCLUDE_CONTAINERS` are no longer restarted,** and a custom `RESTART_LABEL` in `constat.conf` is used.
- **The unused-images cleanup no longer removes images that are still needed.** Images built on the host could be removed while a container still ran an older copy of them.
- **Gotify on your local network works for every message.** The Gotify test button, and messages sent by the Web UI part of Constat, were refused when the Gotify server had a local address.
- **Leftover temporary files** from interrupted saves are removed when Constat starts.

### Security

- Built on Alpine 3.25, and system packages are updated when the image is built. This picks up the current OpenSSL fixes that security scanners flag in v0.9.22.
- Built with Go 1.27.5, which fixes a crash in Go's HTTP server and several ways a crafted request could make it use too much memory or CPU.

## v0.9.22

Security maintenance.

### Changed

- **Built on current, supported versions.** Constat now builds with Go 1.27 instead of Go 1.25, which no longer receives security fixes, and runs on Alpine 3.24 instead of Alpine 3.21, which reached end of life on 2026-11-01. This picks up fixes for known issues in Go's TLS certificate checks and HTTP handling. The Docker client library is updated to v28.5.2 and `golang.org/x/crypto` to v0.58.0.

## v0.9.21

Follow-up to v0.9.20.

### Changed

- **TRUSTED_PROXIES accepts CIDR ranges** (e.g. `192.168.0.0/24`) alongside literal IPs. Useful for reverse-proxy deployments where the proxy runs on a Docker bridge with dynamic container IPs — one CIDR covers every container instead of listing each one.
- **Wait-healthy honors Docker container state, not wallclock.** Previously a slow-starting container could fall past the wait timeout while still progressing toward healthy; now the timer pauses when Docker reports the container is actively transitioning.

## v0.9.20

Sequence auto-restart and brute-force protection on login.

### New: auto-trigger on Required containers

Sequences can now react automatically when a Required container goes down or comes back up. Edit a sequence and pick what should happen:

- **When down → Stop steps after it.** Useful when the steps after it can't do anything without it (for example *arr apps after Plex). The wait time before stopping is configurable per sequence (0 to 300 seconds, defaults to 30) — set it to 0 for tightly-coupled dependencies like a database, or higher for containers that briefly restart for benign reasons.
- **When up → Restart steps after it.** Useful when the steps share a mount or folder with the Required container (rclone, mergerfs) and need a fresh start. Respects the Required step's Wait healthy and Delay settings whether the restart was triggered by constat's auto-restart, your nightly backup script, the Restart button, or a manual start.

The Sequences tab now shows a live progress view inline with the sequence row while a cascade runs — including a countdown for the Required step's Delay so you can see exactly what's happening.

### New: Skip required flag on steps

Mark a step **Skip required** if it comes after a Required step in run order but doesn't actually depend on it. Example: `qBittorrent (Required) → Plex (Skip required) → Radarr`. If qBit fails, Plex still starts; Radarr is skipped because it depends on the broken Required chain. Skip required is only available when an earlier step is Required — there's nothing to skip otherwise.

### New: Sequence events in the events feed

Every sequence run now appears in the Events tab as one expandable group: started → step started → step done → step done → completed. Filter by "Sequence" in the type dropdown to see only sequence-related events.

### Improved: Sequences view rebuilt as a table

The Sequences tab now mirrors the Groups view: each sequence is a row with health, CPU, RAM, networks, and network I/O columns. Expand to see per-step details and an aggregated CPU/RAM chart for the sequence over time.

### Security: brute-force protection on login

The login, setup, and change-password endpoints now reject more than 5 attempts per minute from the same IP. Passwords longer than 72 bytes are rejected outright (the underlying bcrypt library silently truncates beyond 72, which was a subtle length-oracle side-channel). Passphrases of 16 or more characters skip the "must contain 2 of upper/lower/digit/symbol" rule — a long unique passphrase has more entropy than a short complex password.

### Settings: configurable auto-restart for sequence triggers

The Auto-restart settings (Max restarts, Restart cooldown) that previously only affected the per-container auto-restart label now also drive how aggressively the sequence auto-trigger fires. Tune them in Settings → Auto-restart.

---

## v0.9.19

Memory-leak fix. Constat kept a ring-buffer + aggregated-history + averages entry for every container name it ever saw, forever — including transient one-shots (`docker run` without `--name` → auto-generated names like `admiring_hofstadter`, `angry_dirac`). On prod systems that ran many one-shots over time, 60%+ of in-memory stats was phantoms. Observed: 232 MiB vs 123 MiB between a prod instance (151 tracked names, 93 phantoms) and a dev instance on the same Docker daemon.

### Fixed

- **Phantom-container accumulation in stats history.** Added three cleanup mechanisms:
  1. **`destroy` event handler** — when Docker emits `destroy` for a container (explicit `docker rm` or `--rm` auto-cleanup), the event stream now calls `StatsCollector.RemoveContainer(name)` which drops the entry from `history`, `aggregated`, `averages`, `latest`, `meta`, `status`, `prevNet`, `streams`, and reverse-maps `idToName`. Previously `destroy` was silently ignored.
  2. **Startup prune** — 30 s after boot (once `syncStreams` has populated current-state), `StatsCollector.PruneStale` runs one pass against `docker ps -a` and removes any tracked name Docker no longer knows about. Flushes accumulated backlog from prior versions. 30 s delay avoids racing against the initial stream-setup loop.
  3. **Hourly safety-net scan** — same `PruneStale` runs every hour thereafter to catch destroys that the event stream missed (reconnect gaps, Docker daemon restarts, constat-startup windows).
- History is keyed by container name, not ID — stats for your real containers survive Unraid Force Update / image upgrades / ID changes intact. The cleanup only removes names that Docker itself has forgotten about.

### Notes

- No config knobs. Keeping stats for containers Docker no longer knows about was a bug, not a feature.
- Logs `StatsCleanup: pruned N stale container(s) from stats history` on every non-zero prune so you can see it working.
- Expect a one-time RAM drop on first boot after upgrade: prod will go from ~230 MiB to ~125 MiB within the first minute. Steady state from then on.

## v0.9.18

Fleet-drift closeout release. No new features, no breaking changes — closes the five security-baseline traps (T76, T77, T79, T80, H4) that the vpn-gateway v1.4.0 5-agent review surfaced across the hardened fleet.

### Security

- **T76 — raw `err.Error()` no longer leaks from API responses.** Go's stdlib error strings include file paths, JSON offsets, and field names — useful as a structure oracle for authenticated attackers poking at the API. Every container-action / registry / webhook / Gotify / logs / auth-apply handler in `handlers.go` now logs the raw error server-side via `log.Printf(...)` and returns a generic implementation-free message (`"Failed to start container"`, `"Failed to reach Gotify"`, etc.). Registry-login now returns a plain `"connection failed"` / `"token endpoint unreachable"` when the registry is unreachable (no more DNS/TLS/syscall detail surfaced to the client via `fmt.Errorf("...: %w", err)` wrapping). Exceptions — validator paths with user-facing messages (`netsec.ParseTrustedProxies`, `auth.ValidateConfig`, `sequences.Create/Update/Delete/Start`) are marked with inline `// T76 exception` comments and continue to surface their safe domain strings.
- **T77 — env-lock reject-on-no-change closed.** When `TRUSTED_NETWORKS` or `TRUSTED_PROXIES` are pinned by env var, `initAuth` does NOT persist the env-locked value back to disk, so on-disk and effective legitimately diverge. The previous check `submitted != effective → 403` rejected every partial PUT (any Settings save that didn't touch Trusted Networks/Proxies) forever once env-lock was set — because the UI round-trips whatever the GET returned, and a partial-merge pulls the disk value. Fixed by accepting submissions where the value matches EITHER the effective env-value OR the existing on-disk value. Only actual changes away from both are blocked.
- **T79 — UI save flows now redirect to `/login` on 401.** Session expiry mid-edit previously showed a generic "Failed to save" toast with no guidance — user would reload, lose their changes, and *then* see the login page. The existing CSRF fetch wrapper is extended to also handle 401 centrally so every PUT / POST / DELETE to an auth-gated endpoint inherits the redirect without per-call boilerplate. (Already landed on master in commit 7edbd84, shipped here.)
- **T80 — client-side password-complexity parity on `changePassword()`.** The server enforces ≥10 chars + ≥2 of {upper, lower, digit, symbol}. UI now mirrors the rule via a `pwComplexityError(pw)` helper called before POST, so users get immediate in-form feedback instead of an error toast after a round-trip. Server-side validation stays the trust boundary and re-validates unconditionally.
- **H4 — `handleUpdateConfig` serialized to close a lost-update race.** Two concurrent PUT `/api/config` calls could both `ReadConfig → mutate → WriteConfig` and the later write would clobber the earlier one — losing whichever field the first save touched but the second didn't (including webhook secrets re-preserved from `********`). New `configMu sync.Mutex` on the `App` struct serialises the whole read-modify-write cycle so one save completes before the next starts. Body read happens before lock acquisition so malformed bodies fail fast without blocking other saves.

Full baseline audit trail: `docs/security-implementation-baseline.md` T1–T80.

## v0.9.17

### ⚠️ Breaking changes

- **Authentication is now required.** First time you open the UI after upgrade you'll be redirected to a setup wizard to create an admin username + password. All existing config is preserved — only credentials are new. See the [Security section of the README](README.md#authentication) for the three auth modes and how to configure reverse-proxy deployments.

### Features (security hardening)

- **Forms / Basic / None authentication modes** — same model as Radarr/Sonarr. Forms (login page) is the default. Basic for browsers behind a reverse proxy that handles login separately. None disables auth entirely (requires typing `DISABLE` + password confirmation to prevent accidental lockout) and shows a persistent warning banner.
- **"Disabled for Trusted Networks"** — a subset of IPs/CIDRs can skip login. Default is all RFC1918 private networks + loopback (matches Radarr's behavior). Can be narrowed to a custom list (`192.168.0.0/24, 10.0.0.0/24`) so only specific subnets bypass auth — useful if you want your home VLAN and WireGuard tunnel trusted but not every random device on another VLAN.
- **Session persistence across container restarts** — once logged in, your session survives container updates and reboots within the 30-day TTL (configurable). Sessions are stored to `/config/sessions.json` (mode 0600) and reloaded on startup, dropping expired entries.
- **Password change in Settings → Security** — old password verified before rotation; other sessions on other browsers are invalidated on success; current browser gets a fresh session cookie automatically so you stay logged in.
- **API key for scripts and Homepage widgets** — single key per instance, visible in Settings → Security. Send as `X-Api-Key` header (preferred) or `?apikey=` query parameter. Regenerate button with confirmation if you need to rotate.
- **CSRF protection** via double-submit cookie pattern. Prevents malicious websites from tricking your browser into making authenticated requests to Constat. Valid API-key requests bypass CSRF (programmatic callers aren't browser-driven). HTML forms (/login, /setup, /logout) include a hidden `csrf_token` field; AJAX fetches include the header automatically via a global fetch wrapper.
- **Security headers** on every response: `X-Frame-Options: DENY` (clickjacking defense), `X-Content-Type-Options: nosniff` (MIME sniffing defense), `Referrer-Policy: same-origin` (URL leakage in cross-origin navigations).
- **SSRF protection on all outbound HTTP** — every webhook test, Gotify ping, registry auth probe, and notification call runs through a shared client that rejects destinations in RFC1918, link-local, IPv6 ULA, loopback, cloud metadata, carrier-grade NAT, and documentation ranges. Per-request IP revalidation defeats DNS rebinding. Explicit `Proxy: nil` prevents `HTTP_PROXY` env var from routing around the check. `DisableKeepAlives: true` prevents IP pinning across requests.
- **Sensitive data redaction in responses:**
  - Environment variable names containing `KEY`, `APIKEY`, `TOKEN`, `PASSWORD`, `PASSWD`, `PASS`, `SECRET`, `CREDENTIAL`, `CREDENTIALS`, `AUTH`, `COOKIE`, `SALT`, `HASH`, `BEARER`, `SIGNATURE`, `DSN`, `WEBHOOK`, or `PRIVATE` are redacted as `[REDACTED]` in `/api/containers/{id}/config`. Whole-token matching (splitting on underscore) prevents false positives on names like `MONKEY_BUSINESS` or `KEEPALIVE_INTERVAL`.
  - Registry credentials never returned by `/api/registry`; only masked username + host.
- **Public `/api/health` endpoint** returns `{"ok":true}` without auth so Docker healthchecks, Uptime Kuma probes, and Homepage connectivity checks work regardless of auth mode.
- **Reverse-proxy aware Secure-flag** — both session and CSRF cookies set the Secure flag correctly when Constat runs behind SWAG/nginx with TLS termination, not just on direct-TLS deployments. Requires configuring `TRUSTED_PROXIES` with the proxy's IP.
- **Live-reload of auth config** — changing Authentication, Authentication Required, Trusted Networks, Trusted Proxies, or Session TTL takes effect immediately on Save; no container restart needed. Password-confirm required when disabling auth entirely.

### Internal

- New `internal/auth` package (~900 LOC incl. tests): Store with bcrypt-hashed credentials (cost 12), in-memory session map with disk persistence, API-key verification via `crypto/subtle.ConstantTimeCompare`, pluggable auth modes, middleware chain, CSRF with both header and form-field support.
- New `internal/netsec` package (~500 LOC incl. tests): `IsBlockedIP` for SSRF, `IsLocalAddress` for local-bypass, `ParseTrustedNetworks` with minimum CIDR prefix enforcement (rejects `/0` and other catastrophically-wide masks), `NewSafeHTTPClient` with pre-dial IP validation, `ValidateURL` for save-time checks, right-most-non-trusted `X-Forwarded-For` parsing that defeats the classic spoofed-leftmost CSRF-pivot attack.
- 80+ tests covering auth modes, CSRF, SSRF, trusted-proxy scenarios, timing-equalized password comparison, session expiry, session cap eviction, race safety under `-race`.

### Deployment guidance for external exposure

Constat does not include rate-limiting or a dedicated audit log — those are delegated to the reverse-proxy layer. If you expose Constat beyond your LAN:
- Use a reverse proxy (SWAG, Traefik, nginx) with `fail2ban` or `CrowdSec` for brute-force protection
- Set `AUTHENTICATION_REQUIRED="enabled"` to require login from every IP
- Configure `TRUSTED_PROXIES` with your reverse proxy's IP so `X-Forwarded-For` client-IP detection and `X-Forwarded-Proto` Secure-flag work correctly
- Consider Authelia or Cloudflare Access for 2FA/SSO in front

### Migration

No manual migration needed. On first access after the upgrade:

1. You'll be redirected to `/setup`
2. Create an admin username and password (min 10 chars, at least 2 of: uppercase, lowercase, digit, symbol)
3. Continue to the app normally — your existing configuration, Memory Watch rules, sequences, and registry credentials are all preserved

Existing scripts or Homepage widgets calling the API:
- From a LAN IP (RFC1918 private) → no change, local-bypass covers them
- From an external IP or when `AUTHENTICATION_REQUIRED="enabled"` → send `X-Api-Key: <key>` header, with the key from Settings → Security

## v0.9.16

### Improved

- **Mobile view — update indicator** — Containers with available updates now show an orange container name in mobile view, with an "Outdated" badge in the expanded detail. Uses the same update check data as desktop view. No layout shift.

## v0.9.15

### Features
- **Private registry login** — Update checks now work for images on private container registries (sponsor-gated GHCR packages, private organization images, paid Docker Hub accounts). Add credentials under **Tools → Image Updates → Private registry login**. Credentials are verified against the registry's `/v2/` endpoint with bearer-token challenge handling before saving, stored in the standard Docker config format (`/config/.docker/config.json`, permissions 600), and are never returned via the API or written to logs. If an authenticated request is rejected for an image that is actually publicly pullable (GHCR behavior when the token owner lacks explicit access to a public package), Constat automatically retries anonymously so logging in never breaks checks for other images on the same host.
- **Token creation guide in UI** — The Private registry login form includes an inline, always-visible guide with a direct link to `github.com/settings/tokens/new` and a warning that only the `read:packages` scope should be enabled. Docker Hub alternative is also covered.
- **Progress indicator during update checks** — The Check Now button now shows `Checking 42/57` live with the name of the container currently being processed, so you can see what is happening during the 1–2 minute full run instead of a static spinner.
- **Calmer update-check taxonomy** — Replaced the binary "up to date / error" classification with five distinct, non-alarming states: **Outdated** (yellow, actionable), **Up to date** (green), **Local** (locally built, grey), **No access** (registry requires login, grey), and a neutral dash for rare edge cases (pinned digests, tagless locals, transient registry errors). Summary row in the Image Updates panel no longer uses the word "errors" for local builds and hides zero-count categories. Update-column sort order now puts most-actionable states first.

### Breaking changes
- **regctl removed from the image** — Update checks now go through the Docker daemon's `/distribution/{ref}/json` endpoint (`client.DistributionInspect`) instead of spawning `regctl` as a subprocess for each container. The image is ~38 MB smaller, update checks are faster, and there are no more `signal: killed` errors when a registry is slow. No user action required — the new path is strictly better. If you were reading `update-status.json` directly for the `Error` field, a few error strings have changed wording (e.g. `registry check timed out` → the daemon's own `context deadline exceeded`).

### Performance
- **No more 1-second rate limit between containers** — The previous sleep existed to throttle the regctl subprocess. Now that Constat goes through the Docker daemon directly (which queues and serializes registry calls internally), the sleep has been removed. A full update check of 57 containers is roughly 57 seconds faster per run.
- **Registry auths snapshot once per run** — Configured credentials are now loaded once at the start of each check run instead of re-reading `/config/.docker/config.json` for every container. For a 57-container run this drops 57 disk reads down to 1.

### Internal
- **`DELETE /api/registry` now takes `host` as a query parameter** instead of a path wildcard. Go's ServeMux single-segment wildcard cannot match Docker Hub's canonical key (`https://index.docker.io/v1/`) which contains slashes.
- **`RegistryStore.Save()` validates host format** against a regex (with an explicit pass-through for the Docker Hub sentinel key) so callers can't write garbage keys if they bypass the Verify/login path.
- **Frontend race fix:** `/api/updates` poll responses are now ignored if a newer sequence number has already been applied. Previously, out-of-order responses from overlapping in-flight requests could flip `updateChecking` back to `true` after the check completed, leaving the UI stuck on "Checking...".
- **README:** Added sections documenting the Tools tab, Image Update Checks, and Private registry login with a step-by-step token creation guide.

## v0.9.14

### Bug fixes
- **Update checker exclude list ignored** — Containers added to the Tools → Image Cleanup exclude list still appeared under "Updates available" or "Errors" because the cached results from earlier checks were never cleaned up. Now excluded containers are filtered out at the API layer (immediate effect after saving config) and also pruned from the result map on every check run.
- **Exclude takes effect immediately on save** — `saveConfig` now triggers a fresh `/api/updates` fetch right after a successful save, so newly-added exclusions disappear from the UI without waiting for the next 60s poll.
- **"Last check" timestamp frozen** — The "Last check: X ago" label only re-rendered when the underlying value changed, so the relative time appeared stuck even though polling kept running in the background. Now ticks live every second alongside other timer-driven UI.
- **`signal: killed` registry errors** — When a registry check exceeded the 30s timeout, `exec.CommandContext` killed regctl with SIGKILL and the cryptic `signal: killed` string was shown to the user. Now reported as `registry check timed out (>30s)`.
- **Updates list does not refresh during a running check** — While `checking=true`, the frontend now polls `/api/updates` every 2s instead of 60s, so the up-to-date / updates / errors counts and the per-container badges trickle in live as regctl finishes each container. Polling falls back to the normal 60s cadence as soon as the check completes.
- **Stale image references after repo rename** — Containers whose `Config.Image` points at a repo name that no longer matches any local tag (e.g. user renamed the GHCR repo but the local image still carries the old tag) caused Docker's list API to return a bare `sha256:...` for `c.Image`. The previous tag-recovery code then picked the *local* RepoTag (the old, displaced repo name) and asked the registry about it — failing with `unauthorized` because the old repo no longer exists. Now the checker first calls `ContainerInspect` and prefers `Config.Image` (the container template's intent) when recovering a tagless `c.Image`, falling back to `RepoTags[0]` and finally the OCI title-label recovery.
- **Registry retry on missing-image errors** — As a second safety net, when the chosen image ref returns `unauthorized` / `manifest unknown` / `not found`, the checker now retries with whatever tag the local image actually carries. This catches edge cases where neither `Config.Image` nor `RepoTags[0]` initially produces a working ref.

## v0.9.13

### Bug fixes
- **Update checker failing on tagless images** — When a local image tag was displaced by a newer pull (common with rolling tags like hotio's `:release`), the Docker API returned `sha256:...` instead of the tag in the container list. Constat then tried to query `docker.io/library/sha256:...` via regctl and failed with `unauthorized`. Now reconstructs the full image reference from the OCI `org.opencontainers.image.title` label combined with the repo path from `RepoDigests`, so update checks work correctly even for tagless images. Falls back to a helpful error message ("repull `<repo>` with your desired tag") when reconstruction isn't possible.
- **Header toolbar shifts when values change** — CPU/RAM/NET stats in the top header had variable-width fields, so the entire toolbar shifted sideways whenever a number gained or lost digits (e.g. `0 B/s` → `12.3 MB/s`). Fixed with `font-variant-numeric: tabular-nums` globally on stat numbers plus per-type `min-width` + right-align on the header resource pills.

## v0.9.12

### Bug fixes
- **Gotify settings autofill** — Browser password managers no longer autofill the Gotify URL and token fields in Config (added `autocomplete="one-time-code"`). Also applied to the Discord webhook field.

### Improvements
- **Version single source of truth** — Version is now defined once in the Dockerfile `ARG VERSION` and injected into the Go binary at build time (`-ldflags -X main.Version=...`) and into `constat.sh` via the `CONSTAT_VERSION` environment variable. CI overrides it automatically from the git tag on release builds.
- **Healthcheck suggestions** — Added verified suggestion for `drazzilb08/daps`.

## v0.9.11

### Features
- **Gotify push notifications** — Optional Gotify support alongside Discord. One app token with configurable priority values per severity level (critical/warning/info). Includes test button in settings UI and markdown formatting in messages
- **Network parent down detection** — Containers using `container:X` network mode now show a warning triangle when their network parent is down. Red badge in the Networks column, Discord/Gotify notifications, and events in the Events tab. No restart of dependent containers (restarting doesn't help when the network parent is the problem)

### Bug fixes
- **Health tooltip width** — Tooltip no longer follows the narrow column width, now centers over the badge with proper sizing

### Improvements
- **Version sync** — Fixed Go web UI version (`0.9.8` → `0.9.11`) to match bash script and changelog

## v0.9.10

### Bug fixes
- **Stats freeze after container restart** — Fixed: per-container stats stream goroutine exited on restart (EOF) but never cleaned up, preventing syncStreams from starting a new stream. Stats (CPU/RAM/network) would freeze permanently for restarted containers.
- **Group view column misalignment** — Fixed: group header row was missing the Mem Watch column cell, causing all columns after Health to shift left (Update showed in Mem Watch, CPU in Restart, etc.).

## v0.9.9

### Features
- **Memory rule escalation** — Restart rules can now optionally stop a container after X restarts within a configurable time window (e.g. "stop after 3 restarts in 24h"). Configured per rule with `maxTriggers` and `maxWindow` fields.
- **Mem Watch column** — New sortable column in container table showing memory usage as percentage of rule limit with color coding: green (<75%), orange (75-90%), red (>90%). Shows countdown timer and trigger count during active restarts.
- **Real-time health, state, and uptime** — Health status, container state, and uptime now update via SSE every 3-10 seconds without page refresh. Powered by Docker inspect in syncStreams.
- **Health column badges** — New "Checking" badge (yellow) when health check is pending. "Stopped: health" and "Stopped: mem" badges (red) when container was stopped by escalation. Badges persist across UI refresh and Constat restarts.
- **Memory event badges** — Events tab shows "mem restart" (red) and "mem warn" (orange) badges that are distinct from manual restarts. Memory detail visible on group header without expanding.
- **Unhealthy recheck** — Periodic recheck of unhealthy containers that missed their restart due to cooldown. Ensures restart eventually happens when cooldown expires.
- **Memory trigger counter** — Live display of restart count vs max (e.g. "1/3 restarts") in both expanded memory watch view and Mem Watch column.

### Improvements
- **Rename notify → warn** — Memory watch action "notify" renamed to "warn" throughout config, UI, logs, and Discord. Legacy "notify" auto-normalizes to "warn" for backward compatibility.
- **Health auto-restart redesign** — Cooldown is now minimum time between restarts (not a batch window). After max restarts without sustained recovery, container is stopped with Discord notification. Recovery requires staying healthy for at least the cooldown period.
- **Event ordering** — Expanded events sorted chronologically with logical tiebreaker (memory trigger → restarted → healthy). Redundant "started" event filtered when "restarted" exists.
- **Config hints** — Auto-restart settings (cooldown, max restarts, restart label) now have explanatory text in Config tab.
- **Update badge** — "Update" renamed to "Outdated" for clarity.
- **Update check refresh** — Tools → Updates "last check" time now auto-refreshes every 60s without page reload.
- **Group border** — Expanded event group left border brightened for better visibility.
- **No HC tooltip** — Shortened to "expand container for suggestion" instead of showing full healthcheck command in tooltip.
- **Memory watch forms** — Labeled fields (Limit, Action, Duration, Max restarts, Period), contextual descriptions that change when switching warn/restart, auto-formatting of inputs (duration in seconds, period in hours).

### Bug fixes
- **Health restart counter** — Fixed: counter no longer resets on every container start event (was breaking cooldown and max restarts). Counter only resets on sustained healthy recovery or escalation stop.
- **Separate memory cooldown** — Memory restarts use independent counters from health auto-restart. Memory restarts have no artificial limit — the duration threshold provides natural rate-limiting.
- **Docker state suppression removed** — Memory-triggered restarts no longer suppress Docker state events. All events logged normally; UI grouping and badges handle presentation.
- **Status persistence** — Container escalation status (stopped-health, stopped-mem) persisted to /config/container_status.json, survives Constat restarts and UI refreshes.

## v0.9.8

### Features
- **Image update checker** — Detect available Docker image updates via registry digest comparison using regctl. Periodic checks (configurable: 6h/12h/24h), manual "Check Now" button, per-container exclude list. No images are pulled — only manifests are checked.
- **Update badges** — New "Update" column in container table showing Up to date (green), Update (orange), Local, or Pinned status with informative tooltips.
- **Updates filter** — Orange filter badge showing count of containers with available updates. Click to filter the container list.
- **Update notifications** — Discord notifications via maintenance webhook for newly discovered updates (no duplicate alerts).

### Improvements
- **Health badges** — "No Check" renamed to "No Health" in filters, "No HC" in table with hoverable tooltip showing suggested healthcheck command. Stopped containers show empty health cell.
- **Group visual separation** — Spacer rows between groups, colored left border per group (auto-assigned), containers listed before detail panel for clearer visual hierarchy.
- **Group sorting** — Column headers in group view are now sortable, sorting containers within each group independently.
- **Group reordering** — Move groups up/down in Manage Groups modal with arrow buttons.
- **Event detail** — Memory watch "exceeded limit by X" now correctly calculates difference across mixed units (MiB/GiB).
- **Uptime sorting** — Stopped containers sort last regardless of sort direction.
- **Sortable Update column** — Click to sort by update status (updates first).

### Bug fixes
- **Alpine expression errors** — Fixed `sequenceList` → `sequences` rename, `formatUptime` → `c.uptime` in group view.
- **updateSummary collision** — Renamed to `updateCheckSummary` to avoid conflict with existing method.
- **Missing closing tag** — Fixed broken `<td>` in group detail panel.
- **Update checker** — Stale results cleaned up for removed containers, digest-pinned images skipped, platform-specific digest comparison (not manifest list), context cancellation in check loop, Discord notifications only for new updates.

## v0.9.7

### Features
- **Container groups** — Create user-defined groups (e.g. "Media Stack", "Network") via Manage Groups modal. Groups display aggregated CPU, RAM, and network stats with sparklines. Containers can belong to multiple groups.
- **Group expanded view** — Click a group header to expand members and open an aggregated chart. Toggle individual container overlays with color-coded pills (up to 8 members). Same chart controls as container view (CPU/RAM toggle, 1h/6h/24h/3d/7d range, hover tooltip with per-member values).
- **Group actions** — Stop All, Restart All, Start All buttons with custom confirm dialogs. Buttons shown contextually based on group state.
- **Maintenance webhook** — New `DISCORD_WEBHOOK_MAINTENANCE` for cleanup notifications (image/volume prune). Falls back to health webhook if empty. Separates maintenance from health concerns.
- **Event detail inline** — Memory watch events (notify, recovered, blocked) now show context inline: "exceeded limit for 31s (11.88 GiB / 10.00 GiB)". Multi-line details (crash logs) shown as hover tooltip.
- **Version display** — Version number and "Built by ProphetSe7en" shown in header, dynamically fetched from backend.

### Improvements
- **Shared network detection** — Containers using `container:X` network mode show "(shared)" label on network I/O stats. Group and header totals exclude shared containers to prevent double-counting.
- **Consistent network colors** — Upload (green) and download (orange) arrow colors unified across all views.
- **Group header info** — Running count in green, healthy/unhealthy/no check/stopped counts in expanded view pills.
- **Delete group UX** — Delete button (x) directly in group list view, custom confirm dialog instead of browser prompt.
- **Badge alignment** — Fixed-width event badges for consistent column alignment in event log.

### Bug fixes
- **Group sparkline CPU scaling** — Dynamic max for groups where total CPU exceeds 100%.
- **Chart X-axis** — Timestamp-based spacing in group charts (consistent with container charts).
- **File permissions** — Categories config uses 0664 (consistent with other config files).

## v0.9.6

### Features
- **Memory watch hot-reload** — Changing thresholds, actions, or adding/removing rules takes effect immediately without container restart. Timers are preserved for unchanged rules.
- **Cleanup Discord notifications** — Scheduled cleanup, manual image prune, and manual volume prune now send Discord notifications via the health webhook with summary of what was removed.

### Bug fixes
- **Version in Discord footer** — Was hardcoded as v0.6.0, now shows correct version in all Discord notifications.
- **Memory watch unit inconsistency** — Thresholds displayed as "512m"/"1.5g" while actual usage showed "512 MiB"/"1.5 GiB". Both now use consistent MiB/GiB format.

## v0.9.5

### Improvements
- **Unified Cleanup section** — Merged Image Cleanup and Volume Cleanup into single "Cleanup" section under Tools
- **Scheduled volume prune** — Three individual toggles (orphan images, unused images, unused volumes) replace old Mode dropdown — all default off for safe opt-in
- **Consistent layout** — Images and Volumes subsections use identical card styling, font sizes, and spacing
- Migration from legacy `IMAGE_CLEANUP_MODE` to new toggles (existing configs auto-migrate)

## v0.9.4

### Features
- **Tools tab** — New tab between Network and Config for operational tools
- **Volume Cleanup** — List, inspect, and delete unused Docker volumes with mountpoint display and container tracking
- **Compact memory watch** — Rules grouped by container with inline progress bars, collapsible section, color-coded actions (notify=yellow, restart=red)

### Improvements
- **Sticky save bar** — Config/Tools save button stays visible at bottom of viewport
- **Reorganized Config** — Memory Watch and Image Cleanup moved to Tools tab. Config now has 4 pure settings sections (Discord, Behavior, Display, Auto-Restart)
- **Font readability** — Bumped font sizes across cleanup sections (10-11px → 12-13px), replaced #6e7681 with #8b949e globally
- **Consistent delete buttons** — Red "Delete" buttons in first column position across all cleanup lists, renamed from "Remove" for consistency with "Delete all"
- **Section descriptions** — Prominent 13px descriptions for Memory Watch, Image Cleanup, and Volume Cleanup

### Bug fixes
- **Unused image prune** — Fixed "Delete all unused" doing nothing. Docker API needs `dangling=false` filter to prune tagged unused images
- **Dry run label** — Clarified that dry run only applies to scheduled cleanup, not manual buttons
- **CPU avg overflow** — Docker occasionally reports bogus CPU deltas, causing avg values in the millions. Now clamped to sane range and corrupted averages auto-reset on load

### Security
- **Volume name validation** — Regex validation on volume delete endpoint
- **Nil pointer guard** — Bounds check on container Names slice in volume listing

## v0.9.2

### Improvements
- **Memory optimization** — Stats history uses two-tier storage: recent 24h at 30s intervals, older data aggregated to 5min intervals. Reduces RAM usage ~75% (509 MiB → ~130 MiB) and stats file size ~90% with no visible difference in charts
- **Compare bar visibility** — "Compare:" label and "+ Add" button now more visible (brighter text and blue dashed border)

## v0.9.1

### Bug fixes
- **Chart time scale distortion** — Live SSE data points (every 3s) caused chart to compress historical data into a tiny area. Fixed by using timestamp-based x-positioning instead of array-index spacing
- **Compare chart not updating live** — Compare overlay now correctly aligns with time-based main chart
- **Chart hover accuracy** — Tooltip snaps to nearest data point by timestamp (binary search) instead of linear index mapping

## v0.9.0

### Features
- **Mobile view** — Dedicated mobile UI with auto-detect (screen width <=768px) and manual toggle in header
- **Container cards** — Compact cards showing name, status, health badge, CPU%, RAM%, and uptime
- **Tap to expand** — Memory watch rules with progress bars, simplified CPU/RAM charts (1h-7d), action buttons (restart/stop/pause/start)
- **Sort and filter** — Sort by name, CPU, RAM, or health with ascending/descending toggle. Filter by status (all/running/unhealthy/stopped)
- **Resource summary** — Total CPU, RAM, and network I/O displayed in compact bar
- **Mobile events** — Simplified event timeline with grouped events and container filter
- **View persistence** — Mobile/desktop preference saved in localStorage

## v0.8.0

### Features
- **Scheduled image cleanup** — Daily scheduler (ImageCleaner goroutine) with configurable time, mode (dangling/all), and dry-run
- **Search improvements** — Clear button and multi-term OR search (space-separated)

### Bug fixes
- **Security hardening** — Shell injection prevention in config write, data race mutex on LastResult, timezone/name validation, strict time parsing

## v0.7.1

### Features
- **Search clear button** — Quick-clear search with X button
- **Multi-term OR search** — Space-separated terms match as OR conditions

## v0.7.0

### Features
- **Orphan image cleanup** — Config > Maintenance section for removing unused Docker images
- **Sticky table header** — Column headers stay visible when scrolling
- **Sequence action buttons** — Run/delete buttons in sequence cards
- **Image tag badge** — Shows image tag in container details
- **Port-aware healthcheck suggestions** — Auto-detects actual container ports for accurate healthcheck commands
- **Extra parameters panel** — View Docker extra parameters per container

## v0.6.0

### Features
- **Memory notifications** — Discord notifications for memory watch threshold events
- **Container icons** — Automatic icon detection from container labels
- **Pause/unpause** — Full container pause/unpause support with state indicators
- **Restart override toggle** — Clickable Yes/No in table to override auto-restart per container
- **Sparkline click-to-chart** — Click sparkline to jump directly to full chart
- **Event cleanup** — Crash context in events, improved event grouping
- **Network tab** — Swim lane topology with click-to-expand details and balanced grid layout
- **Sequences** — Multi-step container orchestration with dependency chains, emoji picker, searchable dropdown, and step delay

## v0.5.0

### Features
- **Log viewer** — Real-time log streaming with server-side timestamp extraction, ANSI escape stripping, and level detection (error/warn/info/debug)
- **Dozzle-inspired styling** — Color-coded left borders per log level, row striping
- **Memory watch multi-rule** — Multiple memory watch rules per container
- **Display toggles** — Show/hide stats columns and charts via config
- **Docker proxy support** — `DOCKER_HOST=tcp://dockerproxy:2375` support

## v0.4.0

### Features
- **Streaming stats** — Replaced polling with `docker stats` streaming goroutines via SSE (3s updates)
- **Network I/O** — Live upload/download rates per container
- **Webhook test** — Test Discord webhooks from Config tab
- **Sortable columns** — Sort by any column in container table
- **Sparklines** — Mini CPU/RAM graphs in each table row
- **Event grouping** — Rapid events grouped with expand/collapse

## v0.3.0

### Features
- **Charts** — CPU/RAM history graphs with selectable time range
- **Events tab** — Docker event history (start/stop/die/health changes)
- **Config editor** — Edit all settings from the browser
- **Discord notifications** — State changes and health events with colored embeds

## v0.2.0

### Features
- **Health monitoring** — Docker healthcheck status tracking
- **Auto-restart** — Label-gated restart for unhealthy containers with cooldown
- **Memory watch** — Per-container memory thresholds with notify or restart actions

## v0.1.0

### Features
- **Initial release** — Container list with live CPU/RAM stats, health badges, web UI on port 7890
