---
nav: Encrypted private network
summary: Connecting servers in different data centers into one internal network. Whether you need it, how to turn it on, how to let Berth manage a Headscale you already have, and how to upgrade it and fix problems
---
# Encrypted private network

When your servers are in different data centers and cannot reach each other by private IP, an encrypted network joins them. A service on one server can then reach a service on another, and an ingress server can pass requests to any of them.

It is made of two free programs:

- **Headscale** runs on the control server. It keeps the list of servers in the network and helps them find each other. The whole platform needs one
- **Tailscale** is installed on every server. It encrypts and carries the traffic

## Do you need it? {#choose}

| Your situation | Advice |
|---|---|
| You have one server | You do not need it |
| Your servers share a private network or VPC | You do not need it. Enter the private IP when you add a node |
| Your servers are in different data centers or clouds | You need it |

If you are not sure, `ping` the private IP of one server from another. If it answers, you do not need this.

## Turn it on {#enable}

This is for a platform that has no mesh yet and no other nodes connected by private IP.

**Prepare first**:

1. A domain such as `mesh.example.com` that points to the control server's public IP. The page also shows you the record to add once you start. On Cloudflare choose **DNS only**, not the proxy.
2. In your cloud provider's firewall, open **UDP 3478** on the control server and **UDP 41641** on every server.
3. Tailscale installed on the control server. Only install it, do not sign in. If it is missing, the page gives you the command.

**Then turn it on**:

1. Open the **Nodes** page and select **Set up the mesh** on the **Mesh** card.
2. Enter the domain and select **Start**.

It usually takes about a minute. Berth issues a certificate, installs Headscale and restarts the panel once. The console is away for a few seconds, but **your sites are not affected**. You can close the window while it runs.

If something fails, Berth removes what it installed, returns to how things were, and tells you why. Fix that and try again.

## Add servers {#add}

1. Install Docker and Tailscale on the new server. **Do not run `tailscale up`** and do not sign in.
2. In the console open **Nodes → Add node**, generate the command, and run it as root on the new server.

After a minute or two it appears on the **Nodes** page. If it says **Relayed** next to the name, it cannot talk to the others directly and its traffic goes through the control server. That works but is slower. Opening UDP 41641 usually makes the connection direct.

## Let Berth manage a Headscale you already have {#adopt}

If you installed Headscale yourself by following the docs, nothing changes when you update Berth and you do not have to do anything. The **Mesh** card shows how it is doing.

To have Berth upgrade it and renew its certificate, select **Let Berth manage it**.

- This only registers it. Headscale does not restart and no server has to join again.
- You can take it back with **Hand back** at any time.

If the button is not available, the reason is next to it. Common ones:

| Reason | What to do |
|---|---|
| The control node's agent is too old | Upgrade it on the **Updates** page, then select **Check again** |
| Headscale has users or nodes that are not Berth's | Something else uses this Headscale too. Keep managing it yourself |
| The image is not a verified version | Upgrade it yourself to a version Berth supports first |

## Upgrade Headscale {#upgrade}

The **Updates** page shows when there is a new version. Headscale never upgrades on its own, you have to select **Upgrade**.

An upgrade takes about 10 seconds:

- Servers with a direct connection are not affected and your sites keep working.
- Relayed servers are cut off for a moment. The confirmation lists them.

Berth makes a backup first and tries the new version on a copy. If the new version does not start, or some servers do not come back, it **returns to the old version by itself**. After a successful upgrade you can also **roll back** by hand for 7 days.

> Before you upgrade Tailscale on your servers, **upgrade Headscale**. With Headscale older than 0.29.8, servers on Tailscale 1.106 or newer cannot reach servers on older versions.

## Certificate and key {#certificate}

Once the certificate expires, a server that drops out cannot get back in, so Berth alerts you before that happens.

- **Certificate**: under **Certificate settings** you can have Berth renew it. If you do, turn off what renewed it before, such as Certbot's deploy hook. Otherwise the two overwrite each other.
- **API key**: the panel uses it to control Headscale. Select **Let Berth keep the API key** and it is replaced automatically from then on.

If you turned the network on from the page, Berth already takes care of both.

## When something goes wrong {#troubleshooting}

| What you see | What to do |
|---|---|
| Headscale is down | Servers with a direct connection still reach each other, but you cannot add new ones. Select **Restart** first. If that does not help, run `docker logs --tail 50 berth-headscale` on the control server to see why |
| Some nodes cannot be reached | Upgrade Headscale as the message says |
| The container was changed outside Berth | Someone changed it by hand. Make sure it was one of you, then select **Take over again** |
| Headscale refuses the panel's API key | Select **Rotate API key** |
| A server did not rejoin | Run `sudo systemctl restart tailscaled` on that server |
| Turning it on is stuck waiting for DNS | Check that the domain points to the control server and that Cloudflare's proxy is off |

To hear about problems early, see [Notifications and alerts](/docs/platform/notifications).

## Backup {#backup}

**Headscale's data is not in the panel backup.** If the control server is lost for good, every server has to join the network again after you restore the panel.

To avoid that, take snapshots of the whole control server. If you only want a different control server, use **Move the panel to another node** on the **Nodes** page. Headscale moves along and no server has to join again.
