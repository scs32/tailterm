# Returning to Bugs after an absence, 2026-11-02

Bug `wi_faa1b0c32280253c`, work order #56816 (amendment #66544). It measures the time to a painted, current Bugs list on returning from another tab after 5, 30 and 120 minutes away, in WebKit on the owner-sized fixture (1,089 bugs).

## Status of this report

- **Before: complete, with one sample missing.** It uses only the samples recorded on 2026-11-03 UTC. No new Before capture runs (amendment #66544).
- **Some product edits were made before this baseline was finished.** The order said to measure first. The builder began uncommitted hub edits in another worktree at about 03:19 UTC, before the first capture started at 03:24 UTC, and began client edits after 03:22 UTC. The captures did not contain them: every one ran from a separate, clean worktree at `6dfec589`, whose product code is tasks-hub `9a5f426e` plus this harness. The owner's delegate accepted this with conditions (#57615): the slip is stated here and in the acceptance, and the edits are revised if the measured times change the approach.
- **After: complete.** Measured on 2026-12-25 UTC at `da7f055c17a4d0d4275243ca9a3fa6f5ccde85c8`, after the first review round and before the final one, with the same cases and sample counts as Before.

## Method

The harness is `tests/measure/work-items-fetch.mjs`, phase `return`. The page uses the real views, cached client and local store, with an in-page synthetic hub. No live hub, profile or item text is read.

1. Bugs is opened and its full list is read.
2. It stays open for the visible session (0 or 60 minutes) while bugs change.
3. The page switches to another tab for the absence while bugs change.
4. It returns to Bugs. "First row" is the first painted row. "Current list" is the first paint with a row for every bug and the new title on every changed one.

Assumptions and settings:

- **Change rate: 100 different bugs an hour. This is assumed, not measured from the live hub.** 5, 30 and 120 minutes give 8, 50 and 200 changes.
- The clock is compressed 60 times: one second stands for one minute. The cached client's 20-second refresh interval is not compressed. The hidden view's 20-second read interval, which only the After code has, is compressed with the clock, to 333 ms.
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
- The product code under the change is newer: Before is tasks-hub `9a5f426e`, After is this change on tasks-hub `fa79cd3c`. In the files this change owns under `client/`, the only difference between those two bases is a 19-line repaint fix in `client/work-items-view.js`.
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

## After

Milliseconds, same columns as Before, plus when the hub had answered the last changes read of the return.

| Visible session (changes) | Absence (changes) | First row, median / max | Current list, median / max | Changes answered, median / max | Pages, network + saved | Changes reads | Resets | Samples |
|---|---|---|---|---|---|---|---|---|
| 0 min (0) | 5 min (8) | 39 / 59 | 39 / 71 | 220 / 221 | 0 + 0 | 2 | 0 | 3 of 3 |
| 0 min (0) | 30 min (50) | 40 / 54 | 40 / 54 | 219 / 220 | 0 + 0 | 2 | 0 | 3 of 3 |
| 0 min (0) | 120 min (200) | 49 / 58 | 60 / 70 | 226 / 229 | 0 + 0 | 2 | 0 | 3 of 3 |
| 60 min (100) | 5 min (8) | 41 / 60 | 41 / 60 | 220 / 222 | 0 + 0 | 2 | 0 | 3 of 3 |
| 60 min (100) | 30 min (50) | 43 / 59 | 43 / 69 | 219 / 227 | 0 + 0 | 2 | 0 | 3 of 3 |
| 60 min (100) | 120 min (200) | 53 and 17 | 53 and 17 | 223 and 203 | 0 + 0 | 2 | 0 | **2, as Before** |

Current list beside Before (median, or both values where there are two):

| Visible session | Absence | Before | After |
|---|---|---|---|
| 0 min | 5 min | 336 | 39 |
| 0 min | 30 min | 334 | 40 |
| 0 min | 120 min | 323 | 60 |
| 60 min | 5 min | 321 | 41 |
| 60 min | 30 min | 348 | 43 |
| 60 min | 120 min | 1,075 and 1,097 | 53 and 17 |

**The 120-minute case after a visible hour has 2 samples on each side. The Before has 2 of its planned 3, at an assumed 100 changes an hour, and the After repeats that count.**

### What the After shows

- **No full reload.** All 17 samples had 0 resets and 0 page reads, from the network or from saved data, both while hidden and on return.
- **The list is painted from memory.** The slowest current list was 71 ms. The slowest Before was 1,097 ms.
- **The current list is checked on fewer rows than Before.** 21 rows were in the page, not 1,089. The changes-answered column, about 0.2 seconds, is when the rows off screen are known to be current. Before did not record it.
- **The whole list was right.** Scrolling it to its end found 0 missing bugs and 0 old titles in every sample.
- **Hidden changes were applied.** There was one read for each change while hidden (8, 50 and 200). At the assumed rate a change comes every 36 seconds, slower than the limit of one read per 20 seconds.
- **Paging past 200 changes was not measured here.** The hidden reads kept the cursor close, so no return had a long backlog. The browser and hub tests cover that path.

### Render probe: 2 of 15 values missing

The probe changes a project's goal while Bugs is open and times the repaint. It ran 15 times, as Before: 21, 111, 113, 125, -1, 87, 14, 12, 132, -1, 66, 120, 17, 15, 13. A -1 is a probe with no measured repaint. The other 13 have a median of 66 ms and a max of 132 ms. Before was 160 ms median and 241 ms max, with none missing. After paints only the rows near the viewport, so the two are not the same work.

The cause of the two missing values is not proven. The likely one is the cached client's project refresh, which this change does not touch. It runs on a 20-second timer and skips a turn when the last refresh was just under 20 seconds ago, so a project update can take up to 40 seconds to show. The probe always waits on that timer, because it sends a bug notice; a real project change sends a project notice, which marks the projects for refresh at once. The probe stops waiting at 30. The length of the hold fits two such waits. The probe does not time a return, and no return sample was affected.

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

## Raw After samples

In `tailterm-artifacts/builder-2280253c/after/`. Six exclusive host holds, run in this order by one script, with no failed or repeated hold:

| File | Case | SHA-256 |
|---|---|---|
| `s0a5a30/out.json` | session 0; 5 and 30 min; render probe | `4fa982f445314762d9f4e1701cbf11a0ca64f306bd42533e90225f62d42243ba` |
| `s0a120/out.json` | session 0; 120 min | `27ca4e136b3df119bc45344e197d9ec2653ba4e7877204dcf1384aadba503668` |
| `s60a5/out.json` | session 60; 5 min | `6b27cdc222dbd3ae9356f0244df4d4d605be6c966601dc1ba4d6e2114dabbd56` |
| `s60a30/out.json` | session 60; 30 min | `febf06ead42be8ee4224061e9728ea52ddb747e5f1fa15f440c455af9b1aa9f9` |
| `s60a120-1/out.json` | session 60; 120 min, first sample | `1bc8b99f5d06257d01e2f6d0aabf5f35a746f969f13d393667c1ad45c0c34d5f` |
| `s60a120-2/out.json` | session 60; 120 min, second sample | `47eb31d220ec9a335901ea72db51580328500388366e335bb31b45117d9001f7` |

Before ran session 0 as one hold. After split it in two, because that hold had nearly reached its time cap.
