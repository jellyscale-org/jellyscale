# Platform

Not a domain. What every domain uses and no domain owns: the database, the stores, metrics, configuration and roles. Every task reads this file.

## Words

- **Role:** what a process does: `api`, `stream` or `worker` (ARCHITECTURE.md).
- **Store:** a POSIX or S3-compatible backend, reached only through the store interface.
- **Hint:** a wakeup sent through Postgres. It may be lost.

## Must not

Hold domain logic. Leak a backend's types or credentials.

## Rules

1. No process keeps state another replica needs. What a process holds in memory is safe to lose.
2. Anything a replica does at startup is safe when every replica does it at the same instant.
3. Work that must happen once uses a lease or a lock.
4. Processes share state only through Postgres and the stores.
5. Migrations are forward-only and an applied one is never edited. A change of a stored shape converts the rows in place, keeping every identity. When older code would misread the new shape or write the old one, it also raises `minimum_revision`, so no older binary starts against the database. A removal ships in a later merge than the code that stops using it, and the test installation runs that earlier merge before it takes the removal, so an upgrade never breaks a replica still on the old code. Once there are releases, a removal waits one release instead.
6. Client input reaches SQL only as bound parameters. Sort keys come from an allowlist.
7. Every consumer of hints also polls, so a lost hint only adds delay. A hint is never sent inside a data transaction.
8. Local disks and object storage behave the same at the store interface. One conformance suite proves it against both kinds. The one difference: disk refuses writing or deleting a folder's key; object storage can't see one, and the server builds no such key.
9. Store credentials come from the environment. A stored or logged location never holds a secret, and one that does is refused at startup.
10. A path built from a key can't leave its store's root.
11. Nothing fails silently: every failure is reported with its reason.
12. A design states what it costs in network, storage and database as well as CPU, at the scale the product names.
13. Work a role must finish before it serves is done before it reports ready.
14. Every connection ends a transaction left idle for more than 5 s (`idle_in_transaction_session_timeout`, set by a statement when it connects), so that a frozen, suspended or cut-off machine keeps no idle transaction's locks. A claim whose transaction was ended has failed: the worker logs it and tries again. A save a person depends on, such as what a sign-in check learned, is run again when its transaction was ended, and so must be safe to run twice. A write that replaces what a process read earlier, such as a renewed token, replaces only what it read, so a process that resumes late writes nothing over newer work.
15. A role serving stored bytes streams them from the store to the response and never holds a whole file in memory. A slot that limits store reads is released once the store has answered, never held while a client reads. A send is limited by the number open at once and by a deadline on progress, never by a total time, so a slow viewer gets the whole file and a client that stops reading is cut.
16. A role that serves bytes checks its open-file limit at start, and refuses to start when its hard open-file limit is below 4,096, with `Not started: the open-file limit is {hard}; jellyscale stream needs 4,096.`
17. Ranges of stored bytes are answered by Go's `http.ServeContent`. A `Range` header naming more than 8 ranges is ignored and the whole file is sent. A range past the end is Contract's `invalid-range` refusal, never `ServeContent`'s own text.
