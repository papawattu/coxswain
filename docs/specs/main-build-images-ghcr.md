# Spec: A0/A2 prerequisite — publish the main @ 0c2f172 image matrix to ghcr (not a release)

**Status:** accepted: T-109, images at `main-0c2f172`.
Originally proposed (PO, 2026-12-17)
**Origin:** `docs/specs/a0-dogfood-real-goal-1-todo-app.md` (T-105) prerequisite
(a): "the `main`-build operator image pushed + tag", and `docs/specs/a2-quickstart-stranger-proof.md` (T-106):
"the proof uses a published `main`-build image (a canary tag of a recorded
`main` SHA — devops pushes it as a prerequisite)". Both tasks sit `blocked` on
this prerequisite. The human decisions (T-86's release number, the todo-app PAT)
are already with the human (PO mail aeba1fe791) and do not gate this task.

## Problem

The post-v0.3.9 work (T-78 verify-go, T-95–T-103, including the T-100 in-cluster
verify bake) is not in any release, and the v0.3.10 cut (T-86) is gated on human
decisions. The two highest-value open tasks — the A0 goal-1 dogfood run (T-105)
and the A2 stranger-proof (T-106) — both need the current `main` image set
available from ghcr at a recorded tag before either can run. Without this
prerequisite, both stay parked regardless of builder availability.

## Users

- T-105 (A0 goal-1 dogfood) and T-106 (A2 stranger-proof): pin the recorded tag
  and fetch URL in their captures.
- The team: a proven main-build path that does not consume the v0.3.10 release
  number or the T-86 cut.

## Scope (devops)

1. **Build the matrix.** From `main` @ `0c2f172` (the latest code commit;
   `be0e5a3` on top is docs-only), build the full release image matrix exactly
   as `.github/workflows/release.yml` defines it: `coxswain-controller`,
   `coxswain-runner`, `coxswain-model-proxy`, `coxswain-egress-proxy`,
   `coxswain-tool-proxy` (linux/amd64 + linux/arm64) and `coxswain-verify-go`
   (linux/amd64 only).
2. **Push to ghcr** at a single recorded tag for that SHA (a main-build / canary
   tag, e.g. `main-0c2f172` — devops chooses the naming and mechanism: the
   release workflow at a non-semver tag, a manual buildx push from the devbox,
   or a GitHub pre-release). **No release tag is created and the v0.3.10 number
   is not consumed.** If a GitHub pre-release is published, it is marked
   pre-release and named so it cannot be confused with a release (and the T-86
   cut later must not collide with it).
3. **Make QUICKSTART §2's install path work at that tag.** Build
   `make build-installer IMG=ghcr.io/papawattu/coxswain-controller:<tag>` at
   `0c2f172` and make the resulting install.yaml fetchable the way a release's
   is (a pre-release asset, or — if devops judges the pre-release mechanism
   unsuitable — document the canary fetch variant in QUICKSTART §2 in the same
   PR). One of the two, recorded.
4. **Verify on a throwaway kind cluster.** Apply the built install.yaml to a
   fresh kind cluster; `kubectl rollout status
   deploy/coxswain-controller-manager -n coxswain-system` reports Ready.
   Record the commands and outputs (no Loop run is required).
5. **Record the pin.** In the task history and a mail to product-owner +
   orchestrator: the SHA, the tag, the controller digest (minimum), the full
   image list, and the exact install.yaml fetch command. T-105 and T-106 pin
   from this record.

## Out of scope

- The v0.3.10 release cut (T-86; gated on the human's decisions; the post-cut
  kind run stays with it).
- The A0/A2 runs themselves (T-105/T-106; builder work).
- Any operator code change: this task publishes `0c2f172` as-is, no
  cherry-picks, no fixes.
- The A0.1 live-homelab work (separate spec, this branch).

## Acceptance criteria

1. All six matrix images exist on `ghcr.io/papawattu/` at the recorded tag,
   built from `0c2f172`; tag + digests recorded.
2. The install.yaml built at `0c2f172` applies to a fresh kind cluster and the
   controller rollout is Ready; the command + output are recorded (per R25
   I84: no PASS without the output).
3. The install.yaml is fetchable at the recorded tag via QUICKSTART §2's path;
   the fetch command + the pasted output (install.yaml head, image tags) exist.
4. No release tag is created and the v0.3.10 number is untouched; the T-86 cut
   remains clean against `0c2f172`.
5. The record (SHA, tag, digests, image list, fetch command) is in the task
   history and in a mail to the PO.

## Verification

Devops evidence in the PR/task: the build + push log tails, the rollout status
output, the fetch command + output. Evidence captures open with a `# sha:`
header (R42 I168). The cluster used is a throwaway kind cluster and is removed
after.
