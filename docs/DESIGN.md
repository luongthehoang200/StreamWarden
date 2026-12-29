# Design notes

Each section gives a problem, what StreamWarden does about it, and what that costs.

## 1. Exactly-once effects on an at-least-once queue

The queue can deliver a message twice: a worker may commit and then die before it
acknowledges, or a producer may retry after a timeout. A queue cannot rule this out, so
every step is safe to repeat:

- **Sliding windows** are sorted sets whose members are event, user or reporter ids. Adding
  a member again changes nothing. A counter with `INCR` would count redeliveries.
- **Decisions** have the event id as primary key. The strike or review case is written in
  the same transaction, so either both exist or neither does.
- **Acknowledging** happens last.

Events that both policies allow (95% of the test traffic) are never written to Postgres.
They have no effect that could be doubled, so they need no record.

*Cost:* allowed events leave no trace except in metrics.

## 2. Escalation under concurrency

The size of a penalty depends on the strikes before it, so issuing one is a
read-then-write. Two workers striking the same account at once would each miss the other's
strike and both give out a first-offence penalty.

Each strike therefore locks the account's row first. Accounts don't block each other.
Timestamps are taken with `clock_timestamp()` after the lock is held; `now()` is the
transaction's start time and could contradict the order of commits.

A burst of 50 spam comments is one offence, so a second strike in the same category within
the cooldown is ignored. The check happens under the same lock. The exception is a violation
confirmed by a moderator that has more points than the recent strikes: a 1-point automatic
strike must not cancel a 6-point verdict.

*Cost:* strikes against one account are serial. That is the point, and one account is
never struck often enough for it to matter.

## 3. Appeals rewrite history

If strike 1 is overturned, strike 3 may have been a suspension only because of it. Storing
penalties as a chain of updates would make this very hard to undo.

Instead, penalties are a pure function of the strike history (`Strikes.Replay`).
Overturning a strike marks it revoked and replays. A randomised test checks that revoking a
strike never makes any penalty harsher, and the store refuses to raise one even if the
ladder has become stricter in the meantime.

## 4. Permission cache: deleting on change is not enough

1. A reader misses the cache and reads "allowed" from Postgres.
2. The account is banned and the cache entry is deleted.
3. The reader writes its old "allowed" to the cache.

The ban is now invisible until the entry expires. So each account has a version, and a
small Lua script refuses to replace a newer version with an older one.

Updates reach the cache twice: directly after commit, which is fast but can fail, and
through the **outbox**, a table written in the same transaction and published afterwards,
which is slower but cannot be missed. An entry expires after a minute, or earlier if a
penalty ends sooner.

If Redis fails, lookups go to Postgres after at most a 100 ms timeout, and concurrent
lookups for one account share a query.

## 5. Review queue

Cases are ordered by deadline (creation time + the rule's SLA), not by severity. With
severity first, minor cases might never be seen on a busy day. With deadlines, urgent cases
still come first and every case eventually does.

Moderators claim with `FOR UPDATE SKIP LOCKED`, so they neither wait for each other nor get
the same case. The lease token works as a fencing token: if a lease ran out and the case
went to someone else, the first moderator's late verdict is refused.

Repeat signals join an account's open case. Once a moderator has claimed it, they start a new
case instead, so a verdict never covers evidence that arrived after the moderator looked.

## 6. Overload

When the backlog reaches its limit, the API answers `503` with `Retry-After`. Judging a
comment minutes late is of little use in a live stream, so a short queue is better than a
long one. In the flat-out tests, capping the backlog at 3,000 gave a median decision time of
about 0.2 s, against about 2 s with a queue that was free to grow.

The backlog is sampled every 100 ms, so it can overshoot by what arrives in that time.

## 7. Failures

| Failure | What happens |
| --- | --- |
| A worker crashes | Others take over its messages after `RETRY_AFTER_SECONDS` |
| One message keeps failing or panics | 5 attempts, then the dead-letter stream. An admin can retry it after a fix |
| A message can't be parsed | Dead-lettered at once |
| Postgres is down | Messages wait in the queue, but each failed attempt counts towards the 5. After a long outage, retry the dead letters |
| Redis is down | Ingestion fails and producers retry. Permission lookups continue from Postgres |
| Redis loses its disk, or its last second of writes | Accepted but unprocessed events are lost. Strikes and cases are safe in Postgres |

## Why these tools

- **Redis Streams, not Kafka.** The system already needs Redis for windows and caching, and
  one stream is enough at this scale. Order doesn't matter, because every effect either
  commutes or is serialised by the account lock, so there is nothing for partitions to do.
  Kafka would be the choice for longer retention, several independent consumers, or more
  traffic than one Redis node can take. Only `internal/queue` would change.
- **One binary with roles.** The API and the worker scale separately without being separate
  codebases.

## Known limits

- The blocklist is whole-word and does not catch lookalike letters from other alphabets
  (Cyrillic "а" for Latin "a"). Collapsing doubled letters means "hoop" also matches "hop".
  A phrase also matches with its spaces left out, so avoid terms that run together into an
  innocent word.
- There is no nudity model here. `model_score` is where an upstream model's result arrives.
- Policies are read at startup, so changing one means a rolling restart.
- `decisions` grows without limit. In production it would be partitioned by day and old
  partitions dropped.
- Static API tokens stand in for real service and staff authentication.
