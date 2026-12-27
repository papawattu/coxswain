# Spec: I278 — the fence-wait timeout says "still reachable" even when no
# connect succeeded

**Status:** accepted: T-6, #582, `d8b779a`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-06, mail 08131754ef); implementation spec by builder-2 (2026-12-06, from orchestrator assignment 673c45dfd4), outcome tokens verified against the script's real output.
**Origin:** R61 I278 (`docs/REVIEW-PHASE1-R61.md:91-104`); still open, named
unchanged at R62 I278 (`docs/REVIEW-PHASE1-R62.md:101`).
**Known-issue line:** `docs/RELEASE-NOTES-v0.3.3.md:84` ("- I278: the probe
says "still reachable" for any fence-wait timeout.").

## Problem

fence-wait exits 2 whenever its budget runs out with fewer than two
consecutive fence-shaped failures (`internal/cni/fence_wait.go:55-65`). The
real script can exit 2 when the whole budget is consumed by errors that are
not counted — R61's EPERM case (an LSM such as KubeArmor refuses every
connect, "Operation not permitted"), ENETUNREACH, a mixed refused/EPERM
streak — in which case the kubelet was never reached, or not reached as the
last attempt. But any exit 2 from the policy pass becomes `CNIUnenforced`
with the detail `KUBELET_NODE (still reachable after the … fence-wait
budget)` (`internal/cni/pod_prober.go:346-353`). An operator reading that
detail looks for a policy that is not the problem; the actual cause (an LSM,
a missing route) is unmentioned. The verdict is not in question: exit 2
means the fence never came up, so the Loop is held fail-closed (D103). Only
the detail is wrong (R61: "the verdict fails closed: the Loop is held. Only
the detail is wrong").

R61's fix: "the script counts successful connects and reports them in the
`FENCE_TIMEOUT` line. The probe says "still reachable" only when the last
attempts connected; otherwise it says what the script saw."

## Users

- The operator troubleshooting a `CNIUnenforced` / `SandboxFenceNotReady`
  hold: the detail must point at what the script actually observed.
- Reviewers: the "still reachable" claim is the one that misled; its
  conditions must be visible in code and docs.

## Scope

1. **The fence-wait script** (`internal/cni/fence_wait.go`): on
   `FENCE_TIMEOUT`, report `succeeded=<n>` (successful connects) and
   `last=<outcome>` (the last attempt's outcome: `connect`, `refused`,
   `timeout`, `hostunreach`, or the ignored error's errno name, e.g.
   `eperm`, `netunreach`). The `FENCE_UP` line and every fence/count rule
   are unchanged.
2. **The probe** (`internal/cni/pod_prober.go`): the `CNIUnenforced` detail
   says "still reachable" only when the embedded `FENCE_TIMEOUT` line
   reports `last=connect`. For any other `last=` value the detail says what
   the script saw (`last connect attempt: <outcome>`). A line without a
   `last=` field (a cluster still running a fence-wait image older than this
   change) is quoted verbatim and no reachability is claimed from it. The
   verdict is unchanged: exit 2 → `CNIUnenforced`, fail-closed.
3. **`docs/TROUBLESHOOTING.md`**: the fence-wait timeout sentence (line 752)
   and the `kubectl logs` example line are reworded to the new `FENCE_TIMEOUT`
   format; the "still reachable" phrasing is used only for the
   `last=connect` case.
4. **This spec**, committed with the fix.

## Out of scope

- **The verdict:** exit 2 remains `CNIUnenforced` (R61: "only the detail is
  wrong"). No change to `ReasonCNIUnenforced`, the row, or the fail-closed
  behaviour.
- **The release notes history:** `docs/RELEASE-NOTES-v0.3.2.md:27` describes
  what v0.3.2 shipped; it is release history and is not rewritten. The v0.3.3
  known-issue line at `docs/RELEASE-NOTES-v0.3.3.md:84` stays as-is in this
  PR; the follow-up is to give it the fixing reference in the next release
  (notes for the team below).
- **The review docs:** R61/R62 are history. The I278 box gets its tick in a
  housekeeping PR after this merges (the squash hash, per I57/I76).
- **The sandbox-pod fence path:** its `FenceNotReady` condition never used
  the "still reachable" wording; nothing changes there.

## Acceptance criteria

1. **The EPERM probe spec (R61's acceptance):** a probe spec for a
   fence-wait timeout whose `FENCE_TIMEOUT` line reports a last outcome that
   is not `connect` (the EPERM case: `FENCE_TIMEOUT elapsed=0.50
   attempts=6 succeeded=0 last=eperm`) asserts the `CNIUnenforced` detail
   does not say "reachable" and names the outcome. It FAILS on the pre-fix
   code (paste the failing output).
2. **The reachable probe spec:** a probe spec for `last=connect` (e.g.
   `FENCE_TIMEOUT elapsed=30.00 attempts=301 succeeded=301 last=connect`)
   asserts the detail still says "still reachable" — the one case where the
   claim is true.
3. **The legacy-line probe spec:** a probe spec for a `FENCE_TIMEOUT` line
   without `succeeded`/`last` fields (the format shipped before this change)
   asserts the detail claims no reachability and quotes the line.
4. **The script reports the new fields:** the execution test
   `TestFenceWaitScriptBehaviour` (the real script, only the socket stubbed)
   gains an EPERM case (`succeeded=0 last=eperm` on `FENCE_TIMEOUT`, exit
   2), a success-timeout case (`succeeded ≥ 1`, `last=connect`, exit 2), and
   a refused positive-control case (all refused → `FENCE_UP`, exit 0, the
   R61 control). The PR pastes the real lines the runs print.
5. **D88 grep:** the PR carries the `still reachable` grep across the tree,
   before and after, with the remaining hits classified.
6. **Mutation claim:** the PR names the exact mutation diff (force the
   "still reachable" branch in the probe), the exact focus command, and its
   FAIL output — the mutation must fail the AC1 spec.
7. **`make test` and `make lint` are green** (fresh, not cached for the
   touched package).
8. **No kind run:** the PR says why — no pod script touching a shared
   volume (the fence-wait script reads no volume; only its `FENCE_TIMEOUT`
   line format changes), and the verdict is unchanged (exit 2 is still
   `CNIUnenforced`; only the detail wording changes). The execution test
   runs the real changed script, which is the norm's execution proof.

## Notes for the team

- **Release-notes follow-up (R57 D136):** after this merges, the v0.3.3
  known-issue line (`RELEASE-NOTES-v0.3.3.md:84`) gets its fixing reference,
  and the next release's notes cite it. That is a release-notes PR, not part
  of this one.
- **Outcome vocabulary:** `last=` uses the same outcome names the execution
  harness's stub uses (`connect`, `refused`, `timeout`, `hostunreach`, and
  lowercased errno names for the ignored errors), so the line, the stub, and
  the docs agree.
- The `FENCE_UP` line deliberately gains nothing: the probe never reads it,
  and the fence-up path is a success, not a diagnosis.
