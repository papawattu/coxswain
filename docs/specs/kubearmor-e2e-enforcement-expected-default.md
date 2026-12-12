# Spec: the lab e2e KubeArmor check expects enforcement by default — fail closed, opt out loud

**For builder-1 (lab e2e + a docs note in this repo).** The silent skip of
the KubeArmor e2e check on kind-coxswain is exactly what let the T-61 gap
hide for nine days; this spec makes the skip impossible-by-default.

## Problem

The lab e2e's KubeArmor check was **skipped on kind-coxswain by default** —
`KUBEARMOR_ENFORCE_EXPECTED=0` (T-39 context, 12-08) — while kind-coxswain's
KubeArmor v1.7.5 was enforcing but recording no alert at all (the T-61 gap,
root-caused 12-12). Every green e2e run in that window carried a silently
skipped enforcement check; the defect was only found by a manual lab
investigation.

The variable does not exist in the coxswain repo (verified on main:
`grep -rn KUBEARMOR_ENFORCE_EXPECTED` = 0 hits) — it is a lab-side e2e
context. **Owner ruling on where the default lives:** the default lives in
the **lab e2e profile (lab-side)**, not as a variable in the coxswain repo.
The default must be **expect enforcement, fail closed**. A per-cluster
opt-out must be **explicit, documented, and loud** — never a silent default.

## Users

- every future e2e/acceptance run on the lab clusters (a green run must
  mean the check ran, or said loudly that it skipped and why);
- the team trusting a green e2e to mean KubeArmor enforcement was verified.

## Scope

1. A design note in the coxswain repo (`docs/`) recording the ruling above.
2. The lab-side e2e change: default expect-enforcement; loud, documented
   opt-out; kind-coxswain profile set to expect enforcement (T-61 proved
   enforcement + recorded alerts there).
3. A passing e2e KubeArmor check run on kind-coxswain as proof.

## Out of scope

- `test/e2e/kubearmor-exec-block.sh` in this repo: it already asserts
  enforcement unconditionally (no gate); no change.
- CI / GitHub Actions: no KubeArmor there; nothing to change.
- Operator D30 / PolicyBlocked behaviour.
- kind-ref: separate spec filed alongside
  (`kindref-kubearmor-enforcement-restore.md`).

## Acceptance criteria

1. **Design note on main.** A PR commits a note under `docs/` that states:
   the default is expect-enforcement (fail closed); the default lives in the
   lab e2e profile (lab-side), not the coxswain repo; an opt-out requires an
   explicit env/flag **plus** a documented reason + owner + date and prints
   a prominent WARNING carrying that reason; and it cites T-61 as the
   motivating case. Before/after grep shown (D88).
2. **Default is fail-closed, shown.** The lab e2e's KubeArmor check defaults
   to expecting enforcement: shown by the e2e source (the default value)
   AND by behaviour — a run with no opt-out on a cluster without
   enforcement FAILS loudly. If proving the failure would degrade a live
   cluster, show the source default + the failure path and say so honestly
   (I84: no PASS claimed for a step not proven).
3. **kind-coxswain expects enforcement and PASSES.** The lab e2e's KubeArmor
   check run on kind-coxswain passes end-to-end with evidence: the allowed
   exec runs (rc 0), the disallowed exec is blocked (rc 255 + permission
   denied), and — per T-61 — the recorded Block-alert line is present on the
   operator's stream. Any skipped step is printed as SKIP with a reason and
   never as PASS (I84).
4. **Every remaining opt-out is loud and documented.** Any cluster left with
   enforcement intentionally off has a documented reason + owner + date in
   the lab config, and its skip prints the WARNING line with that reason in
   the e2e output (the WARNING path shown in evidence, not just asserted).
