---
nav: GitHub Actions runners
summary: Run GitHub Actions on your own servers. Set it up in three steps, what to do when you need Docker, where jobs run, and how to fix a job that stays queued
---
# Run GitHub Actions on your own servers

GitHub Actions jobs normally run on GitHub's machines, and private repositories pay beyond the free allowance. You can run them on your own servers instead by changing one line, `runs-on`, in your workflow.

Every job runs in a fresh environment that is deleted afterwards, and does not affect the sites on the same server.

```diagram:sequence
title: After you push code
actors: GitHub | Berth panel | Your server
GitHub -> Berth panel: There is a test job
Berth panel -> Berth panel: Check labels and repository
Berth panel -> Your server: Start a temporary environment
Your server -> GitHub: Take the job and run it
Your server --> GitHub: Result and logs
note: The environment is deleted, and you see the result on GitHub as usual
```

## Set it up in three steps {#setup}

### 1. Let GitHub tell Berth {#github-app}

The panel needs an HTTPS domain that is reachable from the internet.

- **No GitHub App yet**: when you create it under **Settings → Git**, turn on **Also enable GitHub Actions Self-Hosted Runners**.
- **You already have one**: in the App's settings on GitHub, add the repository permission **Administration (read and write)**, check that **Actions** is at least read-only, and select the **Workflow job** event. GitHub asks the accounts that installed it to accept the new permissions.

Then install the App on your account and connect it to this organization.

### 2. Choose a server {#capacity}

Open that server's menu under **Nodes**, select **Configure Runner & Cost Tier**, and turn on **Allow GitHub Actions Runners**.

The server must use Docker and have gVisor installed. gVisor keeps jobs apart from your sites.

### 3. Create a profile and change the workflow {#profiles}

A profile decides which jobs Berth runs. An organization owner selects **New Profile** under **Settings → Git → GitHub Runners**, enters `self-hosted, berth` as the match labels, and can leave the rest as it is.

Then use the same labels in your repository's workflow:

```yaml
name: CI
on: [push, pull_request]

jobs:
  test:
    # A normal job
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
      - run: npm ci && npm test

  docker-test:
    # A job that needs Docker, see the next section
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit
```

This environment is leaner than GitHub's. Node, Go, Python and so on are not preinstalled, so add a step such as `setup-node`, as above.

After a push, **Recent Runner Jobs** on the same page shows where it runs.

```diagram:runner-console-preview
Settings -> Git -> GitHub Actions Self-Hosted Runners
- Runner Profiles: default-ci (sandbox, self-hosted/berth), docker-ci (vm, Docker, pool fallback)
- Recent Runner Jobs: Free Static ($0) 21s · Hourly Warm Reuse ($0 delta) 12s · Elastic Cloud VM 16s
- Nodes: Runner + Tier 0 Free First (gVisor) and Dedicated CI static host configuration
```

## When you need Docker {#docker}

The temporary environment on a normal server has no Docker, because giving a job Docker means giving it the whole server. For `docker build`, Compose or Testcontainers you have two options:

| Option | Good for |
|---|---|
| A spare server used only for CI | You have an idle machine and do not want to spend more |
| Cloud machines that are deleted after use | You need it rarely, or need a larger machine |

**A dedicated server**: first add the start option `--allow-dedicated-ci-runner` to `berth-agent` on that machine, then select **Mark as Dedicated CI Node** under **Configure Runner & Cost Tier**. It cannot run sites or be an ingress at the same time.

**Cloud machines**: create a "Standalone GitHub Runner VM" pool under [Cloud compute](/docs/platform/cloud-compute), then select it in the profile.

Then create another profile with the labels `self-hosted, berth, docker` and turn on the option that requires full Docker.

## Where a job runs {#tiers}

With the execution mode "Auto", Berth starts with the cheapest option:

```diagram:runner-tiers-flow
A job arrives and its repository is checked, then Berth tries in order:
  1. Your servers (free): jobs that do not need Docker, isolated from your sites
  2. A dedicated CI server (free): if you have one, also jobs that need Docker
  3. A cloud machine already paid for (no extra cost): billed per hour, reused until the hour is over
  4. A new cloud machine (pay as you go): only when nothing else works, deleted after use
```

If there is no room anywhere, the job waits in the queue.

To always use one of them, change the profile's execution mode to the sandbox, dedicated CI node or cloud VM.

## Faster builds {#cache-proxy}

`actions/cache` works without changes. The cache is kept in your panel and does not go through GitHub.

- Each repository has its own cache.
- Entries not used for 7 days are removed, and the total is limited to 10 GiB.
- Jobs from pull requests and public repositories can read the cache but not write to it, so nobody can plant malicious content.

## Public repositories and outside pull requests {#security}

By default only jobs from private repositories are accepted, and **pull requests from forks are always refused**.

A pull request can change the workflow, so its author could run any code on your server. Do not turn on **Allow Fork Pull Requests** unless you fully understand the risk.

Other protections:

- Jobs on normal servers are isolated with gVisor, do not run as root, and cannot reach the server's files or Docker.
- Each job registers with GitHub using a credential that works once.
- Cloud machines are reused only for private repositories of the same organization, never for pull requests, and are wiped after each job.

## If a job stays queued {#troubleshooting}

| What you see | What to do |
|---|---|
| Berth does not list the job | Check that the GitHub App has the Workflow job event, and that `runs-on` contains every label of the profile |
| The status is "Queued" | No machine can run it. Check that the server is online, runners are allowed on it, the CPU architecture matches, and it has enough memory |
| The status is "Rejected" | It is from a public repository or a fork, which is not allowed by default |
| `docker` is not found | See [when you need Docker](#docker) |
| It is stopped halfway | It ran longer than the profile's timeout, 60 minutes by default and 6 hours at most |

## Command line {#cli}

```bash
berth node update --node nod_example --runner=true

berth runner profile-create --name default-ci --match-labels self-hosted,berth
berth runner profile-create --name docker-ci --match-labels self-hosted,berth,docker \
  --require-docker=true --pool-ids mpl_example

berth runner job-list --status running
berth runner job-cancel --job rjb_example
```

All options are under [runner profile-create](/docs/commands/runner-profile-create).
