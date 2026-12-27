# Architecture

This document describes how Tessera is put together, from the page format up
to the wire protocol, and spells out the two protocols that have to be exactly
right: durability and visibility.

## Values and encoding

`internal/types` defines the value model: `NULL`, `BOOLEAN`, `INTEGER`,
`FLOAT`, `TIMESTAMP`, `DATE`, `TEXT`, `BLOB`. `Compare` implements the total
order

```
NULL < BOOLEAN < INTEGER < FLOAT < TIMESTAMP < DATE < TEXT < BLOB
```

which is identical to the byte order produced by `codec.AppendKey`. That
equality is what makes a B+ tree range scan and `ORDER BY` agree, and it is
checked by tests that compare both orders on random values. Comparisons between
`INTEGER` and `FLOAT` go through `CompareNumeric`; the binder inserts a cast so
that SQL comparisons never mix the two.

Row payloads are encoded with `codec.EncodeTuple`, which keeps variable-length
columns prefixed by their length so that a prefix decodes to a valid shorter
row.

## Pages

A page is 4 KiB with a 40-byte header (type, slot count, cell area bounds, page
id, last log sequence number, chain links, checksum) and a slot directory of
6-byte entries (offset, length, generation). Cells grow downwards from the end
of the page; the slot directory grows upwards.

The generation stored in each slot is what makes stale row identifiers safe: a
row id carries the generation it was created with, and a lookup that finds a
different generation knows the slot has been reused.

## Buffer pool

Each cached page has a reader-writer latch, handed out through a `Handle`. The
rules are:

- A caller holds a page latch only between `Fetch`/`NewPage` and `Release`.
- A caller never holds two page latches at once. That is what lets the pool
  latch a whole set of pages in page id order.
- A caller does not call back into the pool while holding a latch, so the lock
  order is always pool mutex → page latch.

Two durability rules constrain what the pool may write:

- A page is written to the data file only while its contents still equal the
  last image written to the log. Anything newer would put unlogged bytes on
  disk.
- A frame whose newest contents are not in the log yet is never evicted. When
  the pool is full of such frames it logs them as one batch and writes them,
  rather than dropping a single page whose neighbours are not durable.

## Write-ahead log

The log is a sequence of records

```
magic uint32 | lsn uint64 | type uint8 | length uint32 | crc32 uint32 | payload
```

with these types: `Begin`, `Commit`, `Abort`, `PageImage`, `Checkpoint`,
`BatchBegin`, `BatchEnd`.

Page images are appended in batches. A batch opens with `BatchBegin(count)`,
carries `count` page images and closes with `BatchEnd(count)`. Recovery applies
a batch only when it is complete: a crash in the middle of an append can leave
a torn prefix of a transaction's pages, and applying half of them would leave
page chains pointing at pages that were never written. The batch is taken with
every participating page latched, so it holds one consistent set of images.

Tessera uses physical redo with full page images. That is idempotent and needs
no undo, because MVCC hides uncommitted versions: a version whose creator never
reached the commit table is invisible no matter what the page looks like.

## Pager, checkpoint and recovery

The pager owns page allocation, the meta pages and the checkpoint protocol. The
two meta pages alternate; each carries a sequence number, the checkpoint LSN,
the next transaction id, the garbage collection watermark, the page count and
the root of the state chain (catalog, commit table, free pages).

A checkpoint:

1. logs a batch of every modified page and writes every page whose contents
   still equal its logged image;
2. freezes appends, so that no record can slip in between;
3. verifies that no page differs from the data file — if a writer modified a
   page in the meantime, it releases the freeze and goes back to step 1;
4. writes a new state chain and flips the meta page;
5. truncates the log and frees the previous state chain.

A crash at any point leaves either the old meta page with a complete log, or
the new meta page with a complete data file.

Recovery reads the newest valid meta page, loads the state chain, replays every
complete batch with an LSN above the checkpoint LSN (skipping pages whose
on-disk LSN is already newer), discards incomplete batches, and then rebuilds
the free page list by scanning page types. Deriving the free list from the
pages beats trusting a saved list, because a crash can leave a saved list naming
pages that have since been handed out again.

State pages are written straight to the data file and stamped with the next
LSN, so that recovery never overwrites them with an older image.

An advisory lock on the data file keeps a second process (or a second opener in
the same process) from corrupting it.

## Heap

The heap stores row versions. A version is a cell holding an MVCC header
(`xmin`, `xmax`, flags) and the encoded row. Versions are only ever appended;
an update stamps `xmax` on the old version and inserts a new one. Wide columns
move to overflow page chains, and the heap keeps a free space map plus a chain
of pages so that inserts can find room without scanning.

## B+ tree

Indexes are B+ trees whose leaf entries are `(encoded key, row id)` pairs, so
one key can map to many row ids and range scans return rows in key order.
Internal nodes store separators and child pointers, with the leftmost child in
the page's auxiliary field. Splits cascade upwards and grow a new root; merges
fold a node into its left sibling and keep the separator that routes to the
right node's leftmost child. Index keys are capped at a quarter of a page so
that a freshly split node always has room for the separator the split produced.

`Check` verifies node types, key order, the bounds implied by separators,
uniform leaf depth and the leaf chain.

## Transactions and visibility

Every version records the transaction that created it (`xmin`) and the one that
superseded it (`xmax`). Commits receive a commit sequence number (csn) that
increases monotonically, and a snapshot is the csn current when it was taken
plus one. A version is visible when

```
xmin committed with csn < snapshot.csn   AND   xmax is 0 or committed with csn >= snapshot.csn
```

with the two special cases of a transaction reading its own writes. Because
the csn is assigned at commit time, commit order and visibility order agree even
though transaction ids are assigned at begin time.

Isolation levels:

- `REPEATABLE READ` (default): one snapshot per transaction.
- `READ COMMITTED`: a fresh snapshot per statement.
- `SERIALIZABLE`: a global exclusive lock for the duration of the transaction,
  with the snapshot taken once the lock is held.

Writers take an exclusive lock on each table they modify and hold it until
commit or rollback; readers take no locks. The lock manager keeps a wait-for
graph and reports a deadlock to the transaction whose wait closes a cycle, so
the engine can roll it back. Upgrades jump the queue so that a stream of shared
locks cannot starve them.

Because a transaction reads under its snapshot but writes under a lock, an
update can find that the version it read has been superseded by a transaction
that committed in the meantime. Tessera checks that the target version is still
current and returns a retryable error (`could not serialize access`) instead of
writing, which is what keeps an update from being silently lost.

## Garbage collection

`VACUUM` walks every table. A version whose creator and deleter have both
committed below the oldest active snapshot is resolved: its outcome is recorded
in the version's flags, dead versions are removed, their index entries are
deleted and empty heap pages are unlinked and freed. Once every version below
the watermark has been resolved, the commit records that explain them are
pruned. Rollback needs no undo at all: versions created by an aborted
transaction stay invisible forever and versions it stamped stay visible, and
garbage collection removes both later.

## Catalog

The catalog holds tables, columns (including dropped columns, which keep their
slot so that the physical layout never shifts), indexes, views, constraints and
statistics. It is encoded into the checkpoint state, and a transaction that
performs DDL works on a private copy that becomes visible at commit.

## SQL front end

- `internal/sql`: a lexer and a Pratt parser producing an AST for `SELECT`
  (with joins, subqueries, CTEs, window functions and set operations),
  `INSERT`/`UPDATE`/`DELETE` with `RETURNING`, DDL, transaction control,
  `EXPLAIN`, `ANALYZE`, `VACUUM` and `SHOW`.
- `internal/plan`: the binder resolves names, checks types and builds a logical
  plan; the optimizer folds constants, pushes predicates (converting an outer
  join to an inner one only when a predicate rejects the null-extended side),
  pushes projections, reorders joins with dynamic programming over a cost model
  fed by catalog statistics, chooses index scans and index nested loops, turns
  a sort plus limit into a top-n sort and eliminates sorts that an index already
  provides. `Explain` renders the result.
- `internal/exec`: a volcano model with sequential and index scans, nested
  loop, hash and index nested loop joins, hash and sort aggregation, external
  merge sort, top-n, distinct, set operations, window functions, materialization
  for CTEs and correlated subqueries, and the DML operators.

## Wire protocol and driver

`internal/wire` frames messages as `kind | length | payload`. A request is a
query string; a response is a row description, data rows, a command tag and a
ready frame, with errors delivered as an error frame. The client decodes values
using the column's SQL type, and the `database/sql` driver maps one connection
to one session. Because a pool may open several connections to one file, the
driver shares a single open database per path and closes it when the last
connection goes away.
