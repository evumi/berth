---
nav: Inspection timeouts
summary: "Requests missing from events, or the odd 503: what happens when the firewall has no time to inspect, and what to do"
---
# Requests are let through uninspected

The firewall has a time limit for each request. When it runs out, the request does what you chose under **When inspection is unavailable**: let it in means it reaches your site uninspected, reject means a 503.

```diagram:flow
title: A request waiting to be inspected
start: A request arrives
step: Are many ahead of it
  exit: Too long a wait -> Let in or 503
step: Can the inspection finish
  exit: Out of time -> Let in or 503
end: The verdict applies
```

## Where to look {#where}

Open the project's **Firewall** page and look at **Inspection time**. It shows, by service, how long inspections took in the last hour and why some did not happen.

One now and then is fine. If it goes on, look at the most common reason.

## Reasons and what to do {#reasons}

| Reason | Meaning | What to do |
|---|---|---|
| Timed out in the queue, queue full, timed out waiting inside the engine | Too many requests for their turn to come | Ask the platform administrator to give the firewall plugin more CPU |
| Timed out while rules ran | One request takes too long, usually a large body | Lower how much of a body is inspected, or allow more inspection time |
| Timed out while new rules loaded | Settings were just changed | It passes by itself |
| Client sent its body too slowly | The visitor uploads too slowly; this request is refused | A few are harmless |
| Too many bodies being received at once | Too many uploads at once | See whether someone is flooding uploads |
| Client left first | They hung up first | Nothing |
| The engine process did not answer, the engine refused the request, the node has no rules for this host, no engine installed | The firewall plugin has a problem | Check the node under **Plugins → Firewall** and select **Retry installation** |

If the page says a node reports no timings, its agent is too old.

The code of each reason and the time limits are in the [firewall reference](/docs/platform/waf-reference#timeouts).
