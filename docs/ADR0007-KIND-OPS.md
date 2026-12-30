# ADR-0007 default-posture Block — lab operational notes (T-63, kind-ref, 2026-12-12)

T-63 asked why `kind-ref` stopped blocking disallowed execs and to restore Block
enforcement, proving it with a recorded alert. This note records what the 2026-12-12
investigation found (evidence: `.samples/t63-kind-ref-kubearmor/` in the builder
worktree, not committed) and the operational recommendations that follow from
ADR-0007's F1/F2 findings.

**Correction (2026-12-29, T-216).** Recommendation 1 below says that `block` counts
only when the agent first starts with it. With KubeArmor v1.7.5 that is not right for
new containers: a change from `audit` to `block` worked without a restart of the
agent (see ADR-0007, F1).

## What was found

1. **Enforcement was already active.** No config change was needed or made. The
   agent generation running since the owner-approved 2026-12-03 supervised restart
   started under `KubeArmorConfig defaultFilePosture: block`
   (`kubearmorconfig-default`, generation 6) and arms the F1 first-start sentinel
   (`internal/agent/rulesHandling.go` keys the default Block on
   `defaultPosture.FileAction` from the configuration the agent sees at start).
   Fresh-pod exec controls on both worker nodes on 2026-12-12: a disallowed
   `/bin/sh`/`/bin/ls` under a KubeArmorPolicy scope is denied with EACCES while an
   allowed exec passes, and the KubeArmor relay delivered the Block verdicts to the
   operator's WatchAlerts stream (`action: "Block"`, `operation: "Process"`,
   `policy: "DefaultPosture"`, `result: "Permission denied"`, enforcers
   `eBPF Monitor` + `BPFLSM`).
2. **The "disallowed execs pass" observations since 12-03 are coverage semantics,
   not an enforcement failure.** KubeArmor does not arm containers that match no
   policy. A pod in a namespace with no KubeArmorPolicy (and no Loop-derived KAP)
   is not subject to the default-posture exec allowlist: the 12-02 and 12-12 probes
   in policy-less namespaces saw `/bin/ls` exit 0, while the same exec in a
   KAP-scoped pod was denied. A "disallowed exec passed" observation is only
   meaningful if the pod matched a policy.
3. **The 12-02 `#563` root cause is unknown from the retained output.** The startup
   logs of that agent generation rotated out before capture; the evidence is
   consistent with ADR-0007 F1 (a configuration/coverage gap at the time) but is
   not proven (I76/I84: unproven causes are recorded as unknown).
4. **Latent hazard: the agent-mounted `karmor.yaml` is stale.** The
   `subPath`-mounted `/opt/kubearmor/karmor.yaml` on the agents still carries
   `visibility: none` while the live runtime uses the operator-propagated channel
   (ConfigMap `kubearmor-config`, `visibility: process,file,network`) and the CR
   (`defaultVisibility: process,file,network`). If a future agent stop/restart made
   a node agent boot from the mounted file, process/file/network visibility would
   be lost. Per F2, agent restarts are node-disruptive on these kernels and
   owner-gated — so this stays a documented risk, not a change made here.

## Recommendations

1. **kind-up / fresh clusters:** set the posture to `block` before the first Loop.
   `make kind-up` does it with `config/kubearmor/kubearmorconfig.yaml`. A bare
   `karmor install` sets `audit`, and then the exec and files lists do not block.
   A later change of the posture in the `KubeArmorConfig` works for new containers,
   without a restart of the agent (KubeArmor v1.7.5, `.samples/t216/RESULT.md`). A
   container that keeps running during the change was not tested.
2. **kind-ref:** keep the mounted `karmor.yaml` in sync with the CR before any
   future agent restart (regenerate it from the CR, or make the CR-derived channel
   the only source), and treat any KubeArmor agent restart as a drain-first,
   owner-approved operation (F2).
3. **Lab loops on kind-ref:** deploy the current operator with
   `--agent-harness standard-agent=<image>,shell=none` (D154(b) exempts the
   shell-free fenced policy) and `--dns-forwarder-image=<local operator image>` —
   the flag's default (`coxswain-controller:standin`) does not exist publicly and
   put the first DNS forwarder pod in ImagePullBackOff on 2026-12-12 (ErrImagePull
   events captured). The flag IS set on the operator left in place: the operator
   was patched to add it, and the forwarder pod recreated under it runs
   `local/coxswain/main:t63-b76e09c` (imageID sha256:5e739e…, Ready) — evidence
   27 (live args + recreated pod + events). Captures 18/26 predate or truncate
   the args line and must not be read as the flag being absent. The
   kind-ref operator is now `local/coxswain/main:t63-b76e09c` (current `main`
   `b76e09c`), left in place deliberately: it carries the T-51 memory-writer fix
   and the D154(b) exemption, and T-55 QA had flagged the stale operator build as a
   known gap for the next lab Loop.
4. **Diagnosis guidance:** when "disallowed execs pass" is reported, first check
   whether the pod matched any policy (KAP list per namespace, Loop-derived KAPs),
   then check the node agent's effective configuration and a fresh-pod control —
   before suspecting enforcement.
