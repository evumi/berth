package queues

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
)

type luaScript struct {
	src []byte
	sha []byte
}

func newScript(src string) luaScript {
	sum := sha1.Sum([]byte(src))
	sha := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(sha, sum[:])
	return luaScript{src: []byte(src), sha: sha}
}

var (
	scPublish     = newScript(scriptPublish)
	scClaim       = newScript(scriptClaim)
	scTick        = newScript(scriptTick)
	scAck         = newScript(scriptAck)
	scFail        = newScript(scriptFail)
	scRelease     = newScript(scriptRelease)
	scAlarmSet    = newScript(scriptAlarmSet)
	scAlarmGet    = newScript(scriptAlarmGet)
	scAlarmCancel = newScript(scriptAlarmCancel)
	scReplay      = newScript(scriptReplay)
	scPurge       = newScript(scriptPurge)
	scDeleteQueue = newScript(scriptDeleteQueue)
)

func base32Lower() *base32.Encoding {
	return base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
}

// The scripts take KEYS[1] = the queue's base (e:<env>:q:<name>:) and build the other keys
// from it, all under the environment's prefix, so an environment's ACL user may run them and
// the keys stay inside its pattern. Times are milliseconds passed in by the caller (one clock
// for tests). Scripts that only move or remove messages are flagged allow-oom: a full Valkey
// still lets consumers drain it.

// luaLib is prepended to the scripts that settle or move messages.
const luaLib = `
local function stat(b, now, field, n)
  local k = b .. "st:" .. math.floor(now / 60000)
  redis.call("HINCRBY", k, field, n)
  redis.call("PEXPIRE", k, 7200000)
end
local function log(b, rec)
  redis.call("LPUSH", b .. "log", cjson.encode(rec))
end
local function ready(b, id, now, ret)
  redis.call("XADD", b .. "ready", "MINID", "~", tostring(now - ret), "*", "m", id, "t", tostring(now))
end
local function dead(b, id, now, reason, ret)
  local m = b .. "m:" .. id
  -- the messages of older entries have expired
  redis.call("ZREMRANGEBYSCORE", b .. "dlq", "-inf", now - ret)
  redis.call("ZADD", b .. "dlq", now, id)
  redis.call("HSET", m, "r", reason, "x", now)
  redis.call("PEXPIRE", m, ret)
end
local function backoff(a, base)
  local d = base
  for i = 2, a do
    d = d * 2
    if d >= 3600000 then return 3600000 end
  end
  return d
end
local function source(b)
  if string.sub(b, -9) == ":_alarms:" then return "alarm" end
  return "queue"
end
-- lease: "id" or "id.attempt"; an attempt must still be the message's current one.
local function inflight(b, x)
  local id, att = string.match(x, "^(.-)%.(%d+)$")
  if not id then id = x end
  local s = redis.call("ZSCORE", b .. "inflight", id)
  if not s then return nil end
  if att and redis.call("HGET", b .. "m:" .. id, "a") ~= att then return nil end
  return id
end
local function tick(b, now, maxa, ret, node)
  local woke = false
  local due = redis.call("ZRANGEBYSCORE", b .. "delayed", "-inf", now, "LIMIT", 0, 500)
  for _, id in ipairs(due) do
    redis.call("ZREM", b .. "delayed", id)
    local m = b .. "m:" .. id
    if redis.call("EXISTS", m) == 1 then
      local k = redis.call("HGET", m, "k")
      if k and k ~= "" and redis.call("GET", b .. "al:" .. k) == id then
        redis.call("DEL", b .. "al:" .. k)
        redis.call("ZREM", b .. "alarms", k)
      end
      ready(b, id, now, ret)
      woke = true
    end
  end
  local exp = redis.call("ZRANGEBYSCORE", b .. "inflight", "-inf", now, "LIMIT", 0, 500)
  for _, id in ipairs(exp) do
    redis.call("ZREM", b .. "inflight", id)
    local m = b .. "m:" .. id
    if redis.call("EXISTS", m) == 1 then
      local a = tonumber(redis.call("HGET", m, "a")) or 0
      local e = "not answered or acknowledged in time"
      redis.call("HSET", m, "ls", 0, "le", e)
      log(b, {message_id = id, attempt = a, source = source(b), result = "expired", status = 0,
        duration_ms = 0, error = e, at = now, node_id = node})
      stat(b, now, "fail", 1)
      if a >= maxa then
        dead(b, id, now, "expired", ret)
      else
        ready(b, id, now, ret)
        woke = true
      end
    end
  end
  if woke then redis.call("PUBLISH", b .. "wake", "1") end
  if #exp > 0 then redis.call("LTRIM", b .. "log", 0, 199) end
  local trimmed = redis.call("ZREMRANGEBYSCORE", b .. "dlq", "-inf", now - ret)
  return #due + #exp + trimmed
end
`

// scriptPublish stores a message (or returns the first one's id for a known dedup id).
// KEYS: base, day counter. ARGV: id, now, due, payload, dedup, hash ttl, retention, daily
// limit, size, dedup ttl. Returns {id, deduplicated}.
const scriptPublish = `
local b = KEYS[1]
if ARGV[5] ~= "" then
  local ex = redis.call("GET", b .. "dd:" .. ARGV[5])
  if ex then
    -- A retry can use another connection. Rewriting the same value preserves
    -- the original dedup expiry and advances this connection's AOF offset,
    -- so its WAITAOF also covers the original publication.
    redis.call("SET", b .. "dd:" .. ARGV[5], ex, "KEEPTTL")
    return {ex, 1}
  end
end
local lim = tonumber(ARGV[8])
if lim > 0 then
  local n = redis.call("INCR", KEYS[2])
  if n == 1 then redis.call("PEXPIRE", KEYS[2], 172800000) end
  if n > lim then
    redis.call("DECR", KEYS[2])
    return redis.error_reply("QUOTA the environment's daily message limit is reached")
  end
end
local id = ARGV[1]
local m = b .. "m:" .. id
local now = tonumber(ARGV[2])
local due = tonumber(ARGV[3])
redis.call("HSET", m, "p", ARGV[4], "k", "", "a", 0, "c", ARGV[2], "d", ARGV[5], "n", ARGV[9])
redis.call("PEXPIRE", m, ARGV[6])
if ARGV[5] ~= "" then redis.call("SET", b .. "dd:" .. ARGV[5], id, "PX", ARGV[10]) end
if due > now then
  redis.call("ZADD", b .. "delayed", due, id)
else
  redis.call("XADD", b .. "ready", "MINID", "~", tostring(now - tonumber(ARGV[7])), "*", "m", id, "t", ARGV[2])
  redis.call("PUBLISH", b .. "wake", "1")
end
local sk = b .. "st:" .. math.floor(now / 60000)
redis.call("HINCRBY", sk, "pub", 1)
redis.call("PEXPIRE", sk, 7200000)
return {id, 0}
`

// scriptClaim moves due and expired messages, then hands out up to max ready messages and
// marks them in flight until now+visibility. A partial batch waits while its oldest message
// is younger than the batch wait; the in-flight limit and the byte budget take fewer (at
// least one when any is ready). ARGV: now, max, visibility, in-flight limit (0: none),
// budget, max attempts, retention, node, batch wait. Returns {{id, payload, alarm key,
// attempt, sent, alarm due}, ...}.
const scriptClaim = `#!lua flags=allow-oom
` + luaLib + `
local b = KEYS[1]
local now = tonumber(ARGV[1])
tick(b, now, tonumber(ARGV[6]), tonumber(ARGV[7]), ARGV[8])
local n = tonumber(ARGV[2])
local lim = tonumber(ARGV[4])
local out = {}
if lim > 0 then
  local free = lim - redis.call("ZCARD", b .. "inflight")
  if free <= 0 then return out end
  n = math.min(n, free)
end
local wait = tonumber(ARGV[9])
if wait > 0 and redis.call("XLEN", b .. "ready") < n then
  local first = redis.call("XRANGE", b .. "ready", "-", "+", "COUNT", 1)
  if #first == 0 then return out end
  local t = tonumber(first[1][2][4]) or 0
  if now - t < wait then return out end
end
local budget = tonumber(ARGV[5])
local used = 0
local vis = tonumber(ARGV[3])
for round = 1, 4 do
  local es = redis.call("XRANGE", b .. "ready", "-", "+", "COUNT", n - #out)
  if #es == 0 then break end
  for _, e in ipairs(es) do
    local id = e[2][2]
    local m = b .. "m:" .. id
    local f = redis.call("HMGET", m, "p", "k", "c", "n", "w")
    if not f[1] then
      redis.call("XDEL", b .. "ready", e[1])
    else
      local size = tonumber(f[4]) or string.len(f[1])
      if #out > 0 and used + size > budget then return out end
      redis.call("XDEL", b .. "ready", e[1])
      used = used + size
      local a = redis.call("HINCRBY", m, "a", 1)
      redis.call("ZADD", b .. "inflight", now + vis, id)
      out[#out + 1] = {id, f[1], f[2] or "", a, f[3] or "0", f[5] or "0"}
    end
  end
  if #out >= n then break end
end
return out
`

// scriptTick moves due and expired messages without claiming (any agent, every few seconds,
// so delays and expiries progress even where nothing consumes). ARGV: now, max attempts,
// retention, node.
const scriptTick = `#!lua flags=allow-oom
` + luaLib + `
return tick(KEYS[1], tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), ARGV[4])
`

// scriptAck settles in-flight messages: delivered (push 2xx) or acknowledged (pull). ARGV:
// now, result, status, duration, node, then leases. Leases not in flight are ignored.
// Returns the number settled.
const scriptAck = `#!lua flags=allow-oom
` + luaLib + `
local b = KEYS[1]
local now = tonumber(ARGV[1])
local n = 0
for i = 6, #ARGV do
  local id = inflight(b, ARGV[i])
  if id then
    redis.call("ZREM", b .. "inflight", id)
    local m = b .. "m:" .. id
    local a = redis.call("HGET", m, "a")
    redis.call("DEL", m)
    log(b, {message_id = id, attempt = tonumber(a) or 0, source = source(b), result = ARGV[2],
      status = tonumber(ARGV[3]), duration_ms = tonumber(ARGV[4]), error = "", at = now, node_id = ARGV[5]})
    n = n + 1
  end
end
if n > 0 then
  stat(b, now, "ok", n)
  redis.call("LTRIM", b .. "log", 0, 199)
end
return n
`

// scriptFail gives in-flight messages back for another attempt after a delay (-1: the
// backoff), or dead-letters those that used their last attempt. ARGV: now, result, status,
// duration, node, error, max attempts, retention, delay, backoff base, then leases. Returns
// {retried, dead}.
const scriptFail = `#!lua flags=allow-oom
` + luaLib + `
local b = KEYS[1]
local now = tonumber(ARGV[1])
local maxa = tonumber(ARGV[7])
local ret = tonumber(ARGV[8])
local delay = tonumber(ARGV[9])
local base = tonumber(ARGV[10])
local retried, deadn = 0, 0
for i = 11, #ARGV do
  local id = inflight(b, ARGV[i])
  if id then
    redis.call("ZREM", b .. "inflight", id)
    local m = b .. "m:" .. id
    local a = tonumber(redis.call("HGET", m, "a"))
    if a then
      redis.call("HSET", m, "ls", ARGV[3], "le", ARGV[6])
      local res = ARGV[2]
      if a >= maxa then
        dead(b, id, now, "max_attempts", ret)
        deadn = deadn + 1
        res = "dead"
      else
        local d = delay
        if d < 0 then d = backoff(a, base) end
        redis.call("ZADD", b .. "delayed", now + d, id)
        retried = retried + 1
      end
      log(b, {message_id = id, attempt = a, source = source(b), result = res, status = tonumber(ARGV[3]),
        duration_ms = tonumber(ARGV[4]), error = ARGV[6], at = now, node_id = ARGV[5]})
    end
  end
end
if retried + deadn > 0 then
  if ARGV[2] == "failed" then stat(b, now, "fail", retried + deadn) end
  redis.call("LTRIM", b .. "log", 0, 199)
end
return {retried, deadn}
`

// scriptRelease gives back in-flight messages that never reached a consumer (no instance
// answered the connection): the attempt does not count. ARGV: now, delay, error, then leases.
const scriptRelease = `#!lua flags=allow-oom
` + luaLib + `
local b = KEYS[1]
local now = tonumber(ARGV[1])
local n = 0
for i = 4, #ARGV do
  local id = inflight(b, ARGV[i])
  if id then
    redis.call("ZREM", b .. "inflight", id)
    local m = b .. "m:" .. id
    if redis.call("EXISTS", m) == 1 then
      redis.call("HINCRBY", m, "a", -1)
      redis.call("HSET", m, "ls", 0, "le", ARGV[3])
      redis.call("ZADD", b .. "delayed", now + tonumber(ARGV[2]), id)
      n = n + 1
    end
  end
end
return n
`

// scriptAlarmSet replaces the key's pending alarm with a new message due at ARGV[4]. KEYS:
// the alarm queue's base, the day counter. ARGV: key, id, now, due, payload, hash ttl, size,
// daily limit. Returns {id, replaced}.
const scriptAlarmSet = `
local b = KEYS[1]
local key = ARGV[1]
local id = ARGV[2]
local lim = tonumber(ARGV[8])
if lim > 0 then
  local n = redis.call("INCR", KEYS[2])
  if n == 1 then redis.call("PEXPIRE", KEYS[2], 172800000) end
  if n > lim then
    redis.call("DECR", KEYS[2])
    return redis.error_reply("QUOTA the environment's daily message limit is reached")
  end
end
local replaced = 0
local old = redis.call("GET", b .. "al:" .. key)
if old then
  if redis.call("ZREM", b .. "delayed", old) == 1 then redis.call("DEL", b .. "m:" .. old) end
  replaced = 1
end
local m = b .. "m:" .. id
redis.call("HSET", m, "p", ARGV[5], "k", key, "a", 0, "c", ARGV[3], "d", "", "n", ARGV[7], "w", ARGV[4])
redis.call("PEXPIRE", m, ARGV[6])
redis.call("ZADD", b .. "delayed", ARGV[4], id)
redis.call("SET", b .. "al:" .. key, id)
redis.call("ZADD", b .. "alarms", ARGV[4], key)
local sk = b .. "st:" .. math.floor(tonumber(ARGV[3]) / 60000)
redis.call("HINCRBY", sk, "pub", 1)
redis.call("PEXPIRE", sk, 7200000)
return {id, replaced}
`

// scriptAlarmGet returns {id, due, payload} of the key's pending alarm, or nil.
const scriptAlarmGet = `
local b = KEYS[1]
local id = redis.call("GET", b .. "al:" .. ARGV[1])
if not id then return nil end
local due = redis.call("ZSCORE", b .. "delayed", id)
local p = redis.call("HGET", b .. "m:" .. id, "p")
if not due or not p then return nil end
return {id, due, p}
`

// scriptAlarmCancel removes the key's pending alarm. Returns 1, or 0 when there is none.
const scriptAlarmCancel = `#!lua flags=allow-oom
local b = KEYS[1]
local key = ARGV[1]
local id = redis.call("GET", b .. "al:" .. key)
redis.call("ZREM", b .. "alarms", key)
if not id then return 0 end
redis.call("DEL", b .. "al:" .. key)
if redis.call("ZREM", b .. "delayed", id) == 1 then
  redis.call("DEL", b .. "m:" .. id)
  return 1
end
return 0
`

// scriptReplay puts dead-lettered messages back with their attempts reset. ARGV: now,
// retention, all (1/0), then ids. At most 1000 per call when all.
const scriptReplay = `#!lua flags=allow-oom
` + luaLib + `
local b = KEYS[1]
local now = tonumber(ARGV[1])
local ret = tonumber(ARGV[2])
local ids = {}
if ARGV[3] == "1" then
  ids = redis.call("ZRANGE", b .. "dlq", 0, 999)
else
  for i = 4, #ARGV do ids[#ids + 1] = ARGV[i] end
end
local n = 0
for _, id in ipairs(ids) do
  if redis.call("ZREM", b .. "dlq", id) == 1 then
    local m = b .. "m:" .. id
    if redis.call("EXISTS", m) == 1 then
      redis.call("HSET", m, "a", 0)
      redis.call("HDEL", m, "r", "x")
      redis.call("PEXPIRE", m, ret)
      ready(b, id, now, ret)
      n = n + 1
    end
  end
end
if n > 0 then redis.call("PUBLISH", b .. "wake", "1") end
return n
`

// scriptPurge deletes dead-lettered messages. ARGV: all (1/0), then ids.
const scriptPurge = `#!lua flags=allow-oom
local b = KEYS[1]
local ids = {}
if ARGV[1] == "1" then
  ids = redis.call("ZRANGE", b .. "dlq", 0, 999)
else
  for i = 2, #ARGV do ids[#ids + 1] = ARGV[i] end
end
local n = 0
for _, id in ipairs(ids) do
  if redis.call("ZREM", b .. "dlq", id) == 1 then
    redis.call("DEL", b .. "m:" .. id)
    n = n + 1
  end
end
return n
`

// scriptDeleteQueue removes every key of a queue (the panel, as the admin user: SCAN is not
// allowed for environment users). ARGV: the queue base with glob characters escaped.
const scriptDeleteQueue = `#!lua flags=allow-oom
local c = "0"
local n = 0
repeat
  local r = redis.call("SCAN", c, "MATCH", ARGV[1] .. "*", "COUNT", 1000)
  c = r[1]
  for _, k in ipairs(r[2]) do
    redis.call("UNLINK", k)
    n = n + 1
  end
until c == "0"
-- Deleting an already absent queue must also cover a prior deletion whose
-- acknowledgement was lost on another connection. Leave no extra key behind.
redis.call("SET", ARGV[1] .. "_durability_delete", "1")
redis.call("DEL", ARGV[1] .. "_durability_delete")
return n
`
