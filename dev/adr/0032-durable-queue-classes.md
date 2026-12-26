# ADR-0032: Durable queue classes

Status: Proposed. Extends ADR-0009, ADR-0010 and ADR-0014 without changing any
ratified method.

## Problem

Workers leased every runnable job in creation order. A campaign chunk of 50
works, a watch catch-up or a retry backlog therefore ran ahead of a paper a
researcher had just asked for.

## Decision 1: The daemon assigns a closed class

Each job stores `queue_class`: `interactive`, `normal` or `background`. The path
a submission arrives on decides it:

| Class | Submissions |
| --- | --- |
| `interactive` | `acquire.submit`, `acquire.submit_v2`, `acquire.submit_v3`, the browser's page request, and a publication notice the user acquires |
| `normal` | `acquire.submit_batch_v1` (CLI, search and MCP batches), page-bulk selections, `--from-zotio`, PDF grabs, and anything that states no class |
| `background` | `acquire.submit_once_v1` (campaigns), watches, their backfills and digests, and unavailable rechecks |

No request field or RPC param carries a class or a priority. Batch members get
their own unratified method because ADR-0010 and ADR-0014 freeze the params of
the single-work methods, and a class param would let every caller claim to be
urgent. A consumer that sends bulk work one call at a time through
`acquire.submit_v2` is queued as interactive; the fairness bounds limit what
that costs others.

When a submission joins a live job, the job moves up to the newcomer's class if
that is higher. It never moves down. Attribution still belongs to the first
submitter (ADR-0014).

## Decision 2: Bounded turns

Claims go to the highest class with an eligible job, except:

- after four interactive claims in a row while lower work waits, one claim goes
  to a lower class;
- after three normal claims in a row while background work waits, the next lower
  claim goes to background work.

Background work thus gets at least one claim in every twenty. The counts reset
with the daemon. Within a class the longest wait goes first. A wait starts at
`enqueued_at`, which a trigger (migration 0070) restarts when a parked or
finished job returns to work; a retry's wait starts when it falls due. Work
interrupted mid-flight keeps its age and gets no rank of its own: a rank let
every reopened job, which is `resolving`, pass the queued jobs of its class.

## Decision 3: A class is not a permission

The class is read only when a worker picks a job. Source budgets, cost ceilings,
host suppression and institutional effect limits apply after the claim and do
not read it. The institutional scheduler keeps its own order.

## Observability

`jobs.diagnose_v3` adds a job's class, phase and wait; `jobs.queue_v1` counts
each class for `papio status`. A claim that more than one class competed for
appends a `scheduler.selected` event (`queue_class`, `reason`, `wait_seconds`,
`waiting`) for tuning the bounds. The activity feed and its unread count omit
it.

## Alternatives

- **A numeric priority in the work request:** rejected. Every caller would raise
  its own.
- **Aging by elapsed time:** rejected. With slow jobs a time limit lets a large
  backlog overtake new requests all at once; a claim count cannot.
- **A reserved worker for interactive jobs:** rejected. It idles a worker, or
  raises the worker count and so the load on sources.
