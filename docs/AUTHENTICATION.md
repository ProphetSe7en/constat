# Authentication and security

Constat can start, stop and restart every container on your host, so the Web UI is protected by a login. The model is the same as in Radarr and Sonarr.

## First run

The first visit takes you to a setup page:

1. Choose a username.
2. Choose a password of at least 10 characters, with at least two of: uppercase, lowercase, digit, symbol. A passphrase of 16 characters or more does not need the mix.
3. Confirm it. You are logged in and taken to the app.

## Two settings

Both are under **Config > Security**.

| Setting | Choices | What it decides |
|---|---|---|
| **Authentication** | Forms (default), Basic, None | How you log in. Forms shows a login page. Basic uses the browser's own login box, which suits a reverse proxy. None turns the login off; you have to confirm it, and a warning stays on screen. |
| **Authentication Required** | Disabled for Trusted Networks (default), Enabled | When you log in. The default lets devices on your local network in without a login. Enabled asks everyone, also on your own network. |

## Trusted networks

With **Disabled for Trusted Networks**, devices on these networks skip the login page.

- **Empty (default):** all private address ranges are trusted (`10.x`, `172.16.x` to `172.31.x`, `192.168.x`, link-local and IPv6 private addresses). That is convenient, but it also trusts every Docker container on the host.
- **Your own list:** only the addresses and ranges you enter, for example `192.168.1.0/24, 10.8.0.0/24` for your home network and a VPN. Containers on Docker networks then need to log in or use the API key.

`127.0.0.1` is always trusted, so the container's own healthcheck works.

To make the list impossible to change from the Web UI, set the `TRUSTED_NETWORKS` environment variable in the container settings instead. The field is then read-only, and only changing the variable and restarting changes it.

## API key

Scripts and Homepage widgets use the API key from **Config > Security**:

```bash
curl -H "X-Api-Key: <key>" http://your-host:7890/api/summary
```

`?apikey=<key>` in the address also works, but the header is better: addresses end up in logs and browser history.

**Regenerate API Key** makes a new key. The old one stops working at once, so update your scripts and widgets.

## Behind a reverse proxy

If Constat runs behind SWAG, Traefik, Nginx Proxy Manager or similar:

1. Add the proxy's address to **Trusted Proxies** (or the `TRUSTED_PROXIES` variable). A range such as `172.18.0.0/16` works too. Constat then sees the real address of the visitor and knows when the connection is HTTPS.
2. Choose **Forms** or **Basic**, whichever fits how your proxy handles logins.
3. If the proxy already asks for a login (Authelia, Authentik, Cloudflare Access) and you do not want to log in twice, you can choose **None**. Only do that when Constat cannot be reached without going through the proxy.

## What Constat protects

- **Login attempts are limited** to 5 per minute per address, for login, setup and password change.
- **Requests from other sites are blocked**, so a web page you visit cannot make your browser change settings in Constat.
- **Test buttons cannot be misused** to probe your network: webhook, Gotify and registry tests only go to public addresses.
- **Secrets in other containers stay hidden:** environment variables named like `*_KEY`, `*_TOKEN`, `*_PASSWORD` or `*_SECRET` are shown as `[REDACTED]` in the container details.
- **Sessions survive restarts** and last 30 days.
- **Passwords are stored hashed** (bcrypt) in `/config/auth.json`, never as plain text.

## Opening Constat to the internet

Constat is made for your own network. If you make it reachable from outside:

- put it behind a reverse proxy with HTTPS, and with fail2ban or CrowdSec in front,
- set **Authentication Required** to **Enabled**,
- consider Authelia, Authentik or Cloudflare Access for two-factor login.

## Things to keep in mind

- Access to the Docker socket is full control over every container. A socket proxy limits what Constat can do, at the cost of restarts if it is read-only.
- Registry logins are stored in `/config/.docker/config.json` with owner-only permissions, like `docker login` on the host. Treat your `/config` folder accordingly.
- **Forgot your password?** Delete `/config/auth.json` and restart the container. The setup page comes back; all other settings are kept.
