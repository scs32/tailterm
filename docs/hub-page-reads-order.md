# Work order: hub page reads and logged-out helper notice

Owner-directed work outside the harness, 2026-12-22. The owner was shown the
findings and proposal below and replied "Can you please just clean things up".
The database handler recorded it from request #65129 as two bugs:
`wi_5edfde471dd76bb7` (order #65132, page reads) and `wi_0bec20ad14c24a66`
(order #65134, helper login notices). No agent action is required.

## Findings (2026-12-22, about 20:30Z)

- The hub process averaged 98% of one CPU over 42 days, 89% of it system time.
  It was never throttled at its 2 CPU limit.
- It makes about 49,000 read calls a second (200 MB/s) with no disk reads.
- `hub.sqlite` is 3.2 GB. The store has one connection and SQLite's default page
  cache (about 2 MB) with no memory map.
- The owner helper answered every wake since 2026-12-07 with "Login expired ·
  Please run /login". The owner was told only that wakes were read late.

## Scope

1. Cut the hub's read calls by configuring SQLite's page cache and memory map
   within the container's 512 MiB limit.
2. Tell the owner once per episode that a helper is logged out, with the host and
   the fix, and hold late notices during the episode.

## Acceptance

- a1: a synthetic database benchmark shows the before and after.
- a2: hub `go vet` and `go test` pass.
- a3: tests use no live data.
- a4: no API change.
- b1: one logged-out notice per episode.
- b2: late notices are held during the episode and return after recovery.

Deployment is not covered and needs separate owner approval.
