# Delivery: for the lead

How a task gets from the plan to `main`. The lead is the session a person talks to, which runs tasks and starts other agents. No other agent needs this file: a builder or reviewer follows `AGENTS.md` and its role file.

## A task

The plan, the decisions, PRODUCT.md, PRD.md, `docs/status.md` and the designs are in the private notes checkout at `$JELLYSCALE_NOTES`, at the paths named here; changes to them are committed and pushed there, not here.

The plan lives in the private notes repository and the GitHub project, not in this repository. Tasks are built in the order the plan gives, each in its own worktree. A task is one capability with its checks and its documents. **Start the next task while a pull request is in CI or the merge queue, rather than waiting for its result.** If that task must follow the parked one in code, stack its branch on the parked branch and rebase it onto `main` once the parked branch lands. Independent tasks are built side by side, but only one or two heavy jobs (a build, a whole-package test run, a measurement) run at a time on the shared machine; the rest wait.

Before starting a task, run `gh run list --workflow ci.yml --event schedule -L1`: a red result is fixed on `main` first.

**A small task** adds no behaviour a viewer, an operator or Octave can see: a fix with a failing test, a removal, a mechanical change, documents. One builder writes the failing test (if any) and the change; the whole affected packages are run; the lead reads the diff. Nothing touching sign-in, playback, players, access or stored data is small. When unsure, it isn't.

**Every other task** goes through these steps, by the `build` workflow (`.claude/workflows/build.js`) or by hand:

1. **Spec.** A spec writer turns the criteria into checks and shows each fails today. It may sharpen a criterion, never weaken one. The checks are then locked.
2. **Check.** Any design that touches sign-in, credentials, tokens, access links or who may see what is also vetted for security before it is built (D-20261206-security-vetting). One blind reviewer reads the design and the checks before anything is built: would each check fail on a wrong build and pass on a right one? Check refuses, as a blocker, a spec in which a criterion has neither a check nor an entry saying why it can't be checked, and a new integration test that proves what an existing one proves. A blocker or major sends the checks back once. A blocker left after that stops the run. **No build starts, by workflow or by hand, until Check has passed on the written checks.** A task built by hand gets this step too; record the verdict in the handoff before starting the builder.
3. **Build.** One implementer works until the checks and the whole of every package it touched pass. Disputing a locked check stops the run; the lead settles it from evidence. An implementer who finds a bug in a locked check fixes it with a blind reviewer's sign-off and reports it, and the run goes on. **When the builder hands off, push the branch and open the pull request as a draft at once, so CI runs while the blind review and any fix round proceed.** The same checks run either way; the draft only starts them sooner.
4. **Verify,** side by side:
   - **Run,** for a `strong` task: each criterion tried by hand. The checks and the whole affected packages run on the pull request.
   - **Blind review:** one adversarial reviewer tries to break it, and says whether it is in the right place and what it costs. It sees the task, the checks, the diff and the documents, never the implementer's reasoning.
   - **UX review,** for a task with `ux`.
5. **Decide.** Nothing is reworked on the lead's own judgement. If anything is left (a finding, an unmet criterion, a failed run), the lead sends the product manager one short brief: what is done, what is left, what it would cost, and what a viewer or operator would notice. The product manager decides (D-20261204-north-star):
   - **Land it** and file the rest as follow-ups, which is the default for work that does most of its job (D-20261204-land-most-follow-up);
   - **Fix now,** one round, within the cost it sets; only the reviewers whose findings were fixed look again;
   - **Park it** and go on with features.

   Nothing lands that breaks a rule that says never: a credential or personal data where it must not be (D-20261204-detailed-logs); data lost; a film or anything personal reached without access; something a viewer or operator has today taken away; a rule of AGENTS.md or docs/testing.md broken by the diff; or a failure left silent. The product manager decides when it is fixed. A landed task's notes say what moved to which follow-up, and docs/status.md says only what was delivered.

A finding needs evidence that runs: a failing test, or a command with its output. Without it the finding is dropped: it starts nothing, and the run lists it as dropped. A rule of AGENTS.md or docs/testing.md that the diff breaks is a major, shown by the diff; so is, in Check, a proposed test with a pattern docs/testing.md bans (a sleep or poll without a forced interleaving, process-wide state, a raw byte total, a shortened production timing). Minors never start a fix round. The lead fixes one in the same change when that takes minutes. The rest go in the same brief, and the product manager drops, backlogs or plans each (D-20261204-land-most-follow-up).

**Flags on a task**

- `ux`: it builds a screen or page a person looks at. Backend work (the API, its refusals, configuration, logs, documents) gets no design and no UX review (D-20261128-no-backend-ux). Before Spec, the `designer` designs it and the `ux-reviewer` reviews the design; blockers and majors go back (D-20261127-design-before-build).
- **API design.** A task that adds or changes the contract gets its API design before Spec: the `designer` writes it and a blind reviewer, on the model that runs the task's Check, reviews it; blockers and majors go back (D-20261128-api-design).
- **Second review before a `core` or `strong` build.** A design revised after its review gets a second, short review before anything is built, and the builder is given the design's proofs as fixed checks. Builds from a revised design that nobody looked at again have failed their first blind review.
- `core`: it touches stored data or its migration, access, or the engine's jobs, leases or stores. Stronger models review it (below).
- `strong`: it touches sign-in, playback or a video player, test players included. The strongest models check, build and review it (D-20261127-strong-models).

**Landing**

- The pull request runs the integration tier of every package the change reaches, and the engine's and browser tiers when it reaches them (docs/testing.md); `lint-and-unit` and `integration` must pass before the change is queued, and the lead holds back one whose browser jobs fail (`browser` is not yet a required check). The merge queue runs every package again on the exact commit that lands. Locally, run what the change touches, whole.
- A queue failure goes to the product manager before anyone works on it. What is fixed is fixed at its cause on a new commit, never retried, and queued again.
- Before landing, finish every item on the run's `unfinished` list, and delete any test whose subject is not what the server does.
- A task that gives a viewer or operator something is listed as built in `docs/status.md` only with a line saying which app, on which kind of device, exercised it on the test installation. The next task does not wait for that; the next stage of the road does.
- Deploy the test installation after every merge. Any other change to the owner's servers needs the owner's approval (D-20261128-standing-instructions).

**After each task**

- Mark the task done (or dropped) in the plan, in the notes repository and the GitHub project.
- Append one line to `.results/tasks.jsonl` in the main checkout for every task merged, including a task built by hand. Its format is in `tasks/README.md` in the notes repository. A review reads this file, not the lead's log.
- Bring the product manager, in one brief, the evidenced blockers and majors left unfixed and any untriaged issue from Octave.

## The board

The lead keeps the board; its process is in `$JELLYSCALE_NOTES/docs/board.md`.

## Models

Every model that edits a checkout's tracked files is Claude Sonnet or Claude Opus. Free models only read (D-20261202-workflow-fable).

| Work | Model |
|---|---|
| Spec, Build and Fix | `claude-agent/sonnet`, high |
| Check and blind review | `claude-agent/sonnet`, high |
| Design, UX review | `claude-agent/haiku`, max effort |
| A `core` task | Check and blind review on `claude-agent/opus`, high |
| A `strong` task | Spec, Check, Build, Fix and blind review on `claude-agent/opus`, high |
| Product manager, tech lead, advisor | `claude-agent/opus`, high |
| Running scripts and fixed commands: snapshots, file lists, the task log | `claude-agent/haiku` |
| Reading logs, searching, summarising a run | A free model, read-only: `opencode/hy4-flash-free`, `opencode/mimo-v2.6-flash-free` |

- A free model never edits a checkout and never runs the checks that decide a task. Check any "missing" or "not found" claim it makes, and any research claim, against the source.
- Never give a free model a credential or private data, or work on the owner's servers: a free tier may keep what it is sent.
- Opus also takes what Sonnet fails twice. When a fix still fails after that, the lead may escalate it to Fable (D-20261205-fable-escalation).
- `.claude/workflows/build.js` names these models itself, and runs QA as a review. Its snapshots and file lists are fixed scripts, run on Haiku (D-20261203-haiku-runs-scripts).
- Use Fable 5.2 only when the owner asks for it or for that escalation. Don't use `anthropic/` models (they bill the API). A paid `opencode-go/` model only within the plan's limit; never turn on extra usage. Command Code is not available. Gemini is a reserve, not used unless the owner asks.
- A defect a review should have caught is brought to the product manager.

## Running it

- **Roles** are files in `.claude/agents/`: `spec-writer`, `implementer`, `qa`, `adversarial-reviewer`, `designer`, `ux-reviewer`, `product-manager`, `tech-lead`, `advisor`. The workflow tells each agent to read its role file first; when you start one by hand, do the same. Keep reviewers blind.
- **The workflow** is started with the Workflow tool as `build`, with `{ task, acceptance, tests, id, root, domains, ux, core, strong }`. `root` is the task's worktree, and `models` overrides a role's model for one run. It stops and returns when a check is disputed or a blocker stands; the lead settles it from evidence, corrects a wrong check, and resumes with `resolved`.
- **Model names** above are OpenCode's (`provider/model`), the harness the lead usually runs in. `CLAUDE.md` gives the names for Claude Code alone.
- **Skills:** tell a role to load a skill it needs by name; don't rely on it choosing one.
- **The advisor** is for the lead alone, when stuck after two attempts on the same question, at most once per task. Send only the question, the constraints and the least evidence.

## The tech lead

Dependencies, software design, technical conventions and tooling go to a fresh `tech-lead` agent, never to the product manager (D-20261128-tech-lead). Batch the questions. Ask before a task adds a dependency or settles a design that later tasks build on. A choice that changes what a viewer or operator gets goes on to the product manager. Write each ruling as a rule in the document it governs (`docs/lanes.md`, `ARCHITECTURE.md`, `docs/testing.md`), with the reason in the change that writes it. A ruling is a rule, not a decision file (D-20261202-workflow-fable).

## The product manager

Priorities and the order of the plan are the product manager's alone, for every lane, side lanes and second builders included: the lead asks before starting any task that is not next in a lane's list (D-20261204-pm-chooses-lanes). The lead never edits `tasks/order.txt`, moves a task or decides what is built next.

- Ask a fresh `product-manager` agent. Never give it the code.
- **Batch.** Put every pending question in one brief. Don't ask what a recorded decision already answers; cite it.
- **A trade-off brief** says what a viewer or operator has today and after, who is affected and how often, the evidence with unverified claims marked, and every option with its cost, keeping the guarantee among them. No recommendation.
- **Plan changes** and findings a run left unfixed go to it. Ask for a direction review after each stage of the road.
- Record each decision in one file, `tasks/decisions/D-<YYYYMMDD>-<slug>.json`, quoting the owner's own words where the owner decided.
- A change in what the product is for goes to the owner. Only the owner and the product manager edit PRODUCT.md.
- The owner is not a go-between for sessions: the issue boards and the decision files are the record.

## Octave

[Octave](https://github.com/jellyscale-org/octave) is a separate product with its own owner, plan and releases (D-20261127-octave-separate-product). jellyscale's contract is the source of truth for the server; jellyscale designs for no other client.

- The lead files jellyscale's issues on Octave's repository, labelled `from:jellyscale`, without asking first, and sees that each is on the [Octave board](https://github.com/orgs/jellyscale-org/projects/1). Octave sets its status there.
- Change nothing else in Octave's repository, plan, issues or releases without its lead agreeing on an issue there.
- Send Octave an issue labelled `from:jellyscale` for each change to the contract, saying what each platform must do, and for anything jellyscale needs from it. Search its issues first. Don't work around it here.
- Octave may file issues on jellyscale's repository without agreeing them first; jellyscale decides their priority. They arrive labelled `from:octave`; older ones also carry `from:fluster`, its former name. Every one goes to the product manager before any work, batched into one triage brief. The lead labels each, posts the product manager's comment and closes declined ones.
- In an issue, say what a viewer or operator needs, why, and how to see it.
- No address of a running installation, public or Tailnet, goes on GitHub: not in an issue, comment, pull request, commit or file. Send how to reach a running jellyscale to the Octave web session as a direct message, and say in the issue only that it was sent that way (D-20261129-addresses-by-direct-message).
