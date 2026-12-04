# Logs and start-up failures

For the operator: how to see why a role failed to start or why a failure happened while serving, and what the logs never record.

## Start-up failures

A role or operator command that cannot start prints `Not started:` (or `Not done:` for `account` commands) in fixed words naming which part failed — the configuration file, the address it listens on, the database, the identity provider setup, or a declared location — and why, then exits non-zero. Start-up failures never carry raw library error text; once configuration is read and `logs.detailed = true`, jellyscale also writes one log line carrying `detail`.

`jellyscale location check --config <file>` checks every declared location before rollout and reports why any location does not answer (such as a missing bucket, a rejected access key id or secret access key, refused access, the store's HTTP status and error code, an unresolved host name, a refused connection, or a TLS failure).

## Detailed logs

By default, runtime failure log lines carry the fixed cause (and for unexpected errors, the file and line where it was handled). To include each failure's own error text beside the line jellyscale logs today, set this key in the shared configuration file:

```
logs.detailed = true
```

`logs.detailed` is optional and defaults to `false`. Valid values are `true` and `false`.

**Turning detailed logs on needs a restart.** A restart may clear a transient failure while it is happening, so turn `logs.detailed = true` on before it is needed (for example, during a rollout or while investigating a recurring problem).

With `logs.detailed = true`:

- Immediate warning and error lines (and start failures after configuration is read) carry a `detail` field with the failure's own error text (with OAuth token endpoint responses reduced to `oauth2: HTTP <status> <code>` and all configured secrets replaced with `[secret]`).
- Counted per-minute lines (such as API and store faults) still emit at most one line per minute per failure kind and carry `detail` listing up to five distinct error texts seen during that minute, plus `and N more` if more than five occurred.

With `logs.detailed = false` (or omitted), the `detail` field is left off and logs stay unchanged.

## What is never logged

No log line or start failure ever carries a credential: configured secrets (the database password, identity client secret, seal key, and each location's S3 access key id and secret) are removed by value, and request credentials reach queries and errors only as hashes.

- With `logs.detailed = false` (the default), a log line carries only words the code names: never an error's text, a panic value, a film title or path, a store key, or a value from a request. Crashes log a runtime error message or Go type name with at most eight base-name stack frames (`file.go:line function`).
- With `logs.detailed = true`, `detail` carries the failure's own error text (and for crashes, the panic value's text), which may include film titles, paths, or values sent in a request. Read detailed logs before sharing or pasting them anywhere. Credentials are still never logged.
