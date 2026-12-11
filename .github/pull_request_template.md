## What and why

<!-- What a viewer or operator gets, and the task or issue it belongs to. -->

## How it was verified

<!-- Commands run and their results: the whole of every package the change touches. For a player's behaviour, which player. -->

## Client contract impact

<!-- Select the applicable option(s). Consider API schemas, playback behavior, media delivery, authorization, and compatibility with Octave. -->

- [ ] No client-facing contract or capability change
- [ ] Adds a client-facing capability
- [ ] Changes an existing client-facing contract or behavior
- [ ] Introduces a compatibility or breaking change

**Impact:** <!-- If there is a client-facing change, summarize affected clients, compatibility/fallback expectations, and whether adoption is required or optional. -->

**Contract reference:** <!-- Link the proposed or published API contract changes, or explain why none apply. -->

**Coordination:** <!-- Link the Jellyscale Linear issue and any Octave capability-adoption issue, or state why no client handoff is needed. A proposed PR is not a released capability. -->

## Checklist

- [ ] Keeps the rules in [DOMAINS.md](../DOMAINS.md) and its domain files, or changes one with a reason
- [ ] Tests would fail without this change, and none tests a document or a test tool
- [ ] A changed fact in `docs/engine/` is changed there
- [ ] Nothing private: no names, credentials, real titles or paths
