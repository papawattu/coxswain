# Spec: A0 dogfood goal 1 — build the basic CRUD todo app in papawattu/todo-app (kind-ref)

**Status:** run 1 closed under owner stop (PO, 2026-12-18, T-113): the owner plan
  gate was proven live and hash-bound (approved 2026-12-18T14:38:29Z on-cluster,
  sha256 e7a0339f...), all A0.1 guardrails held, and both runs were root-caused
  with raw evidence and filed - run-1 Auto-mode gate bypass (D4) and run-2
  T-113-D7 (P1: verify-image toolchain pin divergence; failed check output not
  fed to the implementing prompt). AC2's only alternative path - the fix lands
  and the re-run is Succeeded - carries to the follow-up dogfood re-run task,
  gated on the D7 fix slice (owner decision, PO mail 1ff59e5f80).
**Origin:** `docs/PLAN-PHASE9-ADOPTION.md`, slice A0 ("Adoption harness on
owner repos") and its "Done when" A0 item (unchecked): "at least one real
(non-planted) goal on the new todo-app repo runs Planning→Implementing→
Verify and produces a PR draft (first on kind-ref)"; D156 (the todo app,
owner 2026-11-22) names "Coxswain's first real goal … to *build it* (a
basic CRUD todo web app)". No `.samples/dogfood-real-*` capture exists
today; the repo `papawattu/todo-app` holds only the 2-commit scaffold
(`47b7418`, `581a08a`, 2026-11-22).

## Problem

Phase 9 exists to move coxswain from "proven on planted loops" to "used on
real repos". The harness (A0.2) has been running real goals against
coxswain itself on the homelab cluster since 12-06, but the **todo-app
target decided in D156 has never been run**: the repo is an empty scaffold
and no real-goal Loop has pointed at it. This is the phase's first
A0-population data point on the planned target, and every defect it finds
feeds A1 intake.

## Users

- The owner: D156's premise is that the todo app's defects are easy to
  root-cause and its PRs verifiable by eye against a working page.
- The defect log (A1): a real-repo run with a clean evidence capture.
- The adoption case: the "used on real repos" claim needs at least one
  non-planted run on the decided target.

## The goal (spec.goal, verbatim)

> Build a basic CRUD todo web app in this repository: a single page that
> lists todos, adds a new todo, marks a todo complete, and deletes a todo.
> One language (Go or Node), a server on a documented port, an in-memory
> store (no auth, no database), and a README with run instructions.
> Include an automated test that exercises the add, list, complete and
> delete paths; the Loop's checks block runs it.

This is a real (non-planted) goal: it is not derived from any
`.samples/dogfood*` sample and has no known answer in-tree.

## Environment (no per-goal owner opt-in — kind-ref is the default target)

- **Cluster:** kind-ref (b1: Calico + KubeArmor BPF enforcer, 3-node),
  per the plan's default; A0.1's owner gate applies to live-cluster runs
  only and is not exercised here.
- **Operator image:** the current `main` build, pushed by devops as a
  tagged image before the run (the tag is recorded in the capture README).
  Install path: `docs/QUICKSTART.md` (this run doubles as a QUICKSTART
  rehearsal — any QUICKSTART command that fails is an A2 input).
- **Repo + token:** `papawattu/todo-app`; a fine-grained GitHub PAT
  scoped to that repo only (contents R/W, pull requests R/W) created by
  the owner and placed in the run namespace's Secret (owner prerequisite;
  Planning/Implementing can start before it arrives — delivery needs it).
- **Namespace:** one dedicated namespace per run (`dogfood-todo-<TS>`);
  the Loop, its pods, PVC and Secrets live there only (A0.1 guardrail 1,
  applied on kind-ref).
- **Model:** the lab vLLM endpoint `192.168.1.20:8000`,
  `qwen3.8-27b` (A3). Harness: the reference runner (the first real goal
  stays on the proven path; the harness is recorded in the README).
- **Loop fields:** per QUICKSTART §4 shape; the checks block declares the
  app's own test command (from the goal's README) plus a server smoke
  check — NOT coxswain's lint (that is coxswain's own dogfood convention).

## The plan-approval gate

The builder runs the Loop and presents the plan attempt to the
product-owner **before approval** (the PO stands in for the owner at this
gate; the owner is told the outcome when the run is accepted). The plan
text, the approval, and the approver are recorded in the capture README
and the task history. A plan that is silently incomplete is a P1 defect
(T-29 history) — the marker must be checked.

## Acceptance criteria

1. **Real goal, real target.** The Loop CR's `spec.goal` is the verbatim
   goal above; `spec` points at `papawattu/todo-app` @ `main`; the Loop is
   not a `.samples/dogfood*` derivative (diff against the closest sample
   pasted in the README).
2. **The run.** Planning → Implementing → Verify on kind-ref, reaching
   `Succeeded` (a `Failed` run that is root-caused with the failing
   output and filed as a defect also satisfies this AC once the fix lands
   and the re-run is `Succeeded` — I76: no unverified root causes). The
   plan is approved only after the PO review recorded in AC7.
3. **PR draft.** A PR is delivered to `papawattu/todo-app`: the body
   carries the declared checks and the checks' own output (T-73), the
   Judge verdict is recorded (advisory), and the diff is the app only
   (no scaffold rewrite beyond the goal).
4. **Capture.** `.samples/dogfood-<slug>-<TS>/` (slug = goal; run 1 is
   `dogfood-todo-20261218-123228`) contains `loop.yaml`,
   `plan-attempt*.md`, `loop-final.yaml`, `events-final.txt`, the agent's
   run log, and `README.txt` (goal, model, operator tag, harness,
   outcome, defects found, QUICKSTART deviations). Captures carry the
   `# sha:` header (I168).
5. **Defect intake (A1).** Every defect found is entered in
   `docs/ADOPTION-DEFECTS.md` with the A1 template (symptom / root cause /
   slice / proposed fix / status). A P1 (Loop stuck, wrong plan approved,
   security bypass) blocks the next dogfood run until its slice is merged;
   non-blocking defects queue normally.
6. **Cleanup.** The run namespace is deleted and no orphaned resources
   remain on kind-ref (the A0.1 step-6 check, applied to kind-ref); the
   operator on kind-ref is left at a build of `main`, said in the report.
7. **Gate record.** The capture README records the plan text, the PO
   approval with timestamp, and any plan-marker (T-29) observation.

## Out of scope

- Live-homelab-cluster runs (A0.1) — owner opt-in per goal; the first
  live-cluster todo-app goal is a separate, owner-gated task.
- The CNCF entry (A3), the QUICKSTART stranger-proof (A2 is a separate
  task; this run only feeds it with observations).
- Incremental goals 2–5 of the D157 window (one per day; goal 1 is this
  task; the follow-ups are cut after this run's defect intake).
- Changes to the todo-app scaffold's README conventions or the repo's
  settings.

## Notes for the builder

- **Prerequisites (orchestrator/devops, before the run):** (a) the
  `main`-build operator image pushed + tag; (b) the owner's fine-grained
  PAT for `papawattu/todo-app` (owner action — see the PO's batch mail).
- QUICKSTART deviations are data: note every command that failed, was
  ambiguous, or needed improvisation (A2 consumes the list).
- The model endpoint is the LAN vLLM load balancer; the run starts only
  when the endpoint answers (record the model + endpoint in the README).
- Budget: the goal is small by design (D156); a run that needs more than
  the default iteration budget to build a single-page CRUD app is itself
  a defect signal — record it, don't silently extend the budget.
