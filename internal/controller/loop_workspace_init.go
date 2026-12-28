/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func (r *LoopReconciler) buildWorkspaceInitContainer(loop *coxv1alpha1.Loop, gitImage string, mounts []corev1.VolumeMount) corev1.Container {
	repo := loop.Spec.Workspace.Repo
	ref := loop.Spec.Workspace.Ref
	if ref == "" {
		ref = "HEAD"
	}
	// The credential is detected from the SPEC, not from the mount count
	// (the len(mounts) == 2 check was fragile: any second mount would
	// silently switch the credential on). When a gitCredentialSecret is
	// declared, the fetch gets a Basic-auth header built by the script from
	// the mounted files (authLine, below), exported right before the fetch as
	// git's GIT_CONFIG_* env (gitBasicAuthEnv, T-83) — never a -c flag, which
	// would put the token on the process argv. Nothing is written and nothing
	// is persisted (the credential helpers were not usable: 'store' writes a
	// lock and erases the entry on success, a read-only mount refuses that;
	// an inline '!sh -c' helper is not parsed by busybox ash).
	authLine := ""
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		authLine = "AUTH=$(printf '%s:%s' \"$(cat " + workspaceCredsMount + "/" + workspaceCredsUsernameKey + ")\" \"$(cat " + workspaceCredsMount + "/" + workspaceCredsPasswordKey + ")\" | base64 -w 0)\n" +
			gitBasicAuthEnv + "\n"
	}
	// GIT_TERMINAL_PROMPT=0: never prompt (the clone container has no TTY; a
	// missing credential must fail the clone, not hang).
	// safe.directory=/workspace: the emptyDir volume is owned by root (or an
	// arbitrary uid) while the clone container runs as 65532; without this git
	// refuses the repo with 'detected dubious ownership' (no config-file write
	// needed — the per-command -c is honoured on every invocation).
	safeDir := "-c safe.directory=/workspace"
	// S4 review P1 (R18): this script runs the first clone (baseCommit empty)
	// on a FRESH per-Loop PVC. Once the clone is done the operator never
	// rebuilds a pod with the clone container + credential volume — but a NEW
	// clone pod on the same PVC can still run (a Job retry, or a re-run after
	// the operator deletes the clone Job) — and in the evidence-loss race a
	// prior successful clone may already sit on the PVC. Two sub-cases:
	//   - I77 (R24 option (a)): a COMPLETED clone leaves the success marker
	//     .coxswain/base-commit holding a 40-hex SHA that exists in the
	//     repo (and possibly the agent's own commits and uncommitted work
	//     built on it). The script SKIPS the wipe and the clone (no agent
	//     work is deleted), writes the marker SHA to the termination log, and
	//     exits 0.
	//   - I73: an INTERRUPTED first run leaves checked-out files but NO
	//     success marker (the marker is written only after checkout), so
	//     the script must still wipe ALL contents — a partial wipe leaves
	//     files behind, so a restart's checkout fails with 'untracked
	//     working tree files would be overwritten by checkout' and the Loop
	//     wedges (seen on the live I54 run).
	// The clone fails loud (set -eu) so the operator's read-back rejects a
	// non-SHA termination message.
	script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
DEST=/workspace
REPO=` + shellQuote(repo) + `
REF=` + shellQuote(ref) + `
# I77: a COMPLETED clone (a prior successful run of this script) left the
# success marker .coxswain/base-commit. It is written only AFTER checkout
# (below), so a marker that is 40 lowercase hex means the workspace holds a
# completed clone — and possibly the agent's own commits and uncommitted work
# built on it. A NEW clone pod on the same PVC (a Job retry, or a re-run after
# the operator deleted the clone Job) must NOT wipe or re-clone:
# skip, write the marker SHA to the termination log (the operator's read-back
# is still a SHA-shaped value) and exit 0. Without this guard the wipe below
# deletes the agent's work (I77).
# The marker is validated by SHAPE ONLY (case on 0-9a-f), with NO git
# invocation: this clone container has the git credential mounted while
# /workspace/.git is agent-controlled, and running git against it could let
# agent-planted hooks or git config execute while the credential is present
# (S4 P1 / ADR-0006). A truncated or corrupted marker is not 40 lowercase
# hex, so the shape check falls through to the wipe; whether the SHA names a
# commit in the repo is the operator's read-back job, not the script's.
# Residual trust (documented only, R24 review): if this runs while
# status.baseCommit is still empty (a restart racing the operator's first
# read-back), the SHA recorded to the termination log is an agent-writable
# value. In practice the operator records the first init's SHA within a
# reconcile, so the race window is a single restart.
if [ -f "${DEST}/.coxswain/base-commit" ]; then
  MARKER=$(head -n1 "${DEST}/.coxswain/base-commit")
  case "${MARKER}" in
  *[!0-9a-f]* | '') ;;
  *) if [ "${#MARKER}" -eq 40 ]; then
    echo "${MARKER}" > /dev/termination-log
    echo "workspace already initialised at ${MARKER}"
    exit 0
  fi ;;
  esac
fi
# No shape-valid success marker: either a first run or an interrupted first
# run (I73: checked-out files, no .coxswain/base-commit, or a marker that is
# not 40 lowercase hex — a truncated or corrupted write). The volume is a
# MOUNT POINT (cannot be rm -rf'd). Wipe ALL contents of the mount (including
# dotfiles such as .git and .coxswain) so the clone starts clean — but never
# the mount point itself. mindepth 1 keeps the mount point itself.
if [ -d "${DEST}" ]; then find "${DEST}" -mindepth 1 -maxdepth 1 -exec rm -rf {} + 2>/dev/null || true; fi
mkdir -p "${DEST}"

git ` + safeDir + ` init "${DEST}"
git -C "${DEST}" ` + safeDir + ` remote add origin "${REPO}"
` + authLine + `  git ` + safeDir + ` -C "${DEST}" -c user.name=coxswain -c user.email=coxswain@localhost fetch origin "${REF}"
git -C "${DEST}" ` + safeDir + ` checkout --detach FETCH_HEAD
mkdir -p "${DEST}/.coxswain"
SHA=$(git -C "${DEST}" ` + safeDir + ` rev-parse HEAD)
# Write the resolved SHA to the base-commit file AND to the termination log.
# The termination log is the operator's PRIMARY read-back: the operator reads
# pod.status.containerStatuses[name=clone].state.terminated.message
# via its APIReader path (no exec/kubelet/new RBAC needed — D38 pattern).
# The .coxswain/base-commit file is kept as a debugging aid (the same value).
# A clone failure exits non-zero (set -eu) and the termination message is the
# last output line (e.g. a git error), which the operator rejects (not a SHA).
git -C "${DEST}" ` + safeDir + ` rev-parse HEAD > "${DEST}/.coxswain/base-commit"
git -C "${DEST}" ` + safeDir + ` rev-parse HEAD > /dev/termination-log
echo "workspace initialised at $(cat "${DEST}/.coxswain/base-commit")"
`
	nonRootUID := int64(65532)
	nonRootGID := int64(65532)
	falseP := false
	trueP := true
	readOnlyRootfs := true
	return corev1.Container{
		Name:      workspaceInitContainerName,
		Image:     gitImage,
		Command:   []string{verifySh, "-c", script},
		Resources: verifyTrustedResources(),
		// No HOME env: the per-command -c flags need no HOME, and the init
		// container has no writable home mount (readOnlyRootfs, /workspace is
		// the workspace). (A HOME=/workspace + git config --global would
		// persist a credential into the agent's workspace — see the P1 leak
		// note above.)
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &falseP,
			RunAsNonRoot:             &trueP,
			RunAsUser:                &nonRootUID,
			RunAsGroup:               &nonRootGID,
			ReadOnlyRootFilesystem:   &readOnlyRootfs,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}
