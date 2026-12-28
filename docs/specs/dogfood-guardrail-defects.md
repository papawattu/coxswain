# Spec: dogfood guardrail defects (T-113 D1 to D6)

**Status:** accepted, not in a release yet. Slice 1: T-129, #711, `a200649`.
Slice 2: T-130, #714, `9af4ee9`. Criterion 8 of slice 2 (the status in
`docs/ADOPTION-DEFECTS.md`) is still to do, in T-140.
(product-owner, 2026-12-27)
**Origin:** `docs/ADOPTION-DEFECTS.md`, run 2026-12-18. All six entries were
"unsliced". Phase 9 cannot close while a P1 is open.
**Shape:** two slices that touch different files and can run at the same time.

## Problem

T-113 followed `docs/DOGFOOD.md` and `config/samples/dogfood-homelab.yaml` as
written. The run needed five changes by hand before it could work:

| Defect | What happened | Severity |
|---|---|---|
| D1 | The Loop stayed Pending: nothing let the operator read the run's Secrets | not set |
| D2 | The sample's quota rejected the clone Job, which declares no resources | P1 |
| D3 | KubeArmor had no pod on the control-plane node, so the sandbox was held | P1 |
| D4 | The sample skips plan approval, because `approval.mode` defaults to Auto | P1-equivalent |
| D5 | The `go` preset fails any goal that must add tests or `go.mod` | not set |

D6 (P2) is different: local-path storage has no snapshots, so checkpoints don't
work there. The run carried on without them.

## Users

- **The owner,** who relies on the guardrails to protect the homelab cluster.
- **Whoever runs a dogfood goal,** who should not have to patch the sample.
- **Anyone who puts a Loop in a namespace with a ResourceQuota.** D2 affects
  them too, not only dogfood runs.

## Decisions

- **D2: the operator declares resources; the quota stays.** D2 offered a
  count-only quota instead. That would remove the CPU and memory caps that
  protect the owner's workloads, and T-110 found that some API servers reject
  `count.*` keys.
- **D4: the sample uses `approval.mode: Manual`.** The CRD default stays Auto.
- **D5: the sample keeps `preset: go`.** It is the stricter choice, and a wrong
  choice fails visibly. The procedure says when to use `none` and what that
  gives up.
- **D3 and D6: a check before the run, and a stated limit.** KubeArmor and the
  storage class belong to the cluster, not to Coxswain's install.

## Slice 1: every Job container declares resources (D2, operator code)

1. Every container and init container in every pod that the operator **or the
   `cox` CLI** creates in a Loop's namespace declares CPU and memory requests
   **and** limits. At `406515d` these have none:
   - the clone Job's container;
   - the deliver Job's three containers (clone-base, import-agent and push);
   - the memory writer's container;
   - the sandbox's `phase-init` and memory copy-in init containers;
   - the CLI's plan peek pod (`internal/cli/workspace.go`) and memory peek pod
     (`internal/cli/memory_reader.go`). Without the first, the quota would stop
     `cox plan` and `cox approve`, so the owner could not approve a plan.

   The list came from reading the code. The spec in criterion 2 decides
   whether it is complete.
2. A spec builds each of those pods and fails, naming the pod and container,
   if one has no resources. Removing the clone container's resources makes it
   fail; the PR shows that diff, the command and the output.
3. On kind, a Loop with `approval.mode: Manual`, in a namespace with the
   sample's ResourceQuota as this PR ships it, goes from clone to a delivered
   PR. The plan is read with `cox plan` and approved with `cox approve`. The evidence shows zero
   `FailedCreate` events that mention the quota.
4. The PR shows the same run failing on `main` before the fix, as the control.
5. If the sample's quota is too small for one Loop, the PR raises it and shows
   the sum. The CPU and memory caps stay in the quota, and the operator's
   defaults are not cut to fit it.
6. The clone and deliver limits are large enough for a clone of this
   repository. The kind run in criterion 3, or a second one, uses it.
7. `docs/UPGRADE.md` says these pods now have limits, and gives the values.

## Slice 2: the procedure works as written (D1, D3 to D6, docs and sample)

1. **D1.** The sample includes the RoleBinding that lets the operator read
   Secrets in the run namespace. The procedure labels each Secret the Loop
   names with `coxswain.io/usable=true`.
2. **D4.** The sample sets `spec.approval.mode: Manual`. The procedure says that
   Auto skips the owner's approval of the plan.
3. **D5.** The procedure and the sample say: use `preset: none` when the goal
   must add or change tests, `go.mod` or `go.sum`. They also say what is lost:
   the protected paths and the Go canary. The run card records the choice.
4. **D3.** The procedure has a check, before the run, that KubeArmor has a ready
   pod on every node a sandbox can use. It gives the toleration that fixes a
   tainted control-plane node.
5. **D6.** The procedure says checkpoints need a VolumeSnapshotClass, and that
   on local-path storage a run has none.
6. The rendered sample passes `kubectl apply --dry-run=server` against the
   current CRDs. The PR pastes the command and its output.
7. **The proof.** On kind-ref, a Loop made from the sample by following the
   procedure, with no step that isn't in it, reaches `AwaitingApproval`. The
   sandbox was not held for Secrets or for KubeArmor. Under the same quota,
   `cox plan` prints the plan, `cox approve` accepts it, and the Loop moves to
   `Implementing`. If slice 1 has not merged, this proof waits for it, because
   the quota would stop the clone.
8. Each fixed entry in `docs/ADOPTION-DEFECTS.md` gets its status after the
   merge, with the squash hash.

## Out of scope

- Changing the CRD defaults for `approval.mode` or `verify.preset`.
- Installing KubeArmor or a snapshot driver.
- The todo-app re-run itself. That is T-120, and it needs T-119 too.
