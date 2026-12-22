# Hub SQLite page reads

Bug `wi_5edfde471dd76bb7` revision 1, work order #65132. The evidence and scope
are in [the order](hub-page-reads-order.md).

The store opens its one connection with a 128 MiB page cache and an 8 GiB memory
map request. SQLite lowers the map to its compiled limit, just under 2 GiB, so
the cache also covers pages of a larger database that lie past the map.

`BenchmarkRepeatedReads` rereads about 87 MiB of synthetic rows, once warm.
Linux amd64 virtual machine, 20 iterations, 2026-12-22:

| Setting | ms per scan | read calls per scan |
|---|---:|---:|
| SQLite default (before) | 47.4 | 16,424 |
| cache only | 26.0 | 0.1 |
| map only | 21.7 | 0.1 |
| both (after) | 22.2 | 0.1 |
| map covering half the file | 31.9 | 6,157 |
| map covering half, plus cache (after, large database) | 23.7 | 0.1 |

Limits: this measures the store connection with a repeated scan, not each HTTP
route, and not ZFS. The live queries behind most of the reads are not
identified. A working set larger than the cache and map would still be read
again. Compare the hub's CPU and minute timing lines before and after a release.

The cache can add up to 128 MiB of process memory, against the container's
512 MiB limit (117 MiB in use on 2026-12-22).
