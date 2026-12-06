# coxswain - AI Agent Guide

## Review protocol

A separate reviewer agent reviews the builder's work. **Code is reviewed on
pull requests; design is reviewed in review docs.**

### Pull requests (code — from Phase 1 slice C2 onward)

- **Never commit to `main` directly.** One branch and one PR per slice or
  review item: `slice/<id>-<short-name>` (e.g. `slice/c2-model-proxy`) or
  `fix/<id>-<short-name>` (e.g. `fix/i34-agent-env`).
- **Open the PR as a draft early** and push as you go. The PR description
  names the slice / issue IDs it closes and how it was verified (tests, and
  a kind run for anything that changes the sandbox pod).
- **Mark it ready for review** when CI (`make test`, `make lint`, and the
  kind e2e once it exists) is green and the slice's acceptance is met.
  (D40: the builder marks PRs ready via the GraphQL API —
  `gh api graphql -f query="mutation{markPullRequestReadyForReview(input:{pullRequestId:\"$ID\"}){pullRequest{isDraft}}}"`
  where `ID=$(gh api repos/<owner>/<repo>/pulls/<n> --jq .node_id)`. The
  `gh pr ready` CLI command requires the `workflow` scope which the
  harness-injected token lacks; the GraphQL mutation works with the
  stored fine-grained PAT.)
- **The reviewer reviews on the PR with comment reviews, not approvals.** The
  builder, reviewer and owner all act through the same GitHub account, and GitHub
  does not let an account approve its own PR — so a required approval could never
  be satisfied. Instead: the reviewer submits a **Comment** review whose body
  starts with the verdict (`Verdict: OK`, `Verdict: OK + notes`, or
  `Verdict: CHANGES`). Each finding is an inline comment. P1 findings stay
  **unresolved** until fixed; **required conversation resolution** makes them
  block the merge. The builder addresses each comment with a follow-up commit on
  the branch (don't force-push over reviewed commits) and replies on the thread.
- **The builder never resolves a review thread.** It pushes the fix and
  replies with what changed and how it was verified; the **reviewer**
  re-checks and resolves the thread (or replies with what's still wrong). A
  later review with `Verdict: OK` supersedes an earlier `Verdict: CHANGES`.
- **The owner merges** when the verdict is OK and no threads are open. Neither
  the builder nor the reviewer merges to `main`. Squash-merge with the PR title
  as the subject (`C2: …`, `I34: …`).
- **After merge:** delete the branch, pull `main`, and start the next slice
  from it.

### Review docs (design, cross-cutting issues, owner decisions)

- **Review docs:** `docs/REVIEW-PHASE<N>.md` (round 1) and
  `docs/REVIEW-PHASE<N>-R<k>.md` (round k). All rounds share one format:
  P1/P2/P3 issues, each with a checkbox, **Where / Problem / Fix /
  Acceptance**. Issue IDs (`I<n>`, `D<n>`) are unique across rounds.
- **Each review is one commit** with subject `review(phase<N>-r<k>): …`,
  touching `docs/` only, tagged `review/phase<N>-r<k>` (lightweight tag).
  Review docs go through a PR too (branch `review-phase<N>-r<k>`, hyphens so it never clashes with the tag) once `main`
  is protected; the tag is applied to the merged commit.
- **What goes where:** a finding about specific lines of code → PR review
  comment. A finding about design, an ADR, the plan, or something spanning
  several slices, or a question for the owner → review doc.
- **Builder: watch for new reviews** with `git tag -l 'review/*'` (or
  `git log --grep '^review('`). Before each work session, read any review
  tagged since your last one. P1 items block the next phase.
- **Closing an issue (I57):** tick its box in the review doc and add the fixing
  commit hash ONLY — do not rewrite the item's text (the item's problem/fix/
  acceptance text is the reviewer's; the closer just ticks the box and appends
  the hash). Reference the issue ID in the fix commit subject
  (e.g. `I6: …`). Don't edit other parts of a review doc; reply to a
  verdict by adding a `Builder response:` line under the issue.
  **Tick only after the fix has MERGED, and cite the squash hash** — the
  merge commit's subject on `main`, not the branch HEAD or a pre-merge hash
  (I76: a box ticked from a branch hash before merge is wrong and unmergeable
  in place). The tick is part of a review-doc PR (a later round or a
  housekeeping commit), never on the fix branch itself while it is still
  unmerged.
- **After replying to review threads, confirm no review is stuck PENDING**
  (I76). A reply posted while a review is in the PENDING state is invisible
  and blocks the reviewer's review. After posting replies, run
  `gh api repos/<owner>/<repo>/pulls/<n>/reviews --jq '[.[]|select(.state=="PENDING")|.id]'`
  and confirm it prints `[]` before ending the turn. If a review is PENDING,
  submit it yourself (event COMMENT — builder, reviewer and owner share one
  GitHub account, so there is no "not yours") and re-run the check until it
  prints `[]`.
- **Work a queue of items to completion without stopping to ask** (I76). When
  handed a list of independent review items, carry on through the whole queue
  — branch, fix, PR, reply, mark ready — and only stop at the end of the
  queue or at a genuine blocker (a decision that needs the owner, a host
  memory limit, a credential scope). Don't pause after each item to ask
  "shall I continue?"; the queue is the instruction.
- **Stage explicit paths, never `git add -A`** (I31). The owner and reviewer
  both edit files in the same tree; `git add -A` sweeps their in-progress edits
  (e.g. the owner's `CONTEXT.md` direction change) into builder commits and
  mis-attributes product-direction changes to bug fixes. Always `git add
  <explicit files>` so a commit contains only what the builder changed. Don't
  rewrite history to fix an accidental sweep — note it and use explicit paths
  from then on.
- **Never commit evidence or knowledge dirs** (I68). `.samples/` and `.gnosis/`
  are never committed. Never `git add -f` under them. If a file under either
  path is tracked, `make lint` fails (the guard below).
- **Quote plan/ADR text only after grepping it** (I68). Before citing a line
  from a plan, ADR, or review doc, grep it to confirm it exists, and cite the
  file and line (e.g. `docs/TDD-PLAN-PHASE2.md:1245`). Don't justify an
  out-of-scope change with a plan line that doesn't exist.
- **Use only your own credentials; never search for, read or print other
  credentials** (I58, D48). That covers tokens, PATs, env and secret files,
  and credential stores. Never run `gh auth token` (it prints the session's
  GitHub token in full). If a push is rejected (e.g. a workflow scope
  limitation), report it and stop — do not go looking for other credentials
  to retry. `.github/workflows` edits are an owner push: the builder stops
  and reports, and the owner pushes that commit.

## Project Structure

**Single-group layout (default):**
```
cmd/main.go                    Manager entry (registers controllers/webhooks)
api/<version>/*_types.go       CRD schemas (+kubebuilder markers)
api/<version>/zz_generated.*   Auto-generated (DO NOT EDIT)
internal/controller/*          Reconciliation logic
internal/webhook/*             Validation/defaulting (if present)
config/crd/bases/*             Generated CRDs (DO NOT EDIT)
config/rbac/role.yaml          Generated RBAC (DO NOT EDIT)
config/samples/*               Example CRs (edit these)
Makefile                       Build/test/deploy commands
PROJECT                        Kubebuilder metadata Auto-generated (DO NOT EDIT)
```

**Multi-group layout** (for projects with multiple API groups):
```
api/<group>/<version>/*_types.go       CRD schemas by group
internal/controller/<group>/*          Controllers by group
internal/webhook/<group>/<version>/*   Webhooks by group and version (if present)
```

Multi-group layout organizes APIs by group name (e.g., `batch`, `apps`). Check the `PROJECT` file for `multigroup: true`.

**To convert to multi-group layout:**
1. Run: `kubebuilder edit --multigroup=true`
2. Move APIs: `mkdir -p api/<group> && mv api/<version> api/<group>/`
3. Move controllers: `mkdir -p internal/controller/<group> && mv internal/controller/*.go internal/controller/<group>/`
4. Move webhooks (if present): `mkdir -p internal/webhook/<group> && mv internal/webhook/<version> internal/webhook/<group>/`
5. Update import paths in all files
6. Fix `path` in `PROJECT` file for each resource
7. Update test suite CRD paths (add one more `..` to relative paths)

## Critical Rules

### Never Edit These (Auto-Generated)
- `config/crd/bases/*.yaml` - from `make manifests`
- `config/rbac/role.yaml` - from `make manifests`
- `config/webhook/manifests.yaml` - from `make manifests`
- `**/zz_generated.*.go` - from `make generate`
- `PROJECT` - from `kubebuilder [OPTIONS]`

### Never Remove Scaffold Markers
Do NOT delete `// +kubebuilder:scaffold:*` comments. CLI injects code at these markers.

### Keep Project Structure
Do not move files around. The CLI expects files in specific locations.

### Always Use CLI Commands
Always use `kubebuilder create api` and `kubebuilder create webhook` to scaffold. Do NOT create files manually.

### E2E Tests Require an Isolated Kind Cluster
The e2e tests are designed to validate the solution in an isolated environment (similar to GitHub Actions CI).
Ensure you run them against a dedicated [Kind](https://kind.sigs.k8s.io/) cluster (not your “real” dev/prod cluster).

## After Making Changes

**After editing `*_types.go` or markers:**
```
make manifests  # Regenerate CRDs/RBAC from markers
make generate   # Regenerate DeepCopy methods
```

**After editing `*.go` files:**
```
make lint-fix   # Auto-fix code style
make test       # Run unit tests
```

### Test norms (R16 I43; R20 I49; R21 I55; R25 I84; R26 I90; R28 I92; R49 I220; R50)

- Every object the controller reconciles gets at least one **same-Loop**
  envtest spec that changes an input and re-reconciles, asserting the object
  is **updated** (or deleted) — not just created. (The I42c finding: a
  no-op mutate froze NetworkPolicy specs at creation and no spec caught it.)
- Every gate spec must **FAIL when the gate is disabled**: disable the gate in
  a scratch copy, run the spec, and confirm it fails before claiming a gate
  is tested. Don't commit the mutation; record the result in the PR.
- Every decision that reads pod, container, or Job status gets a spec for
  **each in-progress state** (Waiting, Running, a Job with neither Failed nor
  Succeeded) as well as each terminal state, asserting **no decision** while
  in progress (the I49/S5a finding: `verifyOutcome` mapped a still-running
  check to "iterate").
- Mutations run in a **scratch worktree** (`git worktree add`), never in the
  working tree. Record the result; delete the worktree.
- **After any mutation KIND run, redeploy a build of `main` and say so in the
  PR** (I76). A mutation operator left deployed (e.g. a budget-gate-disabled
  build) is a live hazard: it masks the real behaviour and can confuse a
  later reviewer or run. Redeploy the real `main` image after the mutation
  run, and record in the PR that the cluster was restored to `main`.
- Kind-run logs and generated evidence are **never discarded or redirected to
  `/dev/null`**.
- **Paste command output for any "shown working" claim; never state an
  unverified root cause** (I76). A claim that something works on kind (or
  anywhere) must carry the actual command + output in the PR or review reply,
  not a bare assertion. A doc comment or message that asserts *why* something
  happened (a root cause) is only allowed when that cause was actually
  verified (a kind test, a log, a repro); otherwise state that the cause is
  unknown and the observation is unexplained. Don't write a confident cause
  that a test disproves.
- **Evidence captures open with a `# sha:` header** (R42 I168). Every capture
  (a log or evidence file) opens with `# sha: $(git rev-parse HEAD)`, one run
  per file, and a capture that carries no sha line says so in a labelled
  `# NOTE` header (the shape #344's note 3b used).
- Any shell script embedded in Go (Job or init-container scripts) has an
  **execution test**: it runs the real generated script with only path or host
  constants substituted, before any kind run. A standalone hack script (e.g.
  `hack/sample-run.sh`) is verified the same way: **execute the real changed
  block with stubbed commands**, not a re-implementation. Copy the exact lines
  into a harness that stubs the external commands (a fake `kubectl` on the
  PATH), and run it — don't paraphrase the logic into a test that may diverge
  from the committed script.
- **A pod-script change that touches a volume shared across containers or Jobs needs a kind run** (R55 I263(c)). An execution test runs every step as one uid, so it cannot see a failure that depends on who owns the volume (git's `safe.directory` "dubious ownership" check, file modes, fsGroup). F67 (#331) merged with "Kind: not required" and broke every PR delivery in v0.1.3; only the J1d kind run found it. "Kind: not required" is acceptable only when no shared volume is involved, and the PR says so.
- When a reviewer names a mutation, the builder applies **exactly** that diff
  in a scratch worktree and records the result. A broader mutation doesn't
  count.
- **When a change moves the meaning of a marker, a gate, a window or a read
  path, grep the old wording across `internal/` and `docs/` before the
  verdict, and paste the grep with a positive control** (R39 D88). A comment
  or doc elsewhere that still describes the old meaning is a finding.
- **An e2e never prints PASS for a skipped or unproven step** (R25 I84). If a
  step is skipped (e.g. a condition is not met, a resource is absent), the
  script must say so explicitly and must not print a PASS line for that step.
  If a step is attempted but its outcome is not verified (e.g. the evidence
  was captured before the operation completed), the script must record the
  uncertainty, not a PASS.
- **A validation checks the content's meaning, not just that it parses**
  (R25 I84). A `jq` or `python -c` that only asserts the JSON is well-formed
  (e.g. `jq .` succeeds) is not a validation. It must assert a meaningful
  field (e.g. `.kind == "Event"`, `.status == "Succeeded"`, `.metadata.name
  == "expected"`). A file that parses but is the wrong resource or the wrong
  shape must fail the validation.
- **An evidence claim names the file and line it comes from** (R25 I84). A
  claim in a PR or review reply that cites evidence (a log line, a condition,
  a phase) must name the file path (relative to the repo or the evidence dir)
  and, where practical, the line number or a grep pattern. "The log shows X"
  without naming the file is not an evidence claim.
- **A claimed cause must be shown, not inferred** (R25 I84, extending I76).
  "Would have completed if given time", "the Job was probably still starting",
  and similar speculative causes are not evidence. A cause is only stated when
  it is demonstrated by a log, a repro, or a kind run that shows the cause and
  effect. Otherwise state the observation (what the evidence shows) and that
  the cause is unknown.
- **Never dump a Secret into evidence** (R25 I84, A6). `kubectl get secret
  -o json` or `-o yaml` into an evidence file leaks the Secret's data (tokens,
  passwords). Evidence may record the Secret's **name, type, and key names**
  (e.g. `kubectl get secret git-cred -o go-template='{{.type}} {{range $k, $v := .data}}{{$k}} {{end}}'`),
  never its data.
- **A release defect found by an e2e is reported and fixed in the release,
  never worked around in the script** (R26 I90). If the e2e fails because
  `install.yaml` is missing a resource (an RBAC rule, a
  ValidatingAdmissionPolicyBinding, a Namespace) or a rendered manifest is
  wrong, the fix is in the release (the kustomization, the build script, or
  the operator code) — not a hand-applied `kubectl apply` or a patch in the
  e2e script. A workaround in the script hides the defect from every future
  release and from the review.
- **A defect found after a release gets a notice on that release's page**
  (R57 D136). Put a notice at the top of the release's GitHub page that names
  the defect, the fix PR and the release that fixes it (as on v0.1.3's
  page), and keep the original notes below it. The next release's notes cite
  the notice.
- **A fallback must surface its failure before it degrades** (R26 I90). If
  the operator falls back to a degraded path (e.g. a best-effort ConfigMap
  ensure, a missing-escalation fallback), it must emit an Event or set a
  condition (e.g. `ModelAvailable=False`, a `Degrade` condition) so the
  degradation is visible to `kubectl cox describe` and the review. A silent
  fallback that hides a missing permission or a missing resource turns a
  loud failure into a confusing one-line PR body or a stuck Loop.
- **Every fix branch starts from `main`** (R26 I90). When opening a branch
  to fix an issue, always `git checkout -b <branch> origin/main` (or
  `git checkout -b <branch> main` after a pull). Never cut a fix branch
  from a feature branch or a release branch — that carries unreviewed
  changes from the parent branch into the fix PR and muddies the review.
- **Rebase in a worktree, never in the shared checkout** (R43 D91(a), I184).
  The shared tree (`/home/jamie/projects/coxswain`) stays on `main` so every
  reader's `git grep` and `make test` answer about `main`. A hand rebase
  happens in its own `git worktree add`, and the worktree is removed after.
- **A behaviour PR does not merge until its evidence exists** (R42/R43
  D90/D91(b)). Every mutation the body names and every cluster item it owes
  has output before the merge, not after. A resource pause (disk, memory,
  cluster) blocks merges; it never lowers the evidence bar. Docs-only
  changes are the only exception.
- **Kill by PID, never `pkill -f`** (R26 I90). `pkill -f <pattern>` matches
  any process whose full command line contains the pattern, which can kill
  an unrelated process (e.g. a shell that has the pattern in its
  arguments, or the builder's own agent process). Record the PID when you
  start the process and kill that PID:
  `cmd & pid=$!` then `kill "$pid"`. Don't use `kill $(pgrep -x <name>)`
  — `pgrep -x` matches every process with that exact name, which can be an
  unrelated process of the same name (the builder's own agent, a system
  service), so the kill can hit the wrong process.
- **Every RBAC rule the new code needs must be exercised on kind, not only
  envtest** (B1 storageclasses P1). envtest runs as cluster-admin, so a missing
  rule OR a rule under the wrong API group is invisible there. A marker that
  names the wrong group (e.g. `groups=""` for `storageclasses`, which lives in
  `storage.k8s.io`) passes envtest but wedges a fresh kind install (129x
  `failed to list ... forbidden`, and a Loop delete can hang on the checkpoint
  finalizer). Before marking a slice ready: (a) the RBAC coverage test must
  check each resource's group against a trusted table (not just the presence of
  a rule for the resource), so a wrong group fails the test; (b) deploy to a kind
  cluster and confirm `kubectl auth can-i <verb> <resource>
  [--subresource=<sub>] --as=<the operator's ServiceAccount>` returns yes for
  every rule the new code reads, and that the operator log has **zero**
  `forbidden` errors after a Loop lifecycle (create + delete) that exercises
  the new reads. Show both in the PR. For a subresource, pass
  `--subresource=<sub>`: `can-i get pods/log` reads `pods/log` as a resource
  *name* and answers `yes` whether or not the rule exists (R43 I180). The
  same check run **before** the fix must print `no`; paste that `no` as the
  positive control beside the `yes`.
- **A count or grep used as evidence needs a positive control** (R28 I92).
  Show the same pattern matching a line known to contain it, or present the
  count as a before/after pair where the "before" is non-zero. #165 counted
  `grep -c "…op=updated"` against operator logs that log JSON
  ("op": "updated"), so the count was 0 whether the defect existed or not
  and proved nothing.
- **A mutation claim names the exact diff and the exact focus command, with
  its output** (R28 I92). The reviewer re-runs both; a paraphrased diff or a
  "the spec fails" claim without the command is not a mutation claim. #160
  claimed a mutation B that fails a spec; with that exact diff the spec
  passed because the spec did not isolate the field under test.
- **Evidence is saved before the thing it describes goes away** (R28 I92).
  Tee the operator log into `.samples/` before a rollout or replacement
  takes the pod's history with it. #164's first kind proof was claimed in
  prose, but the operator pod was replaced and its log was never saved.
- **A claim that a tool or cluster is broken carries the failing command
  and its output** (R28 I92). No workaround is built on an unshown fault.
  #164 claimed "dockerd can't reach the kind node" and added a local
  registry plus node containerd edits to route around it; the real cause was
  that `kind` was not on `PATH`, and `~/go/bin/kind load` worked.
- **Never edit another author's comment** (R28 I92). Reply instead. Editing
  a reviewer's comment body rewrites the record the review is built on.
- **No `timeout` around `go test` and no long `sleep` in capture
  commands** (R28 I92). Use `make test`; wait on a condition with a bounded
  poll. `timeout 240 go test` and `sleep 3600` left envtest apiserver/etcd
  orphans holding GiBs during R28.
- **Use `~/go/bin/kind`** (or put it on `PATH` in hack scripts) (R28 I92).
  A `kind` not found on `PATH` is not a kind fault — check `~/go/bin` first
  before claiming the tooling is broken (see the rule above).
- **A feature that consumes a third-party component's output is proven with
  that component's REAL output** (R49 I220). A spec parses a line captured
  from the real component (testdata copied byte for byte, not hand-written),
  and one kind run shows a non-empty result end to end. An RBAC proof
  (`can-i` plus zero `forbidden`) is not enough: F62's relay merged on RBAC
  evidence alone and never saw a real KubeArmor alert (wrong key case, no
  stdout logging, a false zero from an attached-but-silent stream).
- **Dry-run every generated manifest against the real CRD** (R49 I226(e)).
  A tool that emits a Kubernetes object (`cox policy suggest`, a rendered
  policy) is checked with `kubectl apply --dry-run=server` on a cluster with
  the current CRD installed. A candidate can pass every unit test and still
  be rejected by a CRD rule, as the run-7 `suggest` candidate was.
- **An order-dependent mutation is run with `-count` of at least 20**
  (R50). A spec whose outcome depends on map iteration or goroutine order
  can pass a single run with the mutation applied. Run the mutation at least
  20 times and report the FAIL count.
- **A mutation of a clause that appears more than once targets the exact
  occurrence** (R50 I235(a)). Check the occurrence count before replacing.
  The first I224 mutation removed the exec rule's identical
  `!e.contains('/../')` instead of the files rule's, and passed for the
  wrong reason.
- **A builder's root-cause claim carries the failing output** (R50 I234(f),
  extending I76 and R25 I84). "Envtest does not enforce X" or "the tool is
  broken" is accepted only with the failing command and its output. In P6c
  the output showed RBAC (`User … cannot update resource "loops/status"`),
  not the claimed admission gap.
- **A test-only flake fix shows a before/after under load** (R50, #419).
  Run the old and new spec under the same stress (CPU burners,
  `GOMAXPROCS=1`, `-count=200`) and report both failure counts.

## CLI Commands Cheat Sheet

### Create API (your own types)
```bash
kubebuilder create api --group <group> --version <version> --kind <Kind>
```

### Deploy Image Plugin (scaffold to deploy/manage ANY container image)

Generate a controller that deploys and manages a container image (nginx, redis, memcached, your app, etc.):

```bash
# Example: deploying memcached
kubebuilder create api --group example.com --version v1alpha1 --kind Memcached \
  --image=memcached:alpine \
  --plugins=deploy-image.go.kubebuilder.io/v1-alpha
```

Scaffolds good-practice code: reconciliation logic, status conditions, finalizers, RBAC. Use as a reference implementation.


### Create Webhooks
```bash
# Validation + defaulting
kubebuilder create webhook --group <group> --version <version> --kind <Kind> \
  --defaulting --programmatic-validation

# Conversion webhook (for multi-version APIs)
kubebuilder create webhook --group <group> --version v1 --kind <Kind> \
  --conversion --spoke v2
```

### Controller for Core Kubernetes Types
```bash
# Watch Pods
kubebuilder create api --group core --version v1 --kind Pod \
  --controller=true --resource=false

# Watch Deployments
kubebuilder create api --group apps --version v1 --kind Deployment \
  --controller=true --resource=false
```

### Controller for External Types (e.g., from other operators)

Watch resources from external APIs (cert-manager, Argo CD, Istio, etc.):

```bash
# Example: watching cert-manager Certificate resources
kubebuilder create api \
  --group cert-manager --version v1 --kind Certificate \
  --controller=true --resource=false \
  --external-api-path=github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1 \
  --external-api-domain=io \
  --external-api-module=github.com/cert-manager/cert-manager
```

**Note:** Use `--external-api-module=<module>@<version>` only if you need a specific version. Otherwise, omit `@<version>` to use what's in go.mod.

### Webhook for External Types

```bash
# Example: validating external resources
kubebuilder create webhook \
  --group cert-manager --version v1 --kind Issuer \
  --defaulting \
  --external-api-path=github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1 \
  --external-api-domain=io \
  --external-api-module=github.com/cert-manager/cert-manager
```

## Testing & Development

```bash
make test              # Run unit tests (uses envtest: real K8s API + etcd)
make run               # Run locally (uses current kubeconfig context)
```

Tests use **Ginkgo + Gomega** (BDD style). Check `suite_test.go` for setup.

## Deployment Workflow

```bash
# 1. Regenerate manifests
make manifests generate

# 2. Build & deploy
export IMG=<registry>/<project>:tag
make docker-build docker-push IMG=$IMG  # Or: kind load docker-image $IMG --name <cluster>
make deploy IMG=$IMG

# 3. Test
kubectl apply -k config/samples/

# 4. Debug
kubectl logs -n <project>-system deployment/<project>-controller-manager -c manager -f
```

### API Design

**Key markers for** `api/<version>/*_types.go`:

```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"

// On fields:
// +kubebuilder:validation:Required
// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:MaxLength=100
// +kubebuilder:validation:Pattern="^[a-z]+$"
// +kubebuilder:default="value"
```

- **Use** `metav1.Condition` for status (not custom string fields)
- **Use predefined types**: `metav1.Time` instead of `string` for dates
- **Follow K8s API conventions**: Standard field names (`spec`, `status`, `metadata`)

### Controller Design

**RBAC markers in** `internal/controller/*_controller.go`:

```go
// +kubebuilder:rbac:groups=mygroup.example.com,resources=mykinds,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mygroup.example.com,resources=mykinds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=mygroup.example.com,resources=mykinds/finalizers,verbs=update
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
```

**Implementation rules:**
- **Idempotent reconciliation**: Safe to run multiple times
- **Re-fetch before updates**: `r.Get(ctx, req.NamespacedName, obj)` before `r.Update` to avoid conflicts
- **Structured logging**: `log := log.FromContext(ctx); log.Info("msg", "key", val)`
- **Owner references**: Enable automatic garbage collection (`SetControllerReference`)
- **Watch secondary resources**: Use `.Owns()` or `.Watches()`, not just `RequeueAfter`
- **Finalizers**: Clean up external resources (buckets, VMs, DNS entries)

### Logging

**Follow Kubernetes logging message style guidelines:**

- Start from a capital letter
- Do not end the message with a period
- Active voice: subject present (`"Deployment could not create Pod"`) or omitted (`"Could not create Pod"`)
- Past tense: `"Could not delete Pod"` not `"Cannot delete Pod"`
- Specify object type: `"Deleted Pod"` not `"Deleted"`
- Balanced key-value pairs

```go
log.Info("Starting reconciliation")
log.Info("Created Deployment", "name", deploy.Name)
log.Error(err, "Failed to create Pod", "name", name)
```

**Reference:** https://github.com/kubernetes/community/blob/master/contributors/devel/sig-instrumentation/logging.md#message-style-guidelines

### Webhooks
- **Create all types together**: `--defaulting --programmatic-validation --conversion`
- **When`--force`is used**: Backup custom logic first, then restore after scaffolding
- **For multi-version APIs**: Use hub-and-spoke pattern (`--conversion --spoke v2`)
  - Hub version: Usually oldest stable version (v1)
  - Spoke versions: Newer versions that convert to/from hub (v2, v3)
  - Example: `--group crew --version v1 --kind Captain --conversion --spoke v2` (v1 is hub, v2 is spoke)

### Learning from Examples

The **deploy-image plugin** scaffolds a complete controller following good practices. Use it as a reference implementation:

```bash
kubebuilder create api --group example --version v1alpha1 --kind MyApp \
  --image=<your-image> --plugins=deploy-image.go.kubebuilder.io/v1-alpha
```

Generated code includes: status conditions (`metav1.Condition`), finalizers, owner references, events, idempotent reconciliation.

## Distribution Options

### Option 1: YAML Bundle (Kustomize)

```bash
# Generate dist/install.yaml from Kustomize manifests
make build-installer IMG=<registry>/<project>:tag
```

**Key points:**
- The `dist/install.yaml` is generated from Kustomize manifests (CRDs, RBAC, Deployment)
- Commit this file to your repository for easy distribution
- Users only need `kubectl` to install (no additional tools required)

**Example:** Users install with a single command:
```bash
kubectl apply -f https://raw.githubusercontent.com/<org>/<repo>/<tag>/dist/install.yaml
```

### Option 2: Helm Chart

```bash
kubebuilder edit --plugins=helm/v2-alpha                      # Generates dist/chart/ (default)
kubebuilder edit --plugins=helm/v2-alpha --output-dir=charts  # Generates charts/chart/
```

**For development:**
```bash
make helm-deploy IMG=<registry>/<project>:<tag>          # Deploy manager via Helm
make helm-deploy IMG=$IMG HELM_EXTRA_ARGS="--set ..."    # Deploy with custom values
make helm-status                                         # Show release status
make helm-uninstall                                      # Remove release
make helm-history                                        # View release history
make helm-rollback                                       # Rollback to previous version
```

**For end users/production:**
```bash
helm install my-release ./<output-dir>/chart/ --namespace <ns> --create-namespace
```

**Important:** If you add webhooks or modify manifests after initial chart generation:
1. Backup any customizations in `<output-dir>/chart/values.yaml` and `<output-dir>/chart/manager/manager.yaml`
2. Re-run: `kubebuilder edit --plugins=helm/v2-alpha --force` (use same `--output-dir` if customized)
3. Manually restore your custom values from the backup

### Publish Container Image

```bash
export IMG=<registry>/<project>:<version>
make docker-build docker-push IMG=$IMG
```

## References

### Essential Reading
- **Kubebuilder Book**: https://book.kubebuilder.io (comprehensive guide)
- **controller-runtime FAQ**: https://github.com/kubernetes-sigs/controller-runtime/blob/main/FAQ.md (common patterns and questions)
- **Good Practices**: https://book.kubebuilder.io/reference/good-practices.html (why reconciliation is idempotent, status conditions, etc.)
- **Logging Conventions**: https://github.com/kubernetes/community/blob/master/contributors/devel/sig-instrumentation/logging.md#message-style-guidelines (message style, verbosity levels)

### API Design & Implementation
- **API Conventions**: https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md
- **Operator Pattern**: https://kubernetes.io/docs/concepts/extend-kubernetes/operator/
- **Markers Reference**: https://book.kubebuilder.io/reference/markers.html

### Tools & Libraries
- **controller-runtime**: https://github.com/kubernetes-sigs/controller-runtime
- **controller-tools**: https://github.com/kubernetes-sigs/controller-tools
- **Kubebuilder Repo**: https://github.com/kubernetes-sigs/kubebuilder
