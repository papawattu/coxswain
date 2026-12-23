# Missions: a chain of Loops toward one larger goal

> **Status:** PROPOSED (2026-12-23). Nothing here is built or decided. The
> questions at the end are for the owner; an ADR follows the answers.
>
> **Origin:** Luke Alvoeiro (Factory), "The Multi-Agent Architecture That
> Actually Ships" (<https://www.youtube.com/watch?v=ow1we5PzK-o>), compared
> with Coxswain. "Mission" is Factory's product term and only a working name
> here (Q1).

## Goal

Give Coxswain a goal too big for one Loop. A person approves an ordered list of
stages, then the operator runs one Loop per stage, each starting from the last
verified commit, and opens **one** PR at the end.

This is not a new direction. ADR-0010 already reserves the extension point: a
workflow definition whose built-in default is "a simple linear graph format",
listed there as not yet built (`docs/adr/0010-extensible-core.md`). A Mission
is that default.

## What we take from the talk, and what we don't

| Idea in the talk | Here |
|---|---|
| One worker at a time; parallel workers conflicted | Same. Stages are strictly serial |
| "Done" is written before any code | Same, and enforced: see "The contract stage" |
| Structured handoff between workers | Same, but it is an untrusted claim, never a gate |
| Failed validation creates follow-up work | A person decides in v1; see "When a stage fails" |
| Orchestration lives in prompts | **Not taken.** The operator stays a deterministic state machine. A model may draft stages later, but never approves or advances them |

## Current state

Checked against `main` at `7b76769`.

- **The agent is never given the acceptance checks.** The implementing prompt
  says "Run the acceptance checks to confirm your work"
  (`runner/phase.go:1496`), but the prompt carries only the goal, plan, memory
  and lessons text. `Spec.Verify.AcceptanceChecks` is read only by the verify
  Job, the Judge Job and the PR description. Unless the author repeats the
  checks in `spec.goal`, the agent has to guess them.
- **The operator does not use `result.json` as evidence.** It acts on a strict
  claim of at most 4096 bytes (`runner/phase.go:188`), and the PR body
  deliberately takes nothing from `result.json`
  (`internal/controller/loop_deliver_description.go`). Adding handoff fields to
  `result.json` alone would therefore reach nobody.
- **There is a safe pattern for carrying agent text out.** The memory-writer
  Job mounts the workspace read-only, screens the text and has no egress
  (`internal/controller/loop_memory_writer_job.go`).
- **Chaining mostly works already.** `spec.workspace.ref` accepts a commit, and
  `status.delivery` records the delivered branch and commit.
- **Delivery is all or nothing.** The modes are `None` and `PullRequest`. A
  middle stage needs "push the branch, open no PR".

## Design

### The resource

A namespaced CRD. Each stage is a Loop template, so stages gain no powers a Loop
lacks.

```yaml
kind: Mission
spec:
  goal: "Add search to the todo app"
  workspace: {repo: ..., ref: main, gitCredentialSecret: ...}
  budget: {...}                 # cap for the whole Mission
  defaults: {agent: ..., policyRefs: [...]}
  invariantChecks: ["go test ./..."]   # added to every stage
  stages:
    - name: contract
      goal: "Write failing tests for search"
      approval: Manual
      verify: {...}
    - name: api
      goal: "Implement the search endpoint"
      verify: {acceptanceChecks: ["go test ./api -run Search"]}
  delivery: {mode: PullRequest}
```

`spec.stages` is immutable once approved. This is ADR-0003's rule one level up:
a different plan is a new Mission.

### Running it

1. The operator creates the Loop for stage 1, owned by the Mission.
2. When that Loop is `Succeeded`, the operator reads its delivered commit from
   `status.delivery.commit`. This is operator-recorded, not an agent claim.
3. The next Loop starts with `workspace.ref` set to that commit. Its own
   `baseCommit` pin, tamper check, canary and verify Job work unchanged.
4. Middle stages use a new delivery mode, `Branch`. The last stage opens one PR
   against `main` containing every stage's commits.

Git carries the work between stages, not `forkOf`: checkpoints are best-effort
and need a snapshot-capable CSI driver, while a pushed commit always works.

### The contract stage

This is where Coxswain can be stricter than the talk. The `go` preset protects
`**/*_test.go`, so today an agent that adds a Go test is failed as
`TamperedVerify`. In a Mission that becomes a feature:

- Stage 1 writes the tests, with `preset: none` and a person approving its
  **resulting commit**, not only its plan.
- Every later stage uses the normal preset. Its `baseCommit` already contains
  those tests, so changing them is `TamperedVerify`, which is terminal.

The agent can draft the definition of done, a person accepts it, and no later
agent can weaken it. The approval must be on the commit because the existing
gate only covers `PLAN.md`; this is new work, in M4.

### Handoff between stages

The next Loop gets a `.coxswain/handoff.md` with two labelled parts:

- **Recorded by the operator:** stage name, verified commit, check exit codes,
  Judge and scan results.
- **Claimed by the previous agent (untrusted):** what was left undone, issues
  found, and commands run with exit codes.

The runner writes the claims to `.coxswain/handoff.json`. A Job built like the
memory writer screens it for secrets and caps its size. It never affects a gate.
A missing handoff does not stop the Mission, but it is surfaced as a condition.

### When a stage fails

A failed or paused Loop holds the Mission; no later stage starts. A person can
retry the stage as a new Loop from the same commit, or stop. Automatic follow-up
stages are out of scope for v1: they need a model to decide what to do next,
which would conflict with "agents never decide gates" (ADR-0010).

### Advisory flags and budget

- A false Judge verdict or a `VerifySuspicious` hit in any stage does not stop
  the Mission, but it forces the final PR to be a draft. Otherwise a flag raised
  in stage 2 would be invisible on the PR.
- The Mission adds up each Loop's `status.budget`. Each new Loop's cap is the
  smaller of its own and what remains. At zero, no new stage starts.

## Slices

M1 and M2 help single Loops too, so they are worth doing even if Missions never
ship.

| # | Slice | Done when |
|---|---|---|
| **M1** | Put the acceptance checks in the planning and implementing prompts, read-only | A spec fails without it; a kind Loop whose goal omits the checks shows them in the prompt |
| **M2** | The runner writes `handoff.json`; a screened Job reads it out; `cox describe` shows it as an agent claim | A planted secret is dropped, an oversized file is capped, and a missing file is surfaced |
| **M3** | Delivery mode `Branch`: push, no PR | A kind run shows the branch at the verified commit and no PR |
| **M4** | The `Mission` CRD: serial stages, commit chaining, contract approval, hold on failure, budget, one final PR | A 3-stage Mission on kind ends in one PR; changing a contract test in stage 2 ends as `TamperedVerify` |
| **M5** | `cox mission`: progress, budget and current stage at a glance | The view matches the CRD status in each state |
| **M6** | A planning Loop drafts `stages` for a person to approve | An unapproved draft creates no Loop |

M4 is the large one and should be split when its ADR is written. Each slice
follows the test norms in `AGENTS.md`: M2 touches a shared volume, and M3 and
M4 add delivery or RBAC behaviour, so all three need kind runs.

## Out of scope

- Parallel stages, and Missions made of Missions.
- Driving a live app as a user would. It is the talk's strongest validator, but
  the verify Job has no way to run a service beside the checks. It deserves its
  own proposal.
- A separate model for planning and implementing. Useful, but independent.

## Risks

- **A large final PR.** One PR for many stages is harder to review. Keep commits
  per stage, and keep Missions short.
- **`main` moves during a long Mission.** Stages build on the pinned start, so
  the final PR can conflict. v1 reports it and does not rebase.
- **A weak contract stage.** If the approved tests are poor, every later stage
  passes against them. The person's approval is the control.
- **The 16-check limit.** `invariantChecks` plus a stage's own checks must fit
  `acceptanceChecks`' limit of 16, validated when the Mission is created.

## Questions for the owner

D-numbers are assigned when these go into a review round.

- **Q1. Name?** Recommended: pick a neutral or nautical name such as `Voyage`
  before M4. `Mission` is Factory's term, and `Workflow` collides with Argo's
  kind in `kubectl`.
- **Q2. One final PR, or one per stage?** Recommended: one. Stacked PRs need a
  rebase after each squash merge, which brings back the per-stage attention a
  Mission is meant to save.
- **Q3. Must every Mission have a contract stage?** Recommended: no, but show a
  condition when it is absent. Many repos already have the tests.
- **Q4. Does this wait for Phase 9 adoption?** Recommended: do M1 now, since it
  affects every dogfood run, and hold M4 until dogfooding shows goals that one
  Loop can't finish.
