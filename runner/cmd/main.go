// The Coxswain runner's agent entrypoint (S3b, GAP 1 -> S4 phase driver).
//
// S4 (TDD-PLAN A. "Runner as phase driver", A1–A4): the runner is a ONE-SHOT
// phase driver. It waits for the operator's desired phase
// (.coxswain/desired-phase, written by the phase-init container), does THAT
// phase's work (Planning -> PLAN.md A2; Implementing -> model+shell A3; A4
// keeps the model conversation across phases within an iteration), writes the
// claim (result.json + the termination log), and EXITS. The operator reads
// the claim from the agent container's termination message (ADR-0004,
// APIReader path), advances the phase machine one step, and recreates the
// sandbox pod (one container run per phase — the termination message is
// one-shot per container run). A blocked phase (a failed model loop) exits 1
// (the operator sees the claim and requeues); a phase the runner does not
// execute (Verifying, or a value this binary does not implement) writes no
// claim and idles until SIGTERM (F52 C2); a completed phase exits 0.
//
// Environment (all operator-set; a Loop cannot set COX_* names, I34):
//   - COX_GOAL: the goal / prompt (spec.goal).
//   - COX_ACCEPTANCE_CHECK_0, _1, …: the commands the verify Job will run
//     (spec.verify.acceptanceChecks), listed in the prompts. Read from 0 up to
//     the first missing number; none is valid (the prompts are unchanged).
//   - COX_MODEL_BASE_URL: the per-Loop model proxy Service URL
//     (http://<loop>-proxy.<ns>.svc:8080, the bare base). The runner appends
//     /v1/chat/completions to it (vLLM serves its API under /v1; the proxy is
//     a transparent reverse proxy and does not rewrite the path). The proxy
//     holds the key; the agent sends no key (ADR-0006).
//   - COX_WORKSPACE: the workspace directory (default /workspace).
//   - COX_MODEL: the model name passed to /v1/chat/completions (default
//     "local-model"). It must match a model the upstream model server serves
//     (vLLM validates it; e.g. 'qwen4-35b-a3b-pool' on the local 192.168.1.20:8000).
//   - COX_MODEL_TIMEOUT: optional per-request model timeout (F46), a Go
//     duration ("90s") or a bare number of seconds. Absent, invalid or <= 0
//     keeps the runner default (120s). Set by the operator from
//     spec.loop.modelTimeoutSeconds.
//   - COX_SHELL_TIMEOUT: optional time limit for one shell command (T-133), a
//     Go duration ("600s") or a bare number of seconds. Absent, invalid or
//     <= 0 keeps the runner default (300s). Set by the operator from
//     spec.loop.shellTimeoutSeconds.
//   - COX_MAX_STEPS: optional cap on model rounds per phase run (T-28), a
//     positive integer. Absent, invalid or <= 0 keeps the runner default
//     (25). Set by the operator from spec.loop.maxSteps. A run that reaches
//     the cap without a final answer exits blocked ("maxSteps reached
//     without a final answer"); the operator counts and caps that blocked
//     claim (the PhaseBlocked hold) rather than restarting forever.
//   - COX_PLAN_MAX_BYTES: optional byte cap for the PLAN.md a planning run
//     writes (T-29). A bare byte count; absent keeps the runner default
//     (16384 bytes). Set by the operator from spec.loop.planMaxBytes (the
//     CRD bounds it 1024-65536, the same range the runner enforces); a
//     non-numeric or out-of-range value (incl. 0) aborts the runner at
//     startup instead of silently falling back to the default. A cut
//     answer ends the file with a visible truncation marker.
//
// Flags:
//   - -max-steps: cap on model rounds (0 = the runner default, 25).
//   - -extra-body: a JSON object merged into every chat-completions request
//     body, for server tuning knobs that are not part of the standard OpenAI
//     schema. The local Qwen vLLM serves a thinking model; without
//     chat_template_kwargs.enable_thinking=false the runner's tool calls land
//     in the reasoning output and the model loop cannot make progress (S3
//     acceptance, 2026-10-02).
//   - -termination-log: the path the runner writes its ADR-0004 claim to
//     (empty = /dev/termination-log, the kubelet-capped file the operator
//     reads back from the container status). Set a writable path in a manual
//     pod where /dev/termination-log does not exist. T-44: the write is NOT
//     best-effort — a failed claim write blocks the run (exit 1; the reason
//     is in the log and the blocked result.json), and the restart re-emits
//     the result.json claim (the self-heal source).
//   - -engine-spec: the agent image's engine spec (agent adapters,
//     docs/PLAN-AGENT-ADAPTERS.md; default /etc/coxswain/engine.json). When the
//     file exists, the phase's agent work is done by that external CLI
//     (runner.CLIEngine) instead of the built-in model + shell loop; the
//     reference runner image has no such file. A file that exists but does not
//     parse is fatal: an adapter image must never fall back silently to the
//     built-in engine.
//   - -prove-enforcement: the lists of the AgentPolicy (exec, files) that
//     KubeArmor must be shown to enforce (ADR-0017). It is the first step:
//     before it, the runner reads nothing and starts nothing. Without a proof
//     inside -prove-enforcement-timeout (default 120s) the runner writes the
//     reason to the termination log and exits 75. An unknown list exits 2.
//     Without this flag there is no proof and no wait.
//   - -selftest: check the image (engine spec, the CLI on PATH, a writable
//     $HOME and /tmp), print one JSON line, and exit 0 or 1. Used by the agent
//     image tests (T2); it needs no COX_* environment and runs no model call.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/papawattu/coxswain/runner"
)

// parseModelTimeout reads COX_MODEL_TIMEOUT (F46).
func parseModelTimeout(v string) time.Duration { return parseTimeout("COX_MODEL_TIMEOUT", v) }

// parseShellTimeout reads COX_SHELL_TIMEOUT (T-133).
func parseShellTimeout(v string) time.Duration { return parseTimeout("COX_SHELL_TIMEOUT", v) }

// parseTimeout reads the value v of the variable name: a Go duration or a bare
// number of seconds. Zero (use the runner default) for absent, invalid or
// non-positive input; an invalid value is logged, not fatal.
func parseTimeout(name, v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		n, nerr := strconv.Atoi(v)
		if nerr != nil {
			log.Printf("runner: ignoring invalid %s %q: %v", name, v, err)
			return 0
		}
		d = time.Duration(n) * time.Second
	}
	if d <= 0 {
		return 0
	}
	return d
}

// parseCOXMaxSteps reads COX_MAX_STEPS (T-28): a positive number of model
// rounds. Zero (use the runner default) for absent, invalid or non-positive
// input; an invalid value is logged, not fatal.
func parseCOXMaxSteps(v string) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		log.Printf("runner: ignoring invalid COX_MAX_STEPS %q: %v", v, err)
		return 0
	}
	return n
}

// acceptanceChecksFromEnv reads COX_ACCEPTANCE_CHECK_0, _1, … up to the first
// missing number.
func acceptanceChecksFromEnv() []string {
	var checks []string
	for i := 0; ; i++ {
		check, ok := os.LookupEnv("COX_ACCEPTANCE_CHECK_" + strconv.Itoa(i))
		if !ok {
			return checks
		}
		checks = append(checks, check)
	}
}

// planMaxBytesMin/planMaxBytesMax bound the operator-set COX_PLAN_MAX_BYTES
// (T-29; the CRD bounds spec.loop.planMaxBytes to the same range). Below the
// floor the cap is smaller than any sensible plan; above the ceiling it
// exceeds four times the default. An out-of-range value is a configuration
// error, not a tuning knob: fail-fast, no silent clamp.
const (
	planMaxBytesMin = 1024
	planMaxBytesMax = 65536
)

// parseCOXPlanMaxBytes reads COX_PLAN_MAX_BYTES (T-29): the PLAN.md byte cap
// (a positive byte count). Contract: "" (absent) returns 0 — the runner
// default (planMaxBytes, 16 KiB) stands (the PhaseConfig.PlanMaxBytes
// zero-value contract, A2); a value in [1024, 65536] returns that value;
// anything else (non-numeric, out of range, including 0 and negatives) is an
// error the caller surfaces at startup — a misconfigured cap must not
// silently fall back to the default (the operator bounds the spec value to
// the same range at the CRD).
func parseCOXPlanMaxBytes(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("COX_PLAN_MAX_BYTES %q is not a number", v)
	}
	if n < planMaxBytesMin || n > planMaxBytesMax {
		return 0, fmt.Errorf("COX_PLAN_MAX_BYTES %q is out of range (%d..%d)", v, planMaxBytesMin, planMaxBytesMax)
	}
	return n, nil
}

// defaultProofLimit is about four times the longest delay that was measured
// (ADR-0017). The operator sets the flag.
const defaultProofLimit = 120 * time.Second

// parseProofLimit reads -prove-enforcement-timeout.
func parseProofLimit(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, errors.New("must be more than 0")
	}
	return d, nil
}

// proveEnforcement waits for the proof that KubeArmor enforces the lists. Without
// one, the runner must end with the returned exit code. A stop (the pod is being
// deleted) gives 0, as a stop before a phase does.
func proveEnforcement(lists []string, limit time.Duration, terminationLog string) (code int, proven bool) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	err := runner.ProveEnforcement(ctx, lists, limit, terminationLog)
	switch {
	case err == nil:
		return 0, true
	case errors.Is(err, context.Canceled):
		log.Print("runner: stopped before KubeArmor was shown to enforce the policy")
		return 0, false
	}
	log.Printf("runner: %v", err)
	return runner.ExitNoEnforcementProof, false
}

func main() {
	maxSteps := flag.Int("max-steps", 0, "cap on model rounds (0 = the runner default)")
	engineSpec := flag.String("engine-spec", runner.DefaultEngineSpecPath,
		"agent image engine spec; used when the file exists (agent adapters)")
	selftest := flag.Bool("selftest", false, "check the image and exit (agent image tests)")
	extraBody := flag.String("extra-body", "",
		"JSON object merged into every chat-completions request body (server tuning knobs)")
	terminationLog := flag.String("termination-log", "",
		"path to write the ADR-0004 claim (empty = /dev/termination-log; a failed write blocks the run — T-44)")
	var proofLists []string
	flag.Func("prove-enforcement",
		"lists of the policy (exec, files) that KubeArmor must be shown to enforce before anything starts",
		func(v string) (err error) {
			proofLists, err = runner.ParseProofLists(v)
			return err
		})
	proofLimit := defaultProofLimit
	flag.Func("prove-enforcement-timeout",
		"how long to wait for that proof (default "+defaultProofLimit.String()+")",
		func(v string) (err error) {
			proofLimit, err = parseProofLimit(v)
			return err
		})
	flag.Parse()

	// The first step (ADR-0017): nothing from the repository, the image or a
	// model is read before it.
	if len(proofLists) > 0 {
		if code, proven := proveEnforcement(proofLists, proofLimit, *terminationLog); !proven {
			os.Exit(code)
		}
	}

	engine, engineName, err := loadEngine(*engineSpec)
	if err != nil {
		log.Fatalf("runner: %v", err)
	}
	if *selftest {
		os.Exit(runSelftest(engine, engineName))
	}

	var extra map[string]any
	if *extraBody != "" {
		if err := json.Unmarshal([]byte(*extraBody), &extra); err != nil {
			log.Fatalf("--extra-body is not a JSON object: %v", err)
		}
	}
	goal := os.Getenv("COX_GOAL")
	if goal == "" {
		// The operator sets COX_GOAL for a runner agent; an empty goal means the
		// image was run without the operator's wiring (e.g. a manual pod). Fail
		// loudly rather than drive the model with no task.
		log.Fatal("COX_GOAL is empty; the runner requires the operator-set COX_GOAL (spec.goal)")
	}
	baseURL := os.Getenv("COX_MODEL_BASE_URL")
	if baseURL == "" {
		log.Fatal("COX_MODEL_BASE_URL is empty; the runner requires the operator-set model proxy URL")
	}
	workspace := os.Getenv("COX_WORKSPACE")
	if workspace == "" {
		workspace = "/workspace"
	}
	model := os.Getenv("COX_MODEL")
	if model == "" {
		model = "local-model"
	}
	modelTimeout := parseModelTimeout(os.Getenv("COX_MODEL_TIMEOUT"))
	shellTimeout := parseShellTimeout(os.Getenv("COX_SHELL_TIMEOUT"))
	// T-28: the operator's per-Loop step budget (spec.loop.maxSteps, carried
	// as COX_MAX_STEPS) raises the runner's compiled-in default (25) only
	// when the -max-steps flag is left at 0; an explicit flag still wins (it
	// is the manual-pod knob).
	if *maxSteps == 0 {
		*maxSteps = parseCOXMaxSteps(os.Getenv("COX_MAX_STEPS"))
	}
	planMaxBytes, err := parseCOXPlanMaxBytes(os.Getenv("COX_PLAN_MAX_BYTES"))
	if err != nil {
		// T-29: fail-fast — an out-of-range or malformed cap is a
		// configuration error; a silent fallback to the default would hide
		// it (the CRD rejects the same range at the spec level).
		log.Fatalf("runner: %v", err)
	}
	log.Printf("runner: goal=%q model=%s workspace=%s modelTimeout=%s shellTimeout=%s maxSteps=%d engine=%s",
		goal, model, workspace, modelTimeout, shellTimeout, *maxSteps, engineName)

	// The one-shot phase driver: wait for the desired phase, do the phase's
	// work, write the claim, and exit (0 = the phase completed the operator's
	// ask; 1 = the phase ended blocked — the operator sees the claim and
	// requeues). A SIGTERM (pod deletion) returns a zero Result (no phase
	// executed) before the claim write — a deleted pod must not look like a
	// blocked run.
	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, syscall.SIGTERM, os.Interrupt)
	stop := make(chan any)
	go func() {
		s, ok := <-stopCh
		if ok {
			stop <- s
		}
		close(stop)
	}()
	res := runner.PhaseRun(runner.PhaseConfig{
		Workspace: workspace,
		Goal:      goal,
		BaseURL:   baseURL,
		// Informational: the agent is told what verify will run.
		AcceptanceChecks: acceptanceChecksFromEnv(),
		// ADR-0006: the agent holds no model key; the proxy injects auth. The
		// runner sends no API key (the proxy does not require one from the
		// agent).
		APIKey:       "",
		Model:        model,
		MaxSteps:     *maxSteps,
		ExtraBody:    extra,
		ModelTimeout: modelTimeout,
		ShellTimeout: shellTimeout,
		// T-29: 0 (COX_PLAN_MAX_BYTES absent) keeps the runner's 16 KiB
		// default (Config.PlanMaxBytes zero-value contract, A2).
		PlanMaxBytes: planMaxBytes,
		Engine:       engine,
		// T-44: the -termination-log flag (empty keeps /dev/termination-log).
		TerminationLog: *terminationLog,
	}, stop)
	code := 0
	if res.Status == "blocked" {
		code = 1
	}
	fmt.Fprintf(os.Stderr, "runner: status=%s observedPhase=%s summary=%q\n", res.Status, res.ObservedPhase, res.Summary)
	if res.VerificationNotes != "" {
		log.Printf("runner: verification: %s", res.VerificationNotes)
	}
	os.Exit(code)
}

// loadEngine returns the CLI engine when the image carries an engine spec, or
// nil (the built-in model + shell loop) when it does not. A spec that exists
// but cannot be read or does not validate is an error: an adapter image must
// not silently become the reference runner.
func loadEngine(path string) (runner.Engine, string, error) {
	if path == "" {
		return nil, "builtin", nil
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, "builtin", nil
	}
	spec, err := runner.LoadEngineSpec(path)
	if err != nil {
		return nil, "", fmt.Errorf("engine spec %s: %w", path, err)
	}
	return runner.CLIEngine{Spec: spec}, spec.Name, nil
}

// runSelftest checks what an agent image needs at run time, prints one JSON
// line, and returns the exit code. It runs no model call and needs no COX_*
// environment.
func runSelftest(engine runner.Engine, name string) int {
	out := map[string]any{"engine": name, "uid": os.Getuid(), "ok": true}
	fail := func(k, v string) { out[k] = v; out["ok"] = false }
	if cli, ok := engine.(runner.CLIEngine); ok {
		if p, err := exec.LookPath(cli.Spec.Command[0]); err != nil {
			fail("command", err.Error())
		} else {
			out["command"] = p
		}
	}
	for _, dir := range []string{os.Getenv("HOME"), os.TempDir()} {
		if dir == "" {
			fail("home", "HOME is not set")
			continue
		}
		f, err := os.CreateTemp(dir, ".cox-selftest-*")
		if err != nil {
			fail("writable:"+dir, err.Error())
			continue
		}
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	if out["ok"] != true {
		return 1
	}
	return 0
}
