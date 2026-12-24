# Returning to Bugs after an absence, 2026-11-02

Bug `wi_faa1b0c32280253c`, work order #56816 (amendment #66544). It measures the time to a painted, current Bugs list on returning from another tab after 5, 30 and 120 minutes away, in WebKit on the owner-sized fixture (1,089 bugs).

## Status of this report

- **Before: complete, with one sample missing.** It uses only the samples recorded on 2026-11-03 UTC. No new Before capture runs (amendment #66544).
- **Some product edits were made before this baseline was finished.** The order said to measure first. The builder began uncommitted hub edits in another worktree at about 03:19 UTC, before the first capture started at 03:24 UTC, and began client edits after 03:22 UTC. The captures did not contain them: every one ran from a separate, clean worktree at `6dfec589`, whose product code is tasks-hub `9a5f426e` plus this harness. The owner's delegate accepted this with conditions (#57615): the slip is stated here and in the acceptance, and the edits are revised if the measured times change the approach.
- **After:** added below once the change is reviewed.

## Method

The harness is `tests/measure/work-items-fetch.mjs`, phase `return`. The page uses the real views, cached client and local store, with an in-page synthetic hub. No live hub, profile or item text is read.

1. Bugs is opened and its full list is read.
2. It stays open for the visible session (0 or 60 minutes) while bugs change.
3. The page switches to another tab for the absence while bugs change.
4. It returns to Bugs. "First row" is the first painted row. "Current list" is the first paint with a row for every bug and the new title on every changed one.

Assumptions and settings:

- **Change rate: 100 different bugs an hour. This is assumed, not measured from the live hub.** 5, 30 and 120 minutes give 8, 50 and 200 changes.
- The clock is compressed 60 times: one second stands for one minute. The cached client's 20-second refresh interval is not compressed.
- Round trip 80 ms, and 13 ms of hub time a page.

```sh
node scripts/verify-matrix-host-lock.mjs exec --exclusive ... -- env TEST_BROWSER=webkit MEASURE_PHASES=return \
  MEASURE_PAGE_MS=13 MEASURE_RTT=80 MEASURE_RATE=100 MEASURE_TIME_SCALE=60 MEASURE_SESSIONS=S \
  MEASURE_ABSENCES=A MEASURE_RETURN_SAMPLES=N MEASURE_RENDER_PROBES=R MEASURE_OUT=out.json \
  node tests/measure/work-items-fetch.mjs
```

### How the After harness differs

Order #56816 asks for the same harness, absences and sample counts. The absences, counts, settings and fixture stay the same. One check had to change, because a list of more than 500 rows now keeps only the rows near the viewport in the page:

- **Before**, "current list" needed a row for every bug and the new title on every changed bug.
- **After**, it needs the full count and the current title on every row in the page. This is a weaker check: it cannot see a stale row that is off screen.
- To cover that, each After sample also scrolls the whole list once the timed part is over. The sample fails unless every bug was shown and every changed bug had its current title.
- Each After sample also records when the hub answered the last changes read of the return, in its own column beside "current list". The rows off screen are only known to be current from then on.

## Before

Milliseconds. "Pages" are the list pages read on return, from the network and from saved data.

| Visible session (changes) | Absence (changes) | First row, median / max | Current list, median / max | Pages, network + saved | Changes reads | Resets | Samples |
|---|---|---|---|---|---|---|---|
| 0 min (0) | 5 min (8) | 91 / 95 | 336 / 365 | 0 + 6 | 1 | 0 | 3 of 3 |
| 0 min (0) | 30 min (50) | 72 / 86 | 334 / 335 | 0 + 6 | 1 | 0 | 3 of 3 |
| 0 min (0) | 120 min (200) | 64 / 76 | 323 / 338 | 0 + 6 | 1 | 0 | 3 of 3 |
| 60 min (100) | 5 min (8) | 67 / 90 | 321 / 373 | 0 + 6 | 1 | 0 | 3 of 3 |
| 60 min (100) | 30 min (50) | 88 / 100 | 348 / 357 | 0 + 6 | 1 | 0 | 3 of 3 |
| 60 min (100) | 120 min (200) | 80 and 101 | 1,075 and 1,097 | 6 + 6 | 3 | 1 in each | **2 of 3** |

**The 120-minute case after a visible hour has 2 of the planned 3 samples, both under the assumed rate of 100 changes an hour.** It is the case that shows the owner's problem. Both values are given instead of a median. The third sample was not run. The other 120-minute case, with no visible session, has all 3.

Render probe: painting the full list of 1,089 rows from memory took 160 ms median and 241 ms max (n=15: 163, 159, 170, 170, 151, 173, 241, 151, 154, 156, 151, 160, 180, 153, 162).

### What the Before shows

- **The full reload is reproduced.** 100 changes in the visible hour plus 200 in the absence make 300 since the saved list's cursor. More than 200 makes the hub answer with a reset, and all 6 pages are read again over the network. The current list then takes about 1.1 seconds, three times the other cases.
- **No hidden change was applied.** Changes reads while hidden were 0 in every sample.
- **Every return re-read the list.** Even without a reset, all 6 saved pages were read and rendered again, so the current list took at least 319 ms.
- **Painting all rows is slow by itself.** 160 ms median is over the 100 ms aim set for this fix.

## Bounds after the change

- **While hidden:** at most one background read per 20 seconds for each view.
- **Changes read:** at most 200 different items a page and 10 pages a read. More than that continues on the next read, without a reset.
- **Not a retention limit:** the hub does not prune its change log, so a cursor does not expire with age. Only a cursor ahead of the hub makes the list reload from the hub's side.
- **Rows in the page:** past 500 matching rows, only those near the viewport.

## Raw Before samples

In `tailterm-artifacts/builder-2280253c/before/`:

| File | Case | SHA-256 |
|---|---|---|
| `s0/out.json` | session 0; 5, 30 and 120 min; render probe | `e83b9a701bc2c8d66bdfd55a53aa72c4f8f4c718d4c3e2a5fb3dd94ef9ef90a4` |
| `s60a5/out.json` | session 60; 5 min | `c8349789274eb620e6edb00091267877ba6681744cffe6172399df142588f64b` |
| `s60a30/out.json` | session 60; 30 min | `fd9b8127323b2568c1d82d7113484ffa893578c833cfa1c5d44f6bcb97742f1c` |
| `s60a120-1/out.json` | session 60; 120 min, first sample | `3873ba0b2fc7feea98df102d667b2df484c9f898b04c0d3b4b6662c2a5bbf647` |
| `s60a120-2/out.json` | session 60; 120 min, second sample | `748cb3b395701fbf051d63df9f6e7a31e7acb7b074bb6c5ba19c660d0740ac98` |
