package store

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The one connection keeps a page cache and memory map suited to a
// multi-gigabyte database, also after the open's migrations.
func TestOpenPageCache(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var cache, mapped int64
	if err := s.db.QueryRow(`PRAGMA cache_size`).Scan(&cache); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA mmap_size`).Scan(&mapped); err != nil {
		t.Fatal(err)
	}
	t.Logf("cache_size=%d mmap_size=%d", cache, mapped)
	if cache != -131072 {
		t.Fatalf("cache_size %d", cache)
	}
}

// readCalls is this process's read system calls so far, on Linux.
func readCalls() float64 {
	raw, _ := os.ReadFile("/proc/self/io")
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "syscr: "); ok {
			n, _ := strconv.ParseFloat(v, 64)
			return n
		}
	}
	return 0
}

// BenchmarkRepeatedReads rereads the same synthetic rows, about 87 MiB of
// pages, once warm. half maps only part of the file, as SQLite's 2 GiB map
// limit does with a larger database.
func BenchmarkRepeatedReads(b *testing.B) {
	for name, pragma := range map[string]string{
		"default":   `PRAGMA cache_size=-2000; PRAGMA mmap_size=0`,
		"cache":     `PRAGMA cache_size=-131072; PRAGMA mmap_size=0`,
		"mmap":      `PRAGMA cache_size=-2000; PRAGMA mmap_size=8589934592`,
		"both":      `PRAGMA cache_size=-131072; PRAGMA mmap_size=8589934592`,
		"half-mmap": `PRAGMA cache_size=-2000; PRAGMA mmap_size=44040192`,
		"half-both": `PRAGMA cache_size=-131072; PRAGMA mmap_size=44040192`,
	} {
		b.Run(name, func(b *testing.B) {
			s, err := Open(filepath.Join(b.TempDir(), "hub.sqlite"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			if _, err := s.db.Exec(`CREATE TABLE synthetic(id INTEGER PRIMARY KEY, body BLOB);
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<65536) INSERT INTO synthetic SELECT i,randomblob(1000) FROM n;
PRAGMA wal_checkpoint(TRUNCATE); ` + pragma); err != nil {
				b.Fatal(err)
			}
			scan := func() {
				var n int64
				if err := s.db.QueryRow(`SELECT count(*) FROM synthetic WHERE substr(body,1,1)=x'00'`).Scan(&n); err != nil {
					b.Fatal(err)
				}
			}
			scan()
			before := readCalls()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				scan()
			}
			b.ReportMetric((readCalls()-before)/float64(b.N), "reads/op")
		})
	}
}
