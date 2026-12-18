# Security Policy

## Supported versions

| Version | Security updates |
|---------|------------------|
| The latest release | Yes |
| Earlier releases | No, please upgrade |

## Reporting a vulnerability

**Please do not open a public GitHub issue for security bugs.** Even describing an attack path in public before a fix ships puts other users at risk.

### How to report

Use GitHub's private vulnerability reporting:
**[Report a vulnerability](https://github.com/ProphetSe7en/constat/security/advisories/new)**

This is the only channel. Reports stay private between you and the maintainer.

### What to include

- Constat version (shown in the Web UI, or from `GET /api/version`)
- Steps to reproduce. A request, its body and the expected and actual response is ideal.
- The impact: what data or access an attacker gets. Constat has access to the Docker socket, so an auth bypass is more serious than in a typical web app. Please be specific.
- When you would like the details to be published

### What to expect

- **A reply within 72 hours**, usually sooner. Constat has one maintainer, so this is best effort.
- **An assessment within 7 days:** whether the finding is accepted, how severe it is, and a plan for the fix and disclosure.
- **A fix within 14 days** for critical and high findings. Medium and low findings may wait for the next release.
- **Coordinated disclosure:** a fixed release ships first, then you are credited in the CHANGELOG and here, unless you prefer to stay anonymous. Please do not publish details before the fix ships.

## Security model

Constat manages Docker on the host. It reads the Docker socket, and it starts, stops, restarts and updates containers. That is far more access than a typical web app has:

- **The host:** you control the machine Constat runs on. Through the Docker socket, Constat effectively has root access.
- **The network:** port 7890 should not be reachable from the internet. Use a reverse proxy with TLS for access from outside.
- **The files:** `/config` should only be readable by the container's user (PUID and PGID). Constat does not protect against a hostile root user on the same host.

### What Constat does

- **Login:** the first visit asks you to create an admin account; there are no default credentials. Passwords are stored as bcrypt hashes. By default, devices on private networks skip the login page and every other address must log in. You can require login for everyone.
- **CSRF protection** on every request that changes something.
- **Security headers:** `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`.
- **Outgoing requests are checked:** registry lookups and Discord messages cannot be sent to addresses inside your network. Gotify often runs at home, so its server may have a local network address, but not loopback or link-local addresses.
- **Secrets stay on the server:** Discord webhooks, the Gotify token and registry logins are never sent back to the browser. Leaving a secret field empty when you save keeps the stored value.
- **File permissions:** `/config/auth.json`, `/config/constat.conf` and `/config/.docker/config.json` are readable only by the container's user, in folders only it can open.
- **Reverse proxies:** the `X-Forwarded-For` header is only trusted from a proxy you have listed.
- **Settings that can be locked:** `TRUSTED_NETWORKS` and `TRUSTED_PROXIES` can be set as environment variables, so they cannot be changed from the Web UI.
- **Turning login off** requires your password.

### What Constat does not do

- **Encrypt registry logins on disk.** They are stored like `docker login` stores them. Anyone who can read the files on the host can read them.
- **Limit login attempts.** Leave that to your reverse proxy.
- **Lock accounts** after failed logins, for the same reason.
- **Keep a log of admin actions.** Docker's own events and your reverse proxy's access log cover this.
- **Serve HTTPS.** It runs plain HTTP on port 7890. Use a reverse proxy for HTTPS.

## Checks on every change

Every push and pull request runs `go vet`, `go test -race` and `govulncheck`. Security fixes are listed in the [CHANGELOG](CHANGELOG.md).
