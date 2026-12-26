# Constat

![GitHub Release](https://img.shields.io/github/v/release/ProphetSe7en/constat?label=latest) ![GitHub last commit](https://img.shields.io/github/last-commit/ProphetSe7en/constat/main?label=last%20commit)

Watch your Docker containers from the browser: live stats, health, logs and events, with automatic restarts and notifications to Discord and Gotify.

Constat shows every container on the host with its CPU, memory, disk and network use. It restarts containers that turn unhealthy, warns you or restarts them when they use too much memory or CPU, and gives containers their network back when the VPN container they run through restarts. It tells you when a newer image is available and can update the container for you, Constat included. Sequences start and stop groups of containers in the right order, and can react on their own when a container they depend on goes down.

![Constat containers view](docs/images/containers.png)

## Features

### Containers

- **Live stats:** CPU, memory, disk read and write, and network for every container, updated every 3 seconds.
- **Memory that matches the app:** the memory column shows what the program itself uses. Hover it to see the full picture, including page cache and kernel memory, which is the number `docker stats` shows.
- **Health:** healthy, unhealthy or no healthcheck at a glance, with filters for each.
- **Search:** by name or image, or by label with `label:heal`.
- **Details per container:** image, ports, volumes, networks, environment variables and labels. Secrets in environment variables are hidden.
- **Charts:** CPU, memory and disk over 1 hour up to 7 days. Compare several containers in one chart.
- **Groups:** put containers in your own groups, or view them by sequence, with totals per group.
- **Start, stop and restart** from the table or the detail panel.
- **Mobile view:** a compact card layout for phones, switched on automatically on small screens.

![Detail panel with a 24-hour memory chart](docs/images/expandedview.png)

### Keeping containers running

- **Auto-restart:** containers with the label `constat.restart=true` are restarted when they turn unhealthy. If a container keeps failing, Constat stops it after the number of tries you set and sends you a message.
- **Memory and CPU watch:** a limit per container. When it stays above the limit for the time you choose, Constat warns you, restarts the container, or warns first and restarts if it does not come down.
- **Network Repair:** apps that use another container's network, such as apps behind a VPN container, get their network back when that container restarts or is replaced. Off by default.
- **Image updates:** see which containers have a newer image. Update one container, several at once, or let Constat do it on a schedule. If a new version does not start properly, the previous one is put back. Private registries are supported. Constat can update itself too.
- **Cleanup:** remove unused images and volumes on a schedule or by hand. A keep list, an age limit and the label `constat.keep=true` protect images you want to keep. Volumes with a name are never removed by the scheduled cleanup.
- **Healthcheck suggestions:** for common images without a healthcheck, Constat suggests one you can paste into the container settings.

### Sequences

- **Start in stages:** containers in the same stage start together. The next stage waits until they have started, or until their healthcheck passes.
- **Stop in reverse:** a sequence stops last stage first. A container that another running sequence still uses is left running.
- **Critical containers:** if a critical container fails to start, the stages after it are skipped.
- **Automatic reactions:** when a critical container goes down, Constat can stop the stages after it, and restart them when it comes back up.
- **Chains:** start another sequence when this one is done.
- **Run history and notifications:** every run, manual or automatic, is recorded with what happened to each container. Get a message when a run fails, or after every run.

![A sequence with three stages](docs/images/sequences.png)

### Logs, events, network and disks

- **Logs:** live logs for any container, colored by level.
- **Events:** starts, stops, crashes, health changes, memory and CPU warnings and sequence runs in one timeline.
- **Network:** a map of your Docker networks, the ports your containers use, and which containers depend on another container's network.
- **Disks:** read, write and how busy each disk in the server is, with history. On Unraid also the disk names, spin status and temperature.

### Notifications

- **Discord:** separate webhooks for state changes, health and maintenance, or one for everything.
- **Gotify:** with your own priority per type of message.

## Quick start

### Unraid

Search for **constat** in the Apps tab and click Install. The Web UI opens at `http://your-server:7890`.

### Docker

```bash
docker run -d \
  --name constat \
  --restart unless-stopped \
  -p 7890:7890 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /path/to/config:/config \
  -e TZ=Etc/UTC \
  ghcr.io/prophetse7en/constat:latest
```

### Docker Compose

```yaml
services:
  constat:
    image: ghcr.io/prophetse7en/constat:latest
    container_name: constat
    restart: unless-stopped
    ports:
      - "7890:7890"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ./constat-config:/config
    environment:
      - TZ=Etc/UTC
      - PUID=99
      - PGID=100
```

### First run

1. Open `http://your-host:7890`. The first visit takes you to a setup page where you create an admin account.
2. Your containers show up with live stats right away.
3. Click a container to see its details, charts and actions.
4. Add the label `constat.restart=true` to containers you want restarted when they turn unhealthy (see [Auto-restart](#auto-restart)).
5. Add your Discord webhooks or Gotify server under **Config**.

## Configuration

Most settings are in the **Config** and **Tools** tabs. They are stored in `/config/constat.conf`, a plain text file with every option explained. You can edit it by hand too; restart the container afterwards.

### Environment variables

| Variable | Default | What it does |
|---|---|---|
| `TZ` | `Etc/UTC` | Time zone for logs and notifications. |
| `PUID` / `PGID` | `99` / `100` | User and group that own the files in `/config`. |
| `UMASK` | `002` | Permissions for new files. |
| `DOCKER_HOST` | | Connect through a Docker socket proxy instead of the socket (see below). |
| `UI_ENABLED` | `true` | Set to `false` to run without the Web UI. |
| `TRUSTED_NETWORKS` | | Lock the trusted networks list. The field in the Web UI becomes read-only. |
| `TRUSTED_PROXIES` | | Lock the trusted proxies list, the same way. |

### Volumes and ports

| Path or port | What it is for |
|---|---|
| `/var/run/docker.sock` | The Docker socket. Required. |
| `/config` | Settings, login, sequences, stats history and registry logins. |
| `7890` | The Web UI. |

### Auto-restart

Constat only restarts containers that have the label `constat.restart=true`, so nothing restarts that you did not choose.

- **Docker run:** `--label=constat.restart=true`
- **Docker Compose:** `constat.restart: "true"` under `labels:`
- **Unraid:** `--label=constat.restart=true` in Extra Parameters

When a labeled container turns unhealthy, Constat restarts it and waits for the cooldown (5 minutes by default) before it tries again. After 3 failed tries it stops the container and sends a message, so a broken container does not restart forever. You can change both numbers under **Config > Auto-Restart**, and set the tries to 0 to keep trying without limit. The Restart switch in the table turns auto-restart off for one container without removing the label.

Containers without the label are still watched. You get the health messages, but Constat does not restart them.

### Memory watch

Add a rule under **Tools > Memory Watch**: a container, a limit (for example `4g`), how long it may stay above the limit, and what to do (warn, restart, or warn then restart). Rules can measure the memory the program uses, or the total including page cache and kernel memory. The total is what `docker stats` shows; it can grow large for torrent clients without the program using more memory.

A restart rule can be limited to a number of restarts in a time window, for example 3 in 24 hours. When it reaches that limit, Constat stops the container instead of restarting it again.

### CPU watch

Add a rule under **Tools > CPU Watch**, or from a container's detail panel: a container, a limit in cores (for example `0.9`), a time window, and what to do. One core is 100% in the CPU column. A program stuck in a loop often uses exactly one core, which is only a small share of a large server, so the limit is in cores and not in percent of the server. Constat uses the average over the window, so short bursts do not count. Restarts can be limited the same way as for memory watch.

### Image updates

Turn the checks on under **Tools > Image Updates** and choose how often they run. Containers with a newer image are marked **Outdated** in the table. The check only compares versions. Nothing is downloaded until you update a container or turn on automatic updates.

- **One container:** open it in the table and click **Update**.
- **Several at once:** click **Update all** and choose which ones.
- **On a schedule:** turn on **Automatic updates** and choose the time, the days and the containers. It is off by default.

Settings and volumes are kept. [Updating containers](docs/UPDATES.md) explains what happens during an update, what Constat cannot update, and how to make Unraid's Docker page show the right status.

Public images need no setup. For private images, add a login under **Private registry login**:

- **GHCR:** a [classic personal access token](https://github.com/settings/tokens/new) with only the `read:packages` scope.
- **Docker Hub:** an [access token](https://hub.docker.com/settings/security) with read-only access.

Logins are checked against the registry before they are saved, and stored in `/config/.docker/config.json`, the same file `docker login` writes. They are never shown again or sent back to the browser.

### Network Repair

Some containers use the network of another container, for example qBittorrent behind a VPN container. When that container restarts, or is replaced by Unraid, an update or Docker Compose, the others lose their network. Turn on **Repair automatically** under **Tools > Network Repair**, and Constat reconnects them once the container is healthy again. **Network > Network Repair** shows which containers depend on which, and has a **Repair now** button.

Constat does the same job as [ContainerNetwork AutoFix](https://github.com/ProphetSe7en/containernetwork-autofix). If CNAF looks after a container, Constat leaves it alone, so you can run both.

### Cleanup

Under **Tools > Cleanup** you can remove unused images and volumes by hand, or on a daily schedule. Start with dry-run on: it lists what would be removed without removing anything.

The scheduled run and **Delete all unused** never remove:

- images that match your keep list (for example `myapp`, `*:dev` or `ghcr.io/me/*`),
- images with the label `constat.keep=true`,
- images built on this machine, which cannot be downloaded again,
- images newer than the age limit (3 days by default).

Each kept image shows why it was kept.

Volumes work differently. The scheduled run and **Delete all unnamed** only remove unused volumes without a name. You can still delete a named volume yourself, one at a time.

### Docker socket proxy

To avoid mounting the socket, point Constat at a socket proxy:

```bash
-e DOCKER_HOST=tcp://dockerproxy:2375
```

The proxy must allow write access to start, stop, restart and update containers. With a read-only proxy Constat can only watch. Constat cannot update the proxy it connects through.

## Authentication

The first visit asks you to create an admin account. By default, devices on your local network skip the login page, and every other address must log in. For scripts and Homepage widgets there is an API key.

[Authentication and security](docs/AUTHENTICATION.md) explains the login modes, trusted networks, the API key, reverse proxies and how to reset a forgotten password.

## How it works

Constat runs two programs in one container. A small shell script follows Docker events and sends the state and health messages. A Go program serves the Web UI, collects the live stats and runs auto-restart, memory and CPU watch, Network Repair, sequences, update checks and cleanup.

For a few jobs Constat starts a short-lived helper container from its own image: to update itself, to correct Unraid's update status, and to read the disk names from Unraid. Each helper is removed when it is done, and helpers are not shown in the container list.

Disk read and write is what each container does on its own storage: appdata, pools and its image. On Unraid, files read or written through `/mnt/user` are handled by the host and are not counted per container.

Stats history is kept for 7 days and saved to `/config` every 5 minutes, so it survives a restart.

## Support

- **Discord:** [#prophetse7en-apps](https://discord.com/channels/492590071455940612/1486391669384417300) on the [TRaSH-Guides Discord](https://trash-guides.info/discord), under Community Apps.
- **Bugs and feature requests:** [GitHub issues](https://github.com/ProphetSe7en/constat/issues).
- **Security issues:** see [SECURITY.md](SECURITY.md).

## Acknowledgments

- **[Autoheal](https://github.com/willfarrell/docker-autoheal)** and **[Monocker](https://github.com/petersem/monocker):** the ideas behind restarting unhealthy containers and sending container messages to chat, which Constat combines in one app.

## Development

Constat is developed with active AI assistance (Claude, Anthropic) under human direction. Design decisions, code review, testing on a real Unraid and Docker setup, and releases are done by ProphetSe7en. Issues and pull requests are reviewed by a person.

To build the image yourself:

```bash
git clone https://github.com/ProphetSe7en/constat.git
cd constat
docker build -t constat:local .
```

## Sponsoring

Constat is free and open source. If you like it and want to support its development, you can sponsor it on [GitHub Sponsors](https://github.com/sponsors/ProphetSe7en) or [Ko-fi](https://ko-fi.com/prophetse7en), once or monthly. Thank you either way.

## License

[MIT](LICENSE)
