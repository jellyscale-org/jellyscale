# Logs and start-up failures

For the operator: how to see why a role failed to start or why a failure happened while serving, and what the logs never record.

## Start-up failures

A role or operator command that cannot start prints `Not started:` (or `Not done:` for `account` commands), naming which part failed — the configuration file, the address it listens on, the database, the identity provider setup, or a declared location — and why, then exits non-zero. Start-up failures and non-counted runtime lines appear at once.

`jellyscale location check --config <file>` checks every declared location before rollout and reports why any location does not answer (such as a missing bucket, a rejected access key id or secret access key, refused access, an unresolved host name, a refused connection, or a TLS failure).

## Detailed logs

By default, runtime failure log lines carry the fixed cause (and for unexpected errors, the file and line where it was handled). To include the underlying cause beside each logged failure, set this key in the shared configuration file:

```
logs.detailed = true
```

`logs.detailed` is optional and defaults to `false`. Valid values are `true` and `false`.

**Turning detailed logs on needs a restart.** A restart may clear a transient failure while it is happening, so turn `logs.detailed = true` on before it is needed (for example, during a rollout or while investigating a recurring problem).

With `logs.detailed = true`:

- Immediate warning and error lines carry a `detail` field naming the underlying cause (for example, `database: dial tcp: connect: ECONNREFUSED`, `SQLSTATE 42P01`, `HTTP 400: the identity provider rejected jellyscale's client id or client secret (invalid_client)`, or `S3 GetObject: HTTP 403: secret access key rejected (SignatureDoesNotMatch)`).
- Counted per-minute lines (such as API and store faults) still emit at most one line per minute per failure kind and carry `detail` listing up to five distinct causes seen during that minute, plus `and N more` if more than five occurred.
- Known error codes from the identity provider and from S3 stores are turned into words you can act on; a code jellyscale does not know is shown as the raw code.
- If a failure comes from an error type jellyscale has not named, `detail` prints its Go type name beside the source location already logged.

With `logs.detailed = false` (or omitted), the `detail` field is left off and logs stay unchanged.

## What is never logged

Whether `logs.detailed` is `true` or `false`, no log line carries a film's title or path, a store key, a credential or secret, or a value taken from a request. A crash is always logged as a crash with a safe cause and at most eight base-name stack frames (`file.go:line function`), never the raw panic value or local file paths.
