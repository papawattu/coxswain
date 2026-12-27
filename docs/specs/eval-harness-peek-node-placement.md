# Spec: Eval harness — pin the peek pod to the Loop's node

**Status:** accepted: T-114, fixed in agent-watch PR #7 (`b4d2179`).
Originally proposed (PO, 2026-12-18)
**Origin:** T-107 rerun finding (FINAL-REPORT.md, .samples/eval-t107-rerun/):
3 of 18 cases hit a peek-pod flake — steps120-t23 (an arm64 node),
baseline-policy and baseline-t28 (pi13, no Ceph CSI driver) — in which the
harness's read-only peek pod was scheduled onto a node that cannot mount the
Loop's workspace PVC, so `workspace_diff` raised and the case's diff capture
needed a manual re-grade (exact re-grade commands recorded in the
`grade_note` fields of runs/t107-*/graded.jsonl). Same flake class as T-108
(#681), which fixed the PRODUCT peek path (`kubectl cox` plan/peek now
inherits the Loop's node placement) but not the harness peek pod. PO
mail 3161302d07 asked for this as its own task.

## Problem

The eval harness (agent-watch repo, `evals/coxswain/eval.py`,
`workspace_diff()`) captures each case's committed work by creating a
read-only peek pod (`{loop}-evalpeek`) that mounts the Loop's
`{loop}-workspace` PVC. The pod spec carries **no node placement**, so the
scheduler may put it on any cluster node. On a cluster where the PVC's CSI
driver is only on some nodes (hermes: pi13 has none; an arm64 node lacks the
pulled image), the peek pod fails its volume mount, the diff capture dies,
and a case that finished cleanly becomes ungradeable or needs a manual
re-grade. Three of 18 cases in the T-107 rerun hit it (16.7%); every future
eval run (the T-107 refreshed rerun, the T-113 dogfood run, any matrix run)
rolls the same dice.

The operator already solves exactly this problem for the product path (T-108:
the product peek pod inherits the Loop's node placement). The harness should
mirror it.

## Owner

devops (harness change in the agent-watch repo; evidence lands in the
coxswain repo, like all eval evidence).

## Scope

1. `eval.py` `workspace_diff()`: determine the node the Loop's workspace pod
   actually ran on (read it from the Loop's pod spec, as the product path
   does — record which field the implementation reads) and pin the peek pod
   to that node (`spec.nodeName` or the equivalent affinity).
2. Fallback: if the node cannot be determined (should not happen for a
   gradable case — the Loop's pod ran), keep the current unplaced behaviour
   AND log a line to the run log naming the case and the reason (I90: a
   fallback must surface its failure before it degrades). Never silent.
3. One PR in the agent-watch repo (branch off its main, its own review flow);
   the coxswain PR carrying this spec references it.

## Out of scope

- **The in-flight T-107 refreshed rerun.** The fix takes effect from the
  NEXT eval run; changing the harness mid-run would break comparability with
  the T-88/T-98 series (T-107 AC2: harness unchanged). If a peek flake
  recurs in the rerun, the documented manual re-grade applies (PO
  3161302d07).
- The product peek path (done: T-108, #681).
- Cluster topology (installing the CSI driver on every node, or moving
  hermes to homogeneous nodes) — a homelab-ops decision, not this task.
- Any change to the peek pod's script, args, image, or the grading logic.

## Acceptance criteria

1. **The generated peek pod spec carries the Loop's node pin.** In
   `workspace_diff()`, the peek pod is pinned to the node the Loop's
   workspace pod ran on; the pin is derived at runtime from the Loop's pod
   (no hardcoded node name, no per-case env override).
2. **Unit proof before any cluster run.** A test (python unit or a recorded
   dry-run dump of the generated pod manifest) asserts the generated peek
   pod spec pins the node read from the Loop's pod; with a positive control:
   the same assertion fails when the pin is absent (I92).
3. **End-to-end proof on the eval target cluster, AFTER the T-107 refreshed
   rerun completes.** One full case run: the peek pod's scheduled node equals
   the Loop pod's node; the diff is captured; the case grades without a peek
   flake; command + output recorded (I76/I84). If the target cluster is
   single-node at the time, say so and the proof is the manifest pin + the
   scheduled-node line, and the multi-node proof is owed at the next
   multi-node run.
4. **The fallback is visible.** The undetermined-node path logs to the run
   log (case name + reason) and proceeds with the legacy behaviour, as
   scoped.
5. **Evidence discipline.** Captures open with a `# sha:` header (I168) and
   land under `.samples/` in the coxswain repo; the agent-watch PR pastes
   the three T-107 flake log tails as the failing output that motivated the
   change.

## Verification (PO)

The agent-watch PR (manifest pin + unit proof + e2e proof) and the
coxswain-side evidence capture; accepted against the five ACs above.
