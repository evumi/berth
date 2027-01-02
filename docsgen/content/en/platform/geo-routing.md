---
nav: Geographic routing
summary: Send visitors to the nearest copy of a service: set server regions, write country rules and turn it on for a service, and what it does not do
---
# Geographic routing

When a service has copies in several places, such as Hong Kong and the western United States, this sends visitors from Hong Kong to the Hong Kong copy first.

## How a server is chosen {#how}

```diagram:flow
title: Which copy gets a request
start: A request reaches an ingress server
step: Find the visitor's country | From the visitor's IP
  exit: Unknown, or no rule for it -> Use the default order
step: Try the rule's regions in order | Such as us-west, then sg
  exit: A healthy copy there -> Send it there
step: Try the copy on the default node | Chosen automatically by default
  exit: Healthy -> Send it there
step: Try any other healthy copy
  exit: None at all -> 503
end: Send it to the copy found
```

## Setting it up {#setup}

1. On the **Nodes** page, open a server's menu, select **Configure region** and enter a name such as `hk` or `us-west`, based on where the machine really is.
2. In the sidebar choose **Plugins → Geographic routing** and turn on **Enable geographic routing**.
3. Select **Add region rule**: fill in **Country / territory code** (two capital letters such as `CN` or `US`) and **Region preference order** (separated by commas). Select **Save**.
4. Open the service's **Settings → Networking** and turn on **Prefer regional replicas** for production or previews.

The first time, a country database is downloaded. The rules apply once the state is **Active**. Until then your site works as before.

## What it does not do {#limits}

- It does not add copies in other places. Add them in the service's settings.
- It does not decide which ingress server a visitor reaches first. Your DNS does.
- It is not available for services with a data disk, databases and services that are not public, because their data lives in one place.

## Tell your program where the visitor is {#headers}

Once on, your program can read the visitor's country from the `X-Berth-Client-Country` request header.

For the city, turn on **City-level location headers**. Ingress servers download about 130 MB more, and requests also carry `X-Berth-Client-City`, `-Region`, `-Latitude` and `-Longitude`.

IP location is approximate, and mobile networks often resolve to the carrier's city. Do not rely on it where accuracy is required. The data comes from DB-IP.

## Troubleshooting {#troubleshooting}

| What you see | What to do |
|---|---|
| The state stays on **Downloading** or **Waiting for node** | Check that the ingress server is online and can reach the internet |
| It says the agent must be upgraded | Upgrade that server on the **Updates** page |
| The service settings have no regional preference | The service must be public, without a data disk, and not a database |
| Visitors always go to one place | Check for a healthy copy in the region; behind a proxy, set up the [visitor IP](/docs/platform/waf#visitor-ip) first |

Command line: [platform geo-set](/docs/commands/platform-geo-set), [service geo-set](/docs/commands/service-geo-set).
