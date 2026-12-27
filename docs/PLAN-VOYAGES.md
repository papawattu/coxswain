# Voyages: a chain of Loops toward one larger goal

> **Status:** IN PROGRESS (updated 2026-12-27). M1 and M2 shipped in v0.3.10.
> M3 to M6 are not built, and M4 is held (Q4). The owner has answered the four
> questions (see "Owner decisions"); an ADR comes before M4.
>
> **Origin:** Luke Alvoeiro (Factory), "The Multi-Agent Architecture That
> Actually Ships" (<https://www.youtube.com/watch?v=ow1we5PzK-o>), compared
> with Coxswain. The talk calls this a "Mission".

## Goal

Give Coxswain a goal too big for one Loop. A person approves an ordered list of
stages, then the operator runs one Loop per stage, each starting from the last
verified commit, and opens **one** PR at the end.

This is not a new direction. ADR-0010 already reserves the extension point: a
workflow definition whose built-in default is "a simple linear graph format",
listed there as not yet built (`docs/adr/0010-extensible-core.md`). A Voyage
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

Checked against `main` at `7b76769`, before M1 and M2. #702 has since closed the
first gap below, and #705 the second.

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
kind: Voyage
spec:
  goal: "Add search to the todo app"
  workspace: {repo: ..., ref: main, gitCredentialSecret: ...}
  budget: {...}                 # cap for the whole Voyage
  defaults: {agent: ..., policyRefs: [...]}
  invariantChecks: ["go test ./..."]   # added to every stage except the contract
  stages:
    - name: contract
      contract: true            # optional, first stage only
      goal: "Write failing tests for search"
      approval: Manual
      verify: {...}
    - name: api
      goal: "Implement the search endpoint"
      verify: {acceptanceChecks: ["go test ./api -run Search"]}
  delivery: {mode: PullRequest}
```

`spec.stages` is immutable once approved. This is ADR-0003's rule one level up:
a different plan is a new Voyage.

### Running it

1. The operator creates the Loop for stage 1, owned by the Voyage.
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
`TamperedVerify`. In a Voyage that becomes a feature:

- Stage 1 writes the tests, with `preset: none` and a person approving its
  **resulting commit**, not only its plan.
- Every later stage uses the normal preset. Its `baseCommit` already contains
  those tests, so changing them is `TamperedVerify`, which is terminal.

`invariantChecks` are not added to the contract stage, because its new tests are
meant to fail. It needs checks of its own that pass at that point, such as "the
new tests exist and fail".

The stage is optional, since many repos already have the tests. A Voyage without
one shows a condition saying so.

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
A missing handoff does not stop the Voyage, but it is surfaced as a condition.

### When a stage fails

A failed or paused Loop holds the Voyage; no later stage starts. A person can
retry the stage as a new Loop from the same commit, or stop. Automatic follow-up
stages are out of scope for v1: they need a model to decide what to do next,
which would conflict with "agents never decide gates" (ADR-0010).

### Advisory flags and budget

- A false Judge verdict or a `VerifySuspicious` hit in any stage does not stop
  the Voyage, but it forces the final PR to be a draft. Otherwise a flag raised
  in stage 2 would be invisible on the PR.
- The Voyage adds up each Loop's `status.budget`. Each new Loop's cap is the
  smaller of its own and what remains. At zero, no new stage starts.

## Slices

M1 and M2 help single Loops too, so they are worth doing even if Voyages never
ship. M1 goes ahead now (#702). M4 is held until dogfooding shows goals that one
Loop can't finish (Q4).

| # | Slice | Done when |
|---|---|---|
| **M1** (shipped: #702, `e3ec0d2`) | Put the acceptance checks in the planning and implementing prompts, read-only | A spec fails without it; a kind Loop whose goal omits the checks shows them in the prompt |
| **M2** (shipped: #705, `ffc6b56`; PR description: #706, `f07a614`) | The runner writes `handoff.json`; a screened Job reads it out; `cox describe` shows it as an agent claim | A planted secret is dropped, an oversized file is capped, and a missing file is surfaced |
| **M3** | Delivery mode `Branch`: push, no PR | A kind run shows the branch at the verified commit and no PR |
| **M4** | The `Voyage` CRD: serial stages, commit chaining, optional contract stage with commit approval, hold on failure, budget, one final PR | A 3-stage Voyage on kind ends in one PR; one without a contract stage shows the condition; changing a contract test in stage 2 ends as `TamperedVerify` |
| **M5** | `cox voyage`: progress, budget and current stage at a glance | The view matches the CRD status in each state |
| **M6** | A planning Loop drafts `stages` for a person to approve | An unapproved draft creates no Loop |

M4 is the large one and should be split when its ADR is written. Each slice
follows the test norms in `AGENTS.md`: M2 touches a shared volume, and M3 and
M4 add delivery or RBAC behaviour, so all three need kind runs.

## Out of scope

- Parallel stages, and Voyages made of Voyages.
- Driving a live app as a user would. It is the talk's strongest validator, but
  the verify Job has no way to run a service beside the checks. It deserves its
  own proposal.
- A separate model for planning and implementing. Useful, but independent.

## Risks

- **A large final PR.** One PR for many stages is harder to review. Keep commits
  per stage, and keep Voyages short.
- **`main` moves during a long Voyage.** Stages build on the pinned start, so
  the final PR can conflict. v1 reports it and does not rebase.
- **A weak contract stage.** If the approved tests are poor, every later stage
  passes against them. The person's approval is the control.
- **The 16-check limit.** `invariantChecks` plus a stage's own checks must fit
  `acceptanceChecks`' limit of 16, validated when the Voyage is created.

## Owner decisions

Decided by the owner on #701 (2026-12-23): the recommendations as proposed.
D-numbers are assigned when these go into a review round.

- **Q1. Name:** `Voyage`. "Mission" is Factory's term, and `Workflow` collides with
  Argo's kind in `kubectl`.
- **Q2. One final PR, or one per stage:** one. Stacked PRs need a rebase after
  each squash merge, which brings back the per-stage attention a Voyage is meant
  to save.
- **Q3. Is a contract stage mandatory:** no, but a condition shows when it is
  absent.
- **Q4. Does this wait for Phase 9 adoption:** M1 goes ahead now, since it affects
  every dogfood run. M4 is held until dogfooding shows goals that one Loop can't
  finish.
