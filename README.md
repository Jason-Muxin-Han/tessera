# Tessera

Tessera is a relational database engine written from scratch in Go, with no
third-party dependencies. It has its own storage engine (slotted pages, buffer
pool, write-ahead log, B+ trees, MVCC heap), its own SQL front end (lexer,
parser, binder, cost-based optimizer), its own executor, a TCP server with a
binary wire protocol, a Go client and a `database/sql` driver.

> 简介：Tessera 是一个从零实现的关系型数据库引擎（纯 Go，零第三方依赖），
> 包含存储引擎、事务与 MVCC、SQL 解析与优化器、执行器、网络服务与驱动。

## Features

- **Storage**: 4 KiB slotted pages with per-slot generations, a clock-sweep
  buffer pool with per-page latches, physical page-image redo logging in atomic
  batches, ping-pong meta pages and a crash-safe checkpoint protocol.
- **Indexes**: B+ trees with multi-value keys, splits, merges and forward and
  backward range scans; unique and non-unique secondary indexes.
- **Transactions**: append-only MVCC with commit sequence numbers, snapshot
  isolation (`REPEATABLE READ`, the default), `READ COMMITTED` and
  `SERIALIZABLE`; table-level two-phase locking for writers with wait-for-graph
  deadlock detection; write-conflict detection that reports a retryable error
  instead of losing an update.
- **SQL**: joins (inner, left, cross), subqueries (`IN`, `EXISTS`, scalar,
  correlated), common table expressions including `WITH RECURSIVE`, aggregates
  with `FILTER`, `GROUP BY`/`HAVING`, window functions, set operations,
  `DISTINCT`, `ORDER BY ... NULLS FIRST|LAST`, `LIMIT`/`OFFSET`, `RETURNING`,
  `EXPLAIN` and `EXPLAIN ANALYZE`, views, `ALTER TABLE`, and about forty scalar
  functions.
- **Maintenance**: `VACUUM` (garbage collection of dead versions and index
  entries), `ANALYZE` (histograms and distinct counts) and a consistency
  checker that verifies page checksums, heap chains, index structure and
  index/heap agreement.
- **Interfaces**: an embedded Go API, a CLI (`shell`, `exec`, `serve`, `check`,
  `bench`), a TCP server, a client package and a `database/sql` driver.

## Quick start

```sh
go build -o tessera ./cmd/tessera

./tessera exec app.tessera "CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
                           INSERT INTO users VALUES (1, 'ann'), (2, 'bob');
                           SELECT * FROM users ORDER BY id"
./tessera shell app.tessera      # interactive shell
./tessera check app.tessera      # consistency check
./tessera serve app.tessera 7432 # TCP server
```

Embedded use:

```go
db, err := tessera.Open("app.tessera", tessera.Options{Sync: true})
conn := db.Conn()
res, err := conn.Query("SELECT name FROM users WHERE id = 1")
for _, row := range res.Rows {
	fmt.Println(row[0])
}
```

`database/sql`:

```go
import _ "github.com/Jason-Muxin-Han/tessera/driver"

db, err := sql.Open("tessera", "app.tessera")
rows, err := db.Query("SELECT id, name FROM users ORDER BY id")
```

## Architecture

```
                    SQL text
                       |
        +--------------+--------------+
        |  sql      lexer, parser     |  AST
        +--------------+--------------+
                       |
        +--------------+--------------+
        |  plan     binder, optimizer |  logical plan, statistics, EXPLAIN
        +--------------+--------------+
                       |
        +--------------+--------------+
        |  exec     volcano operators |  scans, joins, aggregates, sorts, DML
        +--------------+--------------+
                       |
        +--------------+--------------+
        |  engine   sessions, DDL,    |  catalog, constraint checks, GC
        |           vacuum, check     |
        +--------------+--------------+
                       |
        +--------------+--------------+
        |  txn      snapshots, csn,   |  visibility, table locks, deadlock detection
        |           lock manager      |
        +--------------+--------------+
                       |
        +--------------+--------------+
        |  storage  heap, B+ tree,    |  slotted pages, buffer pool, WAL, pager,
        |           pager             |  checkpoint and recovery
        +--------------+--------------+
                       |
                 data file + log
```

`docs/architecture.md` describes each layer, the durability protocol and the
visibility rules. `docs/testing.md` describes how the engine is verified.

## Durability in one paragraph

Page images are appended to the log in batches that recovery applies as a unit
or not at all, so a crash in the middle of a commit cannot leave half a
transaction behind. A page reaches the data file only while its contents still
equal its last logged image, which keeps the write-ahead rule intact without
ever putting unlogged bytes on disk. A checkpoint freezes appends, verifies
that no page differs from the data file, writes a new state chain, flips the
meta page and only then truncates the log. The free page list is rebuilt from
page types during recovery rather than trusted from a saved list. Uncommitted
versions need no undo: they stay invisible because their transaction never
reaches the commit table.

## Testing

```sh
go test ./...                 # everything, including the crash sweeps
go test -short ./...          # skips the two full crash sweeps
go test -race -short ./...    # race detector
TESSERA_DIFF_SEED=7 TESSERA_DIFF_QUERIES=1000 go test -run TestDifferential ./internal/engine/
```

The suite includes randomized B+ tree and heap tests against a model, a crash
injection sweep that crashes at every log record (clean and torn writes) and
checks atomicity and structural consistency after recovery, a differential test
that runs generated SQL against SQLite and compares results, concurrency tests
with deadlocks and write conflicts, and the consistency checker.

## Benchmarks

`tessera bench` on an Apple M-series laptop, single thread, `Sync` off:

| workload                          | throughput        |
|-----------------------------------|-------------------|
| insert 50 000 rows                | ~57 000 rows/s    |
| update 5 000 rows                 | ~46 000 rows/s    |
| point lookups (one statement each)| ~5 000 lookups/s  |
| range scans of 1 000 rows         | ~37 scans/s       |
| group by over 50 000 rows         | 1 000 groups in 34 ms |

Point lookups are dominated by per-statement overhead: every autocommit
statement begins and commits a transaction, which appends two log records and
plans the statement from scratch.

## Limitations

- No query parameters or prepared statements; statements are planned when they
  run.
- `FOREIGN KEY` is rejected rather than enforced; `CHECK`, `NOT NULL`, `UNIQUE`
  and primary keys are enforced.
- Writers take table-level locks, so write throughput does not scale with the
  number of writing sessions.
- No `SAVEPOINT`, no `RIGHT`/`FULL OUTER JOIN` in the binder, no triggers, no
  stored procedures.
- One process may open a database file at a time; the engine takes an advisory
  lock on it.
- Recovery scans every page to rebuild the free list, so opening a large
  database costs one sequential read of the file.

## Repository layout

```
cmd/tessera      command line tool
tessera.go       public embedded API
client/          TCP client
driver/          database/sql driver
internal/types   value model, total order, casts
internal/codec   order-preserving key encoding, row encoding
internal/storage pages, buffer pool, WAL, pager, B+ tree, heap
internal/txn     snapshots, commit sequence numbers, locks
internal/catalog schema and statistics
internal/sql     lexer and parser
internal/plan    binder, logical plan, optimizer, EXPLAIN
internal/exec    operators
internal/engine  sessions, DDL, DML, vacuum, consistency check
internal/wire    wire protocol
internal/server  TCP server
```

## License

MIT. See [LICENSE](LICENSE).
