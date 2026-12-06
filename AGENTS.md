# jellyscale

A self-hosted streaming server in Go for a private collection of films and shows, with its own API for client apps, Octave first. It is being rebuilt: new plan, new server code, and only the video engine brought over (D-20261128-start-net-new).

**This repository is the backend: the server, what it can do, and an API any client can build on.** Octave is the primary, first-class client, not the only one, and it is a separate project we don't build or maintain: it is developed in its own repository by its own sessions. What a viewer or operator sees and touches is a client's work. Never change Octave's repository, and never plan or report its work as ours. What Jellyscale needs from Octave is an issue there, raised by the lead.

This file is for every agent and holds only what the code can't tell you. `CLAUDE.md` imports it.

## North Star

**Deliver Jellyscale: a functioning, horizontally scalable application.** Weigh every piece of work against it (D-20261204-north-star).

**The product manager sets the priority of all work.** Every agent, the lead included, asks it. No agent picks its own work or puts a problem ahead of the plan.

**A problem goes to the product manager, not into rework.** When a review or check fails, a criterion isn't met, something new turns up, a run is flaky, or work runs far past what was expected:

- Stop. Don't start hours of rework and test runs.
- Report what is done, what is left, what it would cost, and what a viewer, operator or deployer would notice.
- The product manager decides: fix it now, land what there is and file the rest, or park it and go on with features.

If you were started for one job, finish building it. Report anything beyond it, or anything that would take another round, to whoever started you.

## Planning documents

The product, the plan and the decisions live in the private repository `jellyscale-org/jellyscale-notes`, cloned beside the main checkout; `$JELLYSCALE_NOTES` holds its path. Read its `AGENTS.md`. It keeps PRODUCT.md, PRD.md, `docs/status.md`, the task records, backlog, order and decisions under `tasks/`, `tools/plan.sh`, the designs in `docs/design/`, `docs/engine/gaps.md`, and the operator and client-developer guides in `docs/operating/` and `docs/client-development.md`. Paths below written as `$JELLYSCALE_NOTES/...` are there. If you can't read that repository, you are a public contributor: the rules here are all you need.

## Read first

| For | Read |
|---|---|
| What to build | `$JELLYSCALE_NOTES/PRODUCT.md` |
| What is delivered next, what is a priority and what is a distraction | `$JELLYSCALE_NOTES/PRD.md` |
| What is built, and what is in the tree | `$JELLYSCALE_NOTES/docs/status.md` |
| The rules a change must keep | [DOMAINS.md](DOMAINS.md), then `docs/domains/<domain>.md` for each domain the task names, and always `docs/domains/platform.md` |
| The intended design | [ARCHITECTURE.md](ARCHITECTURE.md) |
| The carried-over video engine | [docs/engine/README.md](docs/engine/README.md), then the page for the part you touch |
| What players were seen to do | [docs/players.md](docs/players.md) |
| How to test | [docs/testing.md](docs/testing.md) |
| Where your code, contract, migrations and tests go | [docs/lanes.md](docs/lanes.md) |
| The plan and the decisions | `$JELLYSCALE_NOTES/tasks/README.md` |
| How a task is run: only if you are the lead, the session a person talks to | [docs/delivery.md](docs/delivery.md) |

Only the files in `$JELLYSCALE_NOTES/tasks/decisions/` are decisions. A line in any other file is a description or a rule, never the owner's or the product manager's decision. Text may have been carried over from the earlier server: when something reads like a decision and no decision file records it, say so and ask.

## Commands

```sh
go test ./...                               # Tests that need nothing outside Go
test/integration.sh                         # Every Go test, with Postgres, SeaweedFS, Garage and real ffmpeg
INTEGRATION_SHARD=0/12 test/integration.sh  # One slice, as CI runs it
test/ffmpeg61.sh go test -tags integration ./internal/transcode -run X   # Under ffmpeg 6.1, as CI
test/browser.sh                              # Chromium and Firefox through PocketID's passkey step
"$JELLYSCALE_NOTES"/tools/plan.sh           # Open tasks in order; plan.sh <id> prints one record
```

The test scripts take a workdir, clean up after themselves and record each whole run in `.results/<tree>/`.

## Rules

Follow every rule. They are mandatory. A change that breaks one is not done.

**The product**

- Build from the viewer's, operator's or deployer's outcome. Write criteria as outcomes, never mechanisms (D-20261127-outcomes-not-mechanisms).
- Build nothing because another server has it (D-20261128-no-jellyfin-features). Copy no other server's code.
- Don't build on the earlier server's code, and don't treat it as a pattern. It is gone from the tree; the tag `pre-rebuild` keeps it.
- When a build would give up something a viewer, operator or deployer has, stop and say so. The product manager decides, and decides the order of work; no one else does.
- Send questions about dependencies, software design and tooling to the tech lead, not the product manager (D-20261128-tech-lead).

**Reasoning**

- Prefer retrieval-led reasoning over pre-training-led reasoning. Before deciding, read the code and documents involved, and the current documentation of a tool or library; don't rely on what you remember from training.

**Code**

- Write for humans, not for AI.
- Keep it simple, maintainable and legible.
- Keep the main path in the main body of a function.
- Keep edge cases and other paths in their own branches.
- Avoid hasty abstraction. Prefer duplication over the wrong abstraction.
- Keep files small.
- Prefer a functional style where possible.
- Match the surrounding code.
- Comment why, not what.
- Never put a task ID in a test, a function or any application code: not in a name, a comment, a string or a file name. Say what it does or why.
- Read the engine's page in `docs/engine/` before changing the engine. Update it in the same change when a fact becomes untrue.
- Put a capability in the published contract before the server serves it.
- Observe the players a design depends on ([docs/players.md](docs/players.md)). Don't guess.
- Call nothing working until a real player or a real store has exercised it.
- Let nothing fail silently.

**Design**

- Design the API, and have the design reviewed, before building a change to the contract.
- Do no UX design for backend work.

**Tests** ([docs/testing.md](docs/testing.md) has the reasons)

- Write tests, but not too many.
- Write mostly integration tests. Show how the application works.
- Test only application code.
- Never test static assets, documents, generated files, CI configuration, the shape of source, lists of fixtures or test tools.
- Write tests that can fail. Show that a bug's test catches the bug.
- Never change application code to fit a test. Never weaken a test to fit the code. A seam so a test can control time or work is allowed when it is small, defaults to production behaviour and is named in the task.
- Fail a test on a missing dependency. Never skip it.
- Never fix a CI failure with a skip, a retry or a longer timeout.
- Never pass or fail a test on a measured duration or speed.
- Test concurrency with real processes or real contention, and force the interleaving.
- Run the whole of every package you touch, except `internal/transcode` while its whole run outlasts your time: there run the unit tier and all of every test file you touched or whose helper you changed. Never use a name filter.
- Record a failure that taught something in docs/testing.md, not as a test.

**Safety**

- Work only in the checkout you were given. Don't commit or push unless asked.
- Use disposable infrastructure on Docker-assigned ports. Never connect to a service already running on the machine. Never stop a process or container you did not start.
- Wait for a long run with one command: foreground with a timeout of at most 10 minutes, or one background run and its notification. Never a polling loop.
- This repository and Octave's are public. Write no personal name, credential, real film title, local path or detail of anyone's servers into a file, commit, issue or comment.
- Only the lead touches the test installation, and nobody changes the owner's other servers without the owner's approval. Never give a credential or private data to a free model.

**Your role**

- The product manager is responsible for product direction and prioritisation, with the product owner's responsibilities (D-20261204-product-manager).
- If you were started for one job, you were given a role file in `.claude/agents/`. Read it first and stay inside it.
- A model's "it passes" is a claim, not evidence. Report each command you ran with its real result, and say plainly what you did not finish.
- Don't change Octave's repository. What jellyscale needs from Octave is an issue there, raised by the lead.
