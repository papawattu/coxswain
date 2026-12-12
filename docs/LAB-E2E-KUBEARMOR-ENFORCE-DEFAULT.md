# Lab e2e: the KubeArmor check expects enforcement by default (fail closed, opt out loud)

**Status:** design note (owner ruling, 2026-12-12, T-65)
**Motivating case:** T-61.
**Spec:** `docs/specs/kubearmor-e2e-enforcement-expected-default.md`

## The ruling

The lab e2e's KubeArmor check **expects enforcement by default — fail closed.**
A cluster on which the check cannot prove enforcement gets a loud `FAIL`,
never a silent skip.

The default lives in the **lab e2e profile (lab-side)**, not in the coxswain
repo. The variable `KUBEARMOR_ENFORCE_EXPECTED` does not exist in this repo
(verified on `main` at `b76e09c`: `git grep -rn KUBEARMOR_ENFORCE_EXPECTED`
= 0 hits; the positive control is this note, the first mention, and
`test/e2e/kubearmor-exec-block.sh`, which needs no such variable because it
already asserts unconditionally). The in-repo e2e
(`test/e2e/kubearmor-exec-block.sh`) is unchanged by this note.

A per-cluster opt-out is legal only when it is:

1. **explicit** — a profile entry for the cluster's kubectl context sets
   `KUBEARMOR_ENFORCE_EXPECTED=0`;
2. **documented** — the same entry carries a reason, an owner and a date
   (`KUBEARMOR_ENFORCE_OPTOUT_REASON` / `_OWNER` / `_DATE`);
3. **loud** — the run prints a prominent `WARNING:` block carrying the
   reason, owner and date, and ends with a `SKIP:` line. A SKIP is never a
   PASS: enforcement is not verified on that cluster, and the run says so.

An opt-out without the three documented fields `FAIL`s the run (exit 1) —
the skip is the loud one, not the silent one.

## Why (T-61)

On kind-coxswain the lab e2e KubeArmor check was skipped by default
(`KUBEARMOR_ENFORCE_EXPECTED=0`, a T-39-era lab context) while KubeArmor
v1.7.5 was enforcing but recording no alert at all (the T-61 gap). Every
green e2e run in that window carried a silently skipped enforcement check;
the defect hid for nine days and was found only by a manual lab
investigation. This note makes that class of skip impossible-by-default.

## What the check proves (a PASS requires all four)

The lab harness (`/home/jamie/lab-e2e/kubearmor-enforce-e2e.sh`, lab-side,
profile `/home/jamie/lab-e2e/profiles.env`) applies a fenced AgentPolicy and
a standard-agent Loop, waits until the operator's alert relay has attributed
the sandbox pod, then proves:

1. KubeArmor is installed and complete: agent pods Ready, every
   `kubearmor.io/enforcer=bpf` node served by a Ready agent, and the
   `KubeArmorConfig` default file posture is `block`;
2. the **allowed** exec runs (rc 0) — the fence is not over-blocking;
3. the **disallowed** exec is blocked (rc 255, `permission denied`);
4. the block is **recorded**: a real Block alert line on the agent's stdout
   (`"action":"Block"`, `podName=<sandbox>`, `result=Permission denied`)
   **and** the operator's F63 blocked-verdict line for that pod, plus the
   operator's `PolicyBlocked=True` condition on the Loop.

Steps 3–4 are captured through live `kubectl logs -f` followers started
before the block exec: the agent and operator stdouts rotate under relay
traffic, and a one-shot `kubectl logs` at block+5s can miss the very line
the check must record (observed on kind-coxswain, 2026-12-12: the 14:08:13
Block line rotated out within two minutes).

A skipped step (e.g. a condition not met) is printed as SKIP with a reason
and never as PASS.

## Profiles as of this note

| kubectl context          | expectation | opt-out reason / owner / date |
|--------------------------|-------------|-------------------------------|
| `kind-coxswain`          | expect (=1) | — (T-61 proved enforcement + recorded alerts here) |
| `kind-coxswain-calico`   | skip (=0)   | no KubeArmor installed (legacy calico-CNI test cluster; KubeArmor BPF agent never deployed there) / builder-1 / 2026-12-12 |

A context with no profile entry falls through to the fail-closed default
(expect enforcement); an unreachable cluster then `FAIL`s loudly rather than
skipping.

## Known behaviour noted during the T-65 evidence run (resolved: ADR-0016)

The operator's alert relay latched a per-node gap state after an
engine-stream re-attach (`internal/alerts/relay.go`, `follow`: a re-attach
re-reads from the last accepted alert and the first new line after it is
treated as a gap per D118; the node flag is cleared only at the next
successful attach). Consequence observed on kind-coxswain on 2026-12-12: on
a long-lived operator instance, `PolicyBlocked` stayed `Unknown`
(`AuditStreamUnavailable`) for every new Loop even though the block was
counted and the stream was live; a fresh operator (first attach, no gap)
reached `PolicyBlocked=True` within seconds (evidence:
`.samples/t65-kubearmor-e2e/00-operator-restart.txt` and
`run-a-kind-coxswain-pass/output.log`).

That behaviour was **fail-dead, not fail-closed** (architect ruling
`4bfd5ad780`), and it is resolved by ADR-0016
(`docs/adr/0016-relay-reattach-resync.md`), in two layers:

- **Layer 1 (relay):** the relay tracks the raw bytes of its last accepted
  line as an anchor; a re-attach whose re-read contains the anchor proves
  the boundary and **resyncs** (the V(1) outcome line says so), while a
  re-attach without the anchor is a genuine gap and degrades as before.
- **Layer 2 (condition):** a degraded stream (gap or unavailable) with a
  non-zero count is a proven lower bound — a gap can only under-count — so
  `PolicyBlocked` becomes `True` with an "at least N" message instead of
  `Unknown`; a count of 0 stays `Unknown` (I32).

The "fresh operator" caveat above is therefore retired: the operator only
needs to be running; the condition recovers (count>0 → True; count=0 →
Unknown) without an operator restart.

## D88 before/after

Before (on `main` at `b76e09c`): `git grep -rn KUBEARMOR_ENFORCE_EXPECTED`
→ 0 hits.
After (this PR): the variable is named only in this note and in the PO spec
commit; the lab-side profile carries the per-cluster values. Positive
control: `git grep -n KUBEARMOR_ENFORCE_EXPECTED docs/LAB-E2E-KUBEARMOR-ENFORCE-DEFAULT.md`
matches (the note mentions the variable).
