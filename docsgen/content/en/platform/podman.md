---
nav: Podman and disk cleanup
summary: Using Podman instead of Docker on a server. Whether to choose it, how to install and check it, and how to switch, plus how to free disk space safely
---
# Podman and disk cleanup

This page covers two things:

- [Running programs with Podman instead of Docker](#choose)
- [Freeing space safely when a server's disk fills up](#storage), which applies to Docker servers too

## Docker or Podman? {#choose}

Podman, like Docker, is software that runs containers. **Unless you have a particular reason, use Docker.** It is the default and you can skip this page.

Podman makes sense when:

- your system, such as Fedora, comes with Podman and you do not want to add Docker
- your company does not allow Docker

Nothing else changes in Berth. The console and the way you deploy are the same, and your images need no changes. Some servers can use Docker and others Podman side by side.

**The control server must use Docker.** That is the one running the panel. Only servers you add later can use Podman.

## Check the server first {#prerequisites}

| It needs | How to check |
|---|---|
| Podman 6.0 or newer | `podman --version` |
| The `iptables` and `nft` commands | `command -v iptables nft` |
| cgroup v2 | `stat -fc %T /sys/fs/cgroup` prints `cgroup2fs` |
| systemd, and root access | `systemctl --version` |

Install Podman yourself from your system's packages first. Berth does not install it for you.

Many systems still ship Podman 5, which **does not work**: it cannot keep Berth's networks apart from other container networks on the machine. Podman started by an ordinary user (rootless) does not work either, because Berth needs the system service.

You cannot break anything by trying. The install script checks first, tells you what is missing and stops. It does not leave a half-finished installation or quietly use Docker instead.

## Install {#install}

1. In the console open **Nodes → Add node** and select **Generate command**.
2. **Add `--engine podman` to the end** of the copied command and run it as root on the new server. It looks roughly like this:

```bash
curl -fsSL https://berth.example.com/install.sh | sudo sh -s -- \
  --panel berth.example.com:7001 \
  --token '<one-time token>' \
  --ca-sha256 '<fingerprint>' \
  --engine podman
```

After a minute or two the server appears on the **Nodes** page with Podman and its version next to the name.

The script also turns on Podman's system service, makes containers come back after a reboot, and installs gVisor isolation.

**Check that it worked**:

```bash
systemctl is-active podman.socket berth-agent berth-dataplane
```

You should see `active` three times. If not, read the log:

```bash
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
```

## If it does not install {#troubleshooting}

| Message | What to do |
|---|---|
| `Podman is not installed` | Install Podman 6.0 or newer with your system's package manager |
| `is too old; Berth needs 6.0 or newer` | Upgrade Podman. If your system has no newer package, use a newer system or Docker |
| `the iptables command is required` | Install `iptables-nft` |
| `the nft command is required` | Install `nftables` |
| `is served by rootless Podman` | Stop the ordinary user's Podman service and use the system-wide `podman.socket` |
| `Berth needs cgroup v2` | Use a system with cgroup v2 on by default, or change the boot parameters and reboot |
| `lacks the nftables fib expression` | The kernel has been cut down. Use your distribution's own kernel, or Docker |
| `a node cannot switch engines in place` | The server already uses the other one. See the next section |

## Switch between Docker and Podman {#limitations}

An installed server cannot switch directly. You move its work away and install it again. **Uninstalling affects the data on that server, so back it up first.**

1. On the **Nodes** page choose **Drain** to move services to other servers. Services with a data disk do not move by themselves, so deal with those first.
2. Make sure nothing you need is left on the server, take it offline and delete it on the **Nodes** page, then follow the [uninstall guide](https://github.com/evumi/berth/blob/main/docs/UNINSTALL.md).
3. Add the node again, with or without `--engine podman`.

## gVisor isolation {#gvisor}

gVisor puts a layer between your program and the server's kernel, so a compromised program can hardly affect the machine. The install script adds it by default with both Docker and Podman.

"gVisor isolation" on the Nodes page means it is working. "Standard isolation" means it is not installed. You can add it on that server:

```bash
curl -fsSL https://berth.example.com/install.sh | sudo sh -s -- --gvisor-only
```

It recognizes that the server uses Podman, and running containers keep running.

## Free disk space {#storage}

Over time, old images, build cache and logs fill a server's disk. A platform administrator can clean up in the console:

1. Open **System settings → Storage** to see what is using the space on each server.
2. Choose what to clean and look at **how much it would free** first.
3. Confirm.

| What | What happens afterwards |
|---|---|
| Unused images | Running programs are not affected. Rolling back to a very old version may need a new download |
| Build cache | The next build is slower |
| Old, rotated logs | Those old logs are gone |
| Temporary directories | Nothing |

**Your data is not cleaned up.** Data disks of services are never part of this.

On the command line, preview first and then clean:

```bash
berth platform storage
berth platform storage-cleanup-preview --images --build-cache
berth platform storage-cleanup --images --build-cache
```

Add `--node <node ID>` for a single server. These commands need administrator permission, so sign in with `--scopes platform:admin`.

### Delete a data disk nobody uses

After you delete a service, its data disk may still be on the server. This is called an orphan volume. Normal cleanup leaves it alone, because it may hold data you want.

When you are sure you do not need it, check that nothing uses it and then delete it:

```bash
berth platform storage-volume-preview --node <node ID> --volume <volume name>
berth platform storage-volume-delete --node <node ID> --volume <volume name> --confirm <volume name>
```

**This cannot be undone.** `--confirm` repeats the full volume name so that you do not delete the wrong one.

## Reference: settings you can change by hand {#flags}

You rarely need these. The install script sets them.

| Flag | Environment variable | Effect |
|---|---|---|
| `--container-engine` | `BERTH_CONTAINER_ENGINE` | `docker` (default) or `podman`. The agent refuses to start if it does not match the real engine |
| `--engine-socket` | `BERTH_ENGINE_SOCKET` | Address of the engine. For Podman, `unix:///run/podman/podman.sock` |
| `--docker-certs-dir` | | Where registry certificates are trusted. For Podman, `/etc/containers/certs.d` |
| `--containers-conf-dir` | | Where `berth-agent setup-runtime` writes Podman configuration, `/etc/containers/containers.conf.d` by default |

## Reference: internal differences from Docker {#differences}

Useful when you track down a network or log problem.

| | Docker | Podman |
|---|---|---|
| Interface | `/var/run/docker.sock` | `/run/podman/podman.sock` |
| Isolation rules are in | `DOCKER-USER` of the `filter` table | `FORWARD` of the `mangle` table |
| Default bridge | `docker0` | `podman0` |
| Container log format | `json-file` | `k8s-file` |
| DNS inside containers | `127.0.0.11` | `aardvark-dns` on each bridge |
| Registry certificates | `/etc/docker/certs.d` | `/etc/containers/certs.d` |

With gVisor, Podman servers have one more service, `berth-podman-runsc.service`. The Docker-compatible interface of Podman 6.2 ignores which runtime was asked for, so Berth starts a second Podman interface that uses gVisor by default, at `/run/berth/podman-runsc.sock`. Your own `containers.conf` is not changed. Berth only adds the file `/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf`.
