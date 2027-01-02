---
nav: API routes
summary: When a tracker or beacon keeps being logged or blocked by the firewall, allow its way of sending on that one path only
---
# API routes

Analytics scripts and reporting code in a web page often send their data labelled as plain text. The data is fine, but the firewall does not expect it that way, so it records an event, or refuses the request when blocking is on.

Add an **API route** for that one path. Everything else stays as it was, and attacks are still looked for.

```diagram:flow
title: With a route in place
start: A request reaches your path
step: Do path and way of sending match a route
  exit: No -> The usual rules
step: Is there an attack in it
  exit: Yes -> Recorded or 403
end: The request reaches your site
```

## Add one {#add}

1. Open the project's **Firewall** page and find **API routes**.
2. Look at **Seen in the log**: paths recorded only because of how they were sent. Add the ones you recognise. Scanners show up there too.
3. Select **Add route** and fill in the path, the request methods and the content types. If the content is really JSON, turn on **Inspect the body as JSON**, so an attack inside it can be seen.
4. Check it with **Try it**, then save.

`:id` in a path means that part differs every time. Enter the part before it and choose **This path and below**.

## Check it {#check}

After a while open **Events**. The path should get no new records for the way it is sent. Requests with an attack in them still appear, as they should.

## Undo {#undo}

Switch the route off or delete it, then save. Everything is as before.

## It does not help {#troubleshooting}

- **The page says a node is too old:** update the agent on that node.
- **It is still recorded:** compare the method, path and content type in the event with the route. They must match exactly.
- **The event names an attack rule:** this is not about the way of sending. If you are sure it is a false alarm, select **Exclude** on the event.

When every API of the project needs this, **Allow PUT/PATCH/DELETE and common API bodies** is simpler. Limits and commands are in the [firewall reference](/docs/platform/waf-reference#api-routes).
