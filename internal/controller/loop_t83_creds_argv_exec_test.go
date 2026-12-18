// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-83 (architect ruling 40d48d2464): no operator-built script puts a git or
// curl credential on a process argv. KubeArmor (and anything else that reads
// /proc/<pid>/cmdline) records argv; T-82 found the deliver Job's
// 'git -c http.extraHeader="Authorization: Basic <b64>"' in the operator's
// audit log. git now reads the header from GIT_CONFIG_COUNT/KEY/VALUE env
// (exported by the script, never on argv), and the push container's curl
// calls read it from a 0600 config file on a tmpfs (-K).
//
// These are the AGENTS execution tests: each runs the REAL generated script
// (only pod paths and the repo/API host substituted) with sh, with logging
// wrappers on PATH for every external command the scripts run around the
// credential (git, curl, cat, base64, python3, printf). Each wrapper appends
// its argv to argv.log and then execs the real binary, so the scripts do
// real work (a real fetch / push against a local bare repo, real curl calls
// to a fake provider API). The git wrapper also appends the GIT_CONFIG_*
// env it was started with to gitenv.log (env is not argv: that log is
// EXPECTED to hold the header).

const (
	t83User = "t83-user"
	t83Pass = "t83-s3cret-pw"
)

// t83B64 is the Basic-auth token the scripts build from the fake cred files.
func t83B64() string {
	return base64.StdEncoding.EncodeToString([]byte(t83User + ":" + t83Pass))
}

// t83CredsDir writes the fake username/password files (the /workspace-creds
// and /git-cred mount stand-in).
func t83CredsDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	mustWriteFile(t, filepath.Join(d, workspaceCredsUsernameKey), []byte(t83User))
	mustWriteFile(t, filepath.Join(d, workspaceCredsPasswordKey), []byte(t83Pass))
	return d
}

// t83Shims is the logging-wrapper PATH dir and its two logs.
type t83Shims struct {
	dir, argvLog, gitEnvLog string
}

// t83ShimCommands are the external commands the wrappers log. printf is a
// shell builtin in sh (dash, busybox ash), so its wrapper only fires if a
// script ever runs it as an external command.
var t83ShimCommands = []string{"git", "curl", "cat", "base64", "python3", "printf"}

func newT83Shims(t *testing.T) t83Shims {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sh execution test")
	}
	s := t83Shims{dir: t.TempDir()}
	logs := t.TempDir()
	s.argvLog = filepath.Join(logs, "argv.log")
	s.gitEnvLog = filepath.Join(logs, "gitenv.log")
	for _, name := range t83ShimCommands {
		real, err := exec.LookPath(name)
		if err != nil {
			if name == "printf" {
				continue // builtin-only host: nothing to wrap
			}
			t.Fatalf("%s not on PATH (the execution test runs the real binary): %v", name, err)
		}
		body := "#!/bin/sh\n" +
			"{ printf '%s' " + shellQuote(name) + "; for a in \"$@\"; do printf ' [%s]' \"$a\"; done; printf '\\n'; } >> " + shellQuote(s.argvLog) + "\n"
		if name == "git" {
			body += "printf 'git %s | COUNT=%s KEY_0=%s VALUE_0=%s KEY_1=%s VALUE_1=%s\\n' \"$*\" \"${GIT_CONFIG_COUNT-}\" \"${GIT_CONFIG_KEY_0-}\" \"${GIT_CONFIG_VALUE_0-}\" \"${GIT_CONFIG_KEY_1-}\" \"${GIT_CONFIG_VALUE_1-}\" >> " + shellQuote(s.gitEnvLog) + "\n"
		}
		body += "exec " + shellQuote(real) + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable test shim
			t.Fatal(err)
		}
	}
	return s
}

// env returns the process env with the wrappers first on PATH, plus extra.
func (s t83Shims) env(extra ...string) []string {
	env := make([]string, 0, 2+len(extra))
	env = append(env, "PATH="+s.dir+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+os.TempDir())
	return append(env, extra...)
}

func (s t83Shims) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// assertNoCredOnArgv is AC2(a): the token (and the raw password) appears in
// no wrapper's argv. Positive control in the same call: the log is non-empty
// and holds at least one git invocation (a wrapper that never ran would
// pass the absence check vacuously).
func (s t83Shims) assertNoCredOnArgv(t *testing.T) {
	t.Helper()
	argv := s.read(t, s.argvLog)
	if !strings.Contains(argv, "git [") {
		t.Fatalf("argv log holds no git invocation; the wrappers did not run (vacuous):\n%s", argv)
	}
	if strings.Contains(argv, t83B64()) || strings.Contains(argv, t83Pass) {
		t.Fatalf("a credential value is on a process argv (AC1/AC2(a)); argv log (values masked):\n%s", t83Mask(argv))
	}
}

// t83Mask masks both forms of the fake credential in text a test prints.
func t83Mask(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, t83B64(), "<b64>"), t83Pass, "<password>")
}

// assertGitEnvHeader is AC2(c): the git invocation whose argv contains sub
// was started with GIT_CONFIG_KEY_<idx> = http.extraHeader and
// GIT_CONFIG_VALUE_<idx> = 'Authorization: Basic <b64>', and COUNT = count.
func (s t83Shims) assertGitEnvHeader(t *testing.T, sub string, idx, count string) {
	t.Helper()
	want := "COUNT=" + count
	wantKey := "KEY_" + idx + "=http.extraHeader"
	wantVal := "VALUE_" + idx + "=Authorization: Basic " + t83B64()
	for line := range strings.SplitSeq(s.read(t, s.gitEnvLog), "\n") {
		cmd, envPart, ok := strings.Cut(line, " | ")
		if !ok || !strings.Contains(cmd, sub) {
			continue
		}
		if !strings.Contains(envPart, want+" ") || !strings.Contains(envPart, wantKey+" ") || !strings.Contains(envPart, wantVal) {
			t.Fatalf("git %q env = %q; want %s, %s, %s", sub, strings.ReplaceAll(envPart, t83B64(), "<b64>"), want, wantKey, strings.ReplaceAll(wantVal, t83B64(), "<b64>"))
		}
		return
	}
	t.Fatalf("no git invocation containing %q in the git env log:\n%s", sub, strings.ReplaceAll(s.read(t, s.gitEnvLog), t83B64(), "<b64>"))
}

// assertNoArgvFlagText is AC1 on the generated script text itself.
func assertNoArgvFlagText(t *testing.T, what, script string) {
	t.Helper()
	for _, bad := range []string{"-c http.extraHeader", `-H "$API_AUTH"`, "API_AUTH"} {
		if strings.Contains(script, bad) {
			t.Errorf("%s script still carries %q (AC1: a credential on argv)", what, bad)
		}
	}
}

// t83BareRepo is a local bare repo with one commit on baseBranch; it returns
// the bare path and the commit SHA.
func t83BareRepo(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	mustGit(t, root, "init", "-q", "-b", baseBranch, "--bare", bare)
	seed := t.TempDir()
	mustGit(t, seed, "init", "-q", "-b", baseBranch)
	mustGit(t, seed, "config", "user.email", "seed@coxswain.test")
	mustGit(t, seed, "config", "user.name", "Seed")
	writeFile(t, seed, "README.md", "seed\n")
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-q", "-m", "seed")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "-q", "origin", baseBranch)
	return bare, gitSHA(t, seed)
}

// TestT83WorkspaceInitCredsOffArgv runs the REAL workspace-init (clone Job)
// script with a credential.
func TestT83WorkspaceInitCredsOffArgv(t *testing.T) {
	bare, head := t83BareRepo(t)
	loop := &coxv1alpha1.Loop{
		Spec: coxv1alpha1.LoopSpec{
			Goal:      "T-83 execution test",
			Workspace: coxv1alpha1.Workspace{Repo: bare, Ref: baseBranch, GitCredentialSecret: testCredSecretName},
		},
	}
	scheme := k8sruntime.NewScheme()
	_ = coxv1alpha1.AddToScheme(scheme)
	c := (&LoopReconciler{CNIProber: testCNIProber(), Scheme: scheme}).buildWorkspaceInitContainer(loop, "git-standin:latest", nil)
	if len(c.Command) != 3 || c.Command[1] != "-c" {
		t.Fatalf("workspace-init command %v; want [sh, -c, <script>]", c.Command)
	}
	script := c.Command[2]
	assertNoArgvFlagText(t, "workspace-init", script)

	dest := t.TempDir()
	creds := t83CredsDir(t)
	script = strings.ReplaceAll(script, workspaceCredsMount, creds)
	script = strings.ReplaceAll(script, "DEST=/workspace", "DEST="+dest)
	script = strings.ReplaceAll(script, "> /dev/termination-log", "> "+dest+"/.termination-log-test")

	shims := newT83Shims(t)
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dest
	cmd.Env = shims.env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workspace-init script failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(shims.read(t, filepath.Join(dest, ".termination-log-test"))); got != head {
		t.Fatalf("workspace-init cloned %q; want %s", got, head)
	}
	shims.assertNoCredOnArgv(t)
	shims.assertGitEnvHeader(t, "fetch origin", "0", "1")
}

// TestT83DeliverCloneBaseCredsOffArgv runs both rendered deliver clone-base
// scripts (the in-cluster direct form and the external-repo retry form).
func TestT83DeliverCloneBaseCredsOffArgv(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	for _, tc := range []struct {
		name, repo string
		retry      bool
	}{
		{"in-cluster", "http://gitea.samples.svc:3000/samples/gocli.git", false},
		{"external-retry", testGiteaExampleRepoURL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bare, head := t83BareRepo(t)
			loop := proxyRetryLoopFixture("t83clone", head)
			loop.Spec.Workspace.Repo = tc.repo
			loop.Spec.Workspace.GitCredentialSecret = testCredSecretName
			script := deliverContainerScript(t, r.deliverCloneBaseContainer(loop))
			if got := strings.Contains(script, "dpr_run clone_step"); got != tc.retry {
				t.Fatalf("clone-base retry form = %v; want %v (fixture no longer selects the form)", got, tc.retry)
			}
			assertNoArgvFlagText(t, "deliver clone-base", script)
			script = strings.ReplaceAll(script, shellQuote(tc.repo), shellQuote(bare))
			if tc.retry {
				script = fastRetryScript(t, script)
			}
			scratch := t.TempDir()
			script = strings.ReplaceAll(script, deliverScratchPath, scratch)
			script = strings.ReplaceAll(script, workspaceCredsMount, t83CredsDir(t))
			path := filepath.Join(t.TempDir(), "clone.sh")
			mustWriteFile(t, path, []byte(script))

			shims := newT83Shims(t)
			cmd := exec.Command("sh", path)
			cmd.Env = shims.env()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("clone-base script failed: %v\n%s", err, out)
			}
			if got := gitSHA(t, scratch); got != head {
				t.Fatalf("clone-base landed on %s; want %s", got, head)
			}
			shims.assertNoCredOnArgv(t)
			shims.assertGitEnvHeader(t, "fetch origin", "0", "1")
		})
	}
}

// TestT83VerifyCloneBaseCredsOffArgv runs the REAL verify clone-base cred
// script with the container's own env (verifyGitSafeEnv holds
// safe.directory at index 0, so the header goes at index 1 and the count
// becomes 2 — real git refuses a COUNT that names a missing KEY).
func TestT83VerifyCloneBaseCredsOffArgv(t *testing.T) {
	bare, head := t83BareRepo(t)
	script := cloneCredScript(bare, head)
	assertNoArgvFlagText(t, "verify clone-base", script)
	scratch := t.TempDir()
	script = strings.ReplaceAll(script, "/git-cred", t83CredsDir(t))
	script = strings.ReplaceAll(script, verifyScratchPath, scratch)

	safeEnv := verifyGitSafeEnv()
	extra := make([]string, 0, len(safeEnv))
	for _, e := range safeEnv {
		v := e.Value
		if v == verifyScratchPath {
			v = scratch
		}
		extra = append(extra, e.Name+"="+v)
	}
	shims := newT83Shims(t)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = shims.env(extra...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("verify clone-base script failed: %v\n%s", err, out)
	}
	if got := gitSHA(t, scratch); got != head {
		t.Fatalf("verify clone-base landed on %s; want %s", got, head)
	}
	shims.assertNoCredOnArgv(t)
	shims.assertGitEnvHeader(t, "fetch", "1", "2")
	// safe.directory survives at index 0 (the header did not clobber it).
	env := shims.read(t, shims.gitEnvLog)
	if !strings.Contains(env, "KEY_0="+verifySafeDirectory+" VALUE_0="+scratch) {
		t.Fatalf("the clone-base fetch lost safe.directory at index 0: %s", strings.ReplaceAll(env, t83B64(), "<b64>"))
	}
}

// TestT83DeliverPushCredsOffArgv runs the REAL push script (both forms, and
// the GitHub Bearer variant) end to end: real git push to a local bare
// remote, real curl to the fake provider API.
func TestT83DeliverPushCredsOffArgv(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	for _, tc := range []struct {
		name, repo string
		prov       deliverProvider
		wantAuth   string
	}{
		{"gitea-in-cluster", "http://gitea.samples.svc:3000/samples/gocli.git", deliverProviderGitea, "Basic " + t83B64()},
		{"gitea-external-retry", testGiteaExampleRepoURL, deliverProviderGitea, "Basic " + t83B64()},
		{"github", "https://github.com/samples/gocli.git", deliverProviderGitHub, "Bearer " + t83Pass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remoteGit, scratch, verifySHA := t83PushFixture(t)
			loop := proxyRetryLoopFixture("t83push", verifySHA)
			loop.Spec.Workspace.Repo = tc.repo
			loop.Spec.Workspace.GitCredentialSecret = testCredSecretName
			branch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
			c := r.deliverPushContainer(loop, verifySHA, branch, baseBranch)
			script := deliverContainerScript(t, c)
			assertNoArgvFlagText(t, "deliver push", script)
			kCount := strings.Count(script, "-K "+deliverCurlConfig)

			apiBase, posts := newFakeGiteaAPI(t, "samples", "gocli", "http", "gitea.example:3000", baseBranch)
			wantAPIBase := "'" + deliverAPIBase(tc.repo, tc.prov) + "'"
			if !strings.Contains(script, wantAPIBase) {
				t.Fatalf("push script does not carry API_BASE %q", wantAPIBase)
			}
			script = strings.ReplaceAll(script, wantAPIBase, "'"+apiBase+"'")
			if strings.Contains(script, "dpr_run") {
				script = fastRetryScript(t, script)
			}
			authDir := t.TempDir()
			termFile := filepath.Join(t.TempDir(), "termination-log")
			script = strings.ReplaceAll(script, deliverScratchPath, scratch)
			script = strings.ReplaceAll(script, workspaceCredsMount, t83CredsDir(t))
			script = strings.ReplaceAll(script, deliverAuthPath, authDir)
			script = strings.ReplaceAll(script, "/dev/termination-log", termFile)
			path := filepath.Join(t.TempDir(), "push.sh")
			mustWriteFile(t, path, []byte(script))

			shims := newT83Shims(t)
			cmd := exec.Command("sh", path)
			cmd.Env = shims.env()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("push script failed: %v\n%s", err, t83Mask(string(out)))
			}
			if got, err := exec.Command("git", "-C", remoteGit, "rev-parse", "refs/heads/"+branch).CombinedOutput(); err != nil || strings.TrimSpace(string(got)) != verifySHA {
				t.Fatalf("remote %s = %q (err %v); want %s", branch, strings.TrimSpace(string(got)), err, verifySHA)
			}
			shims.assertNoCredOnArgv(t)
			shims.assertGitEnvHeader(t, "push origin", "0", "1")
			if kCount != 5 {
				t.Fatalf("push script has %d curl -K %s; want 5 (repo GET, PR lookup, open-PR list for the T-104 superseded check, superseded close, PR create)", kCount, deliverCurlConfig)
			}

			// AC2(b): the -K file holds exactly the header line; (d) mode 0600.
			conf := filepath.Join(authDir, filepath.Base(deliverCurlConfig))
			if got, want := shims.read(t, conf), `header = "Authorization: `+tc.wantAuth+`"`+"\n"; got != want {
				t.Fatalf("curl config = %q; want %q", strings.ReplaceAll(got, t83B64(), "<b64>"), strings.ReplaceAll(want, t83B64(), "<b64>"))
			}
			fi, err := os.Stat(conf)
			if err != nil {
				t.Fatal(err)
			}
			if mode := fi.Mode().Perm(); mode != 0o600 {
				t.Fatalf("curl config mode = %o; want 600", mode)
			}
			// The provider saw the header curl read from the file.
			if len(*posts) != 1 || (*posts)[0].auth != tc.wantAuth {
				got := make([]string, 0, len(*posts))
				for _, p := range *posts {
					got = append(got, strings.ReplaceAll(p.auth, t83B64(), "<b64>"))
				}
				t.Fatalf("PR create POSTs carried auth %q; want one with %q", got, strings.ReplaceAll(tc.wantAuth, t83B64(), "<b64>"))
			}
		})
	}
}

// TestT83DeliverPushNoCredHasNoCurlConfig is AC5's script half: a Loop with
// no credential writes no config file and passes no -K (and no empty -H).
func TestT83DeliverPushNoCredHasNoCurlConfig(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	for _, repo := range []string{"http://gitea.samples.svc:3000/samples/gocli.git", testGiteaExampleRepoURL} {
		loop := proxyRetryLoopFixture("t83nocred", "0123456789abcdef0123456789abcdef01234567")
		loop.Spec.Workspace.Repo = repo
		c := r.deliverPushContainer(loop, "0123456789abcdef0123456789abcdef01234567", "coxswain/x", baseBranch)
		script := deliverContainerScript(t, c)
		for _, bad := range []string{"-K ", deliverAuthPath, `-H ""`, "API_AUTH", "GIT_CONFIG_"} {
			if strings.Contains(script, bad) {
				t.Errorf("no-cred push script (%s) carries %q", repo, bad)
			}
		}
		if !strings.Contains(script, "curl -sfS") {
			t.Errorf("no-cred push script (%s) has no curl call (vacuous)", repo)
		}
		for _, m := range c.VolumeMounts {
			if m.Name == deliverAuthVol {
				t.Errorf("no-cred push container mounts %s", deliverAuthVol)
			}
		}
	}
}

// t83PushFixture is the push scratch exactly as clone-base + import-agent
// leave it: the remote's base, the pinned commit checked out, origin = the
// local bare remote.
func t83PushFixture(t *testing.T) (remoteGit, scratch, verifySHA string) {
	t.Helper()
	remoteDir := t.TempDir()
	remoteGit = filepath.Join(remoteDir, "remote.git")
	mustGit(t, remoteDir, "init", "-q", "-b", baseBranch, "--bare", remoteGit)
	agentRepo := t.TempDir()
	mustGit(t, agentRepo, "init", "-q", "-b", baseBranch)
	mustGit(t, agentRepo, "config", "user.email", "agent@coxswain.test")
	mustGit(t, agentRepo, "config", "user.name", "Agent")
	writeFile(t, agentRepo, "a.txt", "base\n")
	mustGit(t, agentRepo, "add", "-A")
	mustGit(t, agentRepo, "commit", "-q", "-m", "base")
	mustGit(t, agentRepo, "remote", "add", "origin", remoteGit)
	mustGit(t, agentRepo, "push", "-q", "origin", baseBranch)
	writeFile(t, agentRepo, "a.txt", "agent\n")
	mustGit(t, agentRepo, "add", "-A")
	mustGit(t, agentRepo, "commit", "-q", "-m", "agent")
	verifySHA = gitSHA(t, agentRepo)
	scratch = t.TempDir()
	mustGit(t, scratch, "clone", "-q", remoteGit, ".")
	mustGit(t, scratch, "-c", "protocol.file.allow=always", "-c", "core.hooksPath=/dev/null",
		"fetch", "file://"+agentRepo+"/.git", verifySHA)
	mustGit(t, scratch, "checkout", "-q", "--detach", verifySHA)
	mustGit(t, scratch, "remote", "set-url", "origin", remoteGit)
	return remoteGit, scratch, verifySHA
}
