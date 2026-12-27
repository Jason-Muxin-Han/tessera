# Testing

Tessera is verified by four independent kinds of test. Each of them found real
bugs while the engine was being written, which is the point of running them.

## Unit and model tests

- `internal/types`, `internal/codec`: value ordering, hashing, casts, key
  encoding. A test checks that `types.Compare` and the byte order of
  `codec.AppendKey` agree on random values, which is what lets an index scan and
  `ORDER BY` produce the same order.
- `internal/storage`: slotted pages, buffer pool eviction, log records,
  recovery, and randomized B+ tree and heap tests that compare every operation
  against an in-memory model and verify the tree's structural invariants.
- `internal/txn`: visibility, commit ordering, lock compatibility, deadlock
  detection and timeouts.
- `internal/sql`: a parser test over a corpus of statements, plus error cases.
- `internal/plan`: constant folding, predicate pushdown, join reordering, index
  selection, top-n sorts and sort elimination.
- `internal/engine`: end-to-end SQL behaviour — types, constraints, joins,
  aggregates, window functions, CTEs, transactions, DDL, `RETURNING`, vacuum,
  `EXPLAIN ANALYZE`, error messages and overflow pages.
- `internal/server`, `driver`: the wire protocol, the client and the
  `database/sql` driver, including pooled connections.

## Crash injection sweeps

`internal/engine/crash_test.go` injects a crash into the write-ahead log after
a chosen number of records, with an option to write the crashing record only
partially (a torn write). It then reopens the database, runs the consistency
checker and verifies that the recovered contents are exactly the transactions
whose commit was acknowledged.

Two workloads are swept:

- `TestCrashAtEveryLogRecord`: batches of inserts with a checkpoint in the
  middle. Every log record is a crash point, in both clean and torn mode.
- `TestCrashWithPageReuse`: inserts, deletes, `VACUUM` and re-inserts of
  deleted keys with a buffer pool small enough to force evictions, so that
  recovery has to rebuild the free page list and replay batches written by
  flushes.

The sweeps run until a pass completes without the fault ever tripping, so they
cover every record the workload writes. They are skipped under `-short`.

These sweeps found that page images logged for one transaction were applied
partially after a crash, which left a heap chain pointing at a page that had
never been written. The fix was to log images in batches that recovery applies
as a unit, and to never write a page whose contents are newer than its last
logged image.

## Differential testing against SQLite

`internal/engine/diff_test.go` generates a schema, data, a phase of data
changes and a stream of `SELECT` statements, runs them against both Tessera and
the `sqlite3` command line tool, and compares the results. The generator only
emits SQL whose meaning is unambiguous in both engines: integer and text
columns, no NULLs in the data, an `ORDER BY` that covers every output column
with an explicit `NULLS` clause, and no bare boolean expressions in the select
list. Query shapes include single table filters, inner and left joins, grouped
and global aggregates with `HAVING`, `IN`/`EXISTS`/scalar and correlated
subqueries, set operations, expression-heavy projections, CTEs, window
functions and `LIMIT`/`OFFSET`.

```sh
TESSERA_DIFF_SEED=7 TESSERA_DIFF_QUERIES=1000 go test -run TestDifferential ./internal/engine/
```

The test skips itself when `sqlite3` is not installed. It found two optimizer
and binder bugs: a grouped column lost its name, which broke qualified
references to a CTE built over a grouped query, and a predicate above an outer
join was folded into the join condition, which changed the result of a
`LEFT JOIN` whose `WHERE` clause mentioned the null-extended side.

## Concurrency and the race detector

`internal/engine/concurrent_test.go` runs sessions that transfer amounts
between accounts while writing a second table in opposite orders (so that the
lock manager has deadlocks to detect), sessions that insert into disjoint key
ranges while readers scan, and writers that update rows while `VACUUM` runs.
The invariants are that no amount is created or destroyed, that a reader never
observes a half-applied transfer, that a reader's row count never goes
backwards, and that the consistency checker is clean afterwards.

`go test -race ./...` runs the whole suite under the race detector. It found an
unsynchronised read of table statistics while writers updated them.

## Consistency checker

`Check` (exposed as `tessera check` and `DB.Check`) verifies page checksums,
heap chains, index structure, and that every live version is present in every
index that covers it and that no index entry points at a dead version. The
crash sweeps and the concurrency tests both use it, so a test that only checks
row counts cannot miss a structural problem.
