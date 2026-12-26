# Updating containers

Constat can replace a container with a new one on the newest image. You can do it by hand or on a schedule.

## Before you start

Turn on **Scheduled update checks** under **Tools > Image Updates**. Constat then looks for newer images and marks those containers **Outdated**.

Back up containers that keep important data. Constat can put the previous version back, but it cannot undo changes the new version already made to its own data, such as a database upgrade.

## Update one container

1. Open the container in the table and click **Update**.
2. Read the dialog. It lists other containers that will be offline for a moment because they use this container's network.
3. Click **Update**. You can close the dialog while it works.

## Update several containers

Click **Update all** above the table. It does not start right away: it opens a list of every outdated container, all ticked. Untick the ones you want to leave alone, for example Plex while someone is watching, or click **Clear** and tick only the ones you want. Then click **Update**. They are updated one at a time. If one fails, the rest continue.

**Stop after this one** finishes the current container and leaves the rest.

## Automatic updates

Turn on **Automatic updates** under **Tools > Image Updates**.

- **Time and days:** when to check and update.
- **Only these:** updates the containers you select.
- **All except these:** updates everything else, including containers you add later.
- **Update Constat itself too:** Constat is updated last, in either mode. Off unless ticked.

Stopped containers are skipped. So is a version that did not work last time, until there is a newer one. **Last run** shows what was updated and what was skipped.

Use only one tool for automatic updates. On Unraid, turn off the Auto Update plugin for the containers Constat looks after.

## What happens during an update

1. Constat downloads the new image while the container keeps running.
2. It creates the new container with the same settings, networks and volumes.
3. It stops the old container, and then starts the new one. The two never run at the same time.
4. It waits until the healthcheck passes. A container without a healthcheck must stay up for 20 seconds.
5. It removes the old container. If the new one did not work, the old one is put back instead.

After an update, the previous image is no longer used. It stays on disk until the image cleanup removes it, unless you turn on **Remove the old image** under **Tools > Image Updates**. Constat then deletes it as soon as the update has worked. An image that another container still uses is kept, and so is one with the label `constat.keep=true`. Without the old image you cannot go back to the previous version by hand.

A healthcheck only tells Constat what it tests. An app can be healthy while one of its features does not work.

Containers that share the updated container's network, such as apps behind a VPN container, are connected to it again. If ContainerNetwork AutoFix is running for that container, Constat leaves that job to it.

You get one message on Discord or Gotify when it is done, if notifications are set up.

## Updating Constat itself

Constat cannot replace its own container while it runs. It downloads the new image and starts a small helper container, which replaces Constat in the same way as any other update and is removed afterwards. The page loses its connection for a minute or two and comes back by itself. If the new version does not work, the helper puts the previous one back, and the Constat that runs afterwards tells you what happened.

## What Constat cannot update

- The socket proxy it uses to reach Docker.
- Images built on this machine.
- Images pinned to one exact version with a digest (`@sha256:...`).
- Containers started with `--rm`.
- Containers managed by Docker Swarm.

The dialog tells you why when a container cannot be updated.

## Unraid

Unraid's Docker page only knows about updates it has done itself. It keeps saying **update ready** after an update from another tool.

To fix that, turn on **Update Unraid's status** under **Tools > Image Updates**. Constat starts a small helper container after each update. It changes the status and is removed right away.

Constat copies the settings from the running container, not from the Unraid template. If you have changed the template without applying it, apply it first.

## Docker Compose

An update keeps the labels Compose uses, so `docker compose up` still recognizes the container.
