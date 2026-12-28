# The learn summary needs a size limit, and long hosts must not reach it

**Status:** accepted, not in a release yet. P1. Slice A (decisions 1, 2 and 6): T-141,
#731, `135fce4`. Slice B (the rest): T-136, #741, `3ee48b3`. Two things are left: one
missing spec (T-162), and the release notes and the v0.3.10 notice of criterion 14.
**Amended:** 2026-12-28, after the T-136 rehearsal. See "Amendment".
**Origin:** the reviewer's bug report of 2026-12-27.
**Related:** `docs/specs/t128-index-cap.md` limits a different store in the same
relay. Build this one after it, because both change `internal/alerts/relay.go`.

## Problem

The alert relay keeps a learn summary for each Loop. It holds up to 20,000
distinct records. The limit counts records, not bytes. The agent chooses the text
in a record, so the agent chooses the size.

What the reviewer measured on main (71c787b):

| Target length | Heap for one full summary |
|---|---|
| 40 bytes | 8.1 MiB |
| 253 bytes | 16.0 MiB |
| 4 KiB | 176.5 MiB |

The manager's memory limit is 128Mi (`config/manager/manager.yaml`).

- The egress proxy logs a refused host in full. The reviewer sent hosts of 4,096
  and 200,000 bytes through the real handler. Both were refused, and both were
  logged in full. The default-deny rule therefore does not help.
- About 20,000 refused requests from one Loop should be enough to get the operator
  killed. The operator serves every Loop.
- Several Loops with ordinary targets add up too. Each has its own 20,000.
- The relay fills a summary for every Loop. Only Loops in learn mode use it
  (`recordLearnSummary`).

Two points come from reading the code only:

- v0.3.10 has the same limit, the same logging and the same memory limit.
- The `PolicyBlocked` message includes the latest target in full. A condition
  message can have at most 32,768 characters. A longer target could make every
  status update of that Loop fail.

Nobody has reproduced an operator kill or a failed status update on a cluster.

## Users

- **The platform operator.** One Loop must not stop the others.
- **The person who runs `cox policy suggest`.** The summary may be incomplete, and
  then it says so.

## Decisions

1. **The egress proxy refuses a host longer than 253 bytes.** A DNS name cannot be
   longer. The reason is `reason=host-too-long`. The proxy makes two checks, both
   before the allowlist check:
   - Before it splits host and port, it refuses a target longer than 259 bytes. That is
     253 bytes, a colon and a 5-digit port. This also stops a very long port.
   - After the split, it refuses a host longer than 253 bytes. If the split fails, the
     whole text counts as the host.
2. **The proxy never logs more than 300 bytes of one agent-supplied value.** It cuts
   a longer one and ends it with `...[cut]`. This covers the target and any
   agent-supplied text in the detail, such as an SNI name, in every audit record.
3. **The relay does not trust the source.** KubeArmor records and records from an
   older proxy can also be long. The limits in decisions 4 to 6 apply to every
   record.
4. **The summary has a limit in bytes.** It is 8 MiB for one Loop and 24 MiB for all
   Loops together. The limit of 20,000 records stays. A new record that would pass
   any limit is dropped and counted in `dropped`, as today. A record that is
   already in the summary still gets its count and time updated.
5. **Only learn mode keeps a summary.** The resolved policy decides the mode
   (`effective.AuditOnly`), not the `PolicyEnforced` condition. That condition also
   changes when the engine has a problem. The mode is unknown only until the policy
   has been resolved once, and records are kept in that time. When the policy says
   that a Loop is not in learn mode, the operator frees the records and stops
   collecting. If the Loop moves to learn mode later, collecting starts then. Saving to
   the ConfigMap follows the same rule. There is one exception: a learn-mode Loop
   with no records but with drops gets a ConfigMap that says so. A Loop with no records
   and no drops still gets none. Records that are already saved stay.
6. **A condition message shows at most 512 bytes of a target.** It cuts between
   characters and ends with `...[cut]`. The operator's audit line keeps the target it
   received.
7. **A finished Loop gives its share back.** The operator waits 60 seconds after the
   Loop reaches a terminal phase, so that late lines can arrive. It then saves the
   records to the ConfigMap, frees them and stops collecting. If the save fails, it
   keeps the records and tries again on later reconciles; the Warning Event that
   exists today shows the failure. If another object owns the ConfigMap's name, the
   save can never work, so it frees the records. A Loop that is retried starts with an
   empty summary, which is merged into the ConfigMap as today.
8. **A refused long host never enters the summary.** The relay counts a
   `host-too-long` record as blocked but does not keep it. Otherwise
   `cox policy suggest` would offer the cut name as a network allow. `suggest -f` also
   skips these records in a file, and says how many it skipped. That text does not go to
   the output that holds the policy.

The limit for one Loop is my choice, not a measurement. The total comes from the
rehearsal, see "Amendment". If criterion 5 cannot be met, send me the numbers. Do not
lower a limit without asking.

## Amendment (2026-12-28)

The first text had a total of 32 MiB. builder-1 rehearsed criterion 5 on kind. The
limit for the peak is 110 MiB.

| Total | `GOMEMLIMIT` | Peak resident memory of the manager |
|---|---|---|
| 32 MiB | 70MiB | 119.8 MiB |
| 32 MiB | 58MiB | 116.8 MiB |
| 32 MiB, with a save that copies less | 60MiB | 110.2 MiB |
| 24 MiB, scratch commit `ece46da` | 60MiB | 104.1, 104.3 and 104.7 MiB |

So the total is now 24 MiB. That is room for three full summaries at the same time. These
runs are a rehearsal.

The proof is three runs on the final commit `d86f15a`, with 24 MiB and 60MiB. The peaks
were 104.5, 104.3 and 104.8 MiB, with no restart. Evidence: `.samples/t136/`.

## Acceptance criteria

1. **Long hosts are refused.** CONNECT and plain HTTP requests get a refusal and one
   audit record with `reason=host-too-long` in each of these cases: a 254-byte host
   with `:443`, a 254-byte host without a port, and a short host with a 300-byte port.
   This also holds when the allowlist names the 254-byte host. A 253-byte host with
   `:443` or `:65535` is handled as today.
2. **Proxy records are short.** Requests with a 200,000-byte host, through each path
   that writes an audit record with text from the agent, never log more than 300 bytes
   of that text. The relay's `ClassifyLine` accepts each line.
3. **One Loop is limited.** 20,000 distinct records with 4 KiB targets go to one Loop.
   Its summary stays at or below 8 MiB. `dropped` equals the number refused.
4. **All Loops are limited.** Ten Loops each receive records up to their own limit. The
   total stays at or below 24 MiB. When one Loop is deleted, its share is free again
   for the others.
5. **The operator survives a full summary.** On kind, four Loops in learn mode each send
   at least 20,000 CONNECT requests with distinct 253-byte hosts, which fills the total
   limit. The Loops reconcile while it is full, because a reconcile copies and merges the
   summary. The manager keeps its 128Mi limit and does not restart. Its peak resident
   memory, for the whole process, is at most 110 MiB. The evidence gives the command and
   its output. The proof is three runs on the final commit, each with a new manager pod
   and each at or below 110 MiB. `GOMEMLIMIT` is set in `install.yaml` and in the Helm
   chart, with a comment that says why. `docs/OPERATOR.md` says that whoever changes the
   memory limit must change it too.
6. **Size means memory.** The byte count includes the key and every text field of the
   record. The PR compares the count with the measured heap for 40-byte and 4 KiB
   targets.
7. **Ordinary learning is unchanged.** 20,000 records with 40-byte targets are handled
   as today, or the PR gives the number dropped and asks me. The existing learn
   summary specs keep their assertions. Only the setup of the envtest specs may change, so
   that the Loop references an auditOnly or an enforcing policy. The specs in
   `internal/alerts` pass unchanged. `TestIsLearnModeGatesOnPolicyEnforcedCondition` may
   go together with `isLearnMode`; mutation (g) then fails a named new spec.
8. **No learn record is lost at the start or in an engine problem.** Records that arrive
   before the policy is resolved are in the `<loop>-learn-summary` ConfigMap later. A
   learn-mode Loop whose condition goes `AuditOnly`, `EngineUnavailable`, `AuditOnly`
   keeps its records and collects throughout.
9. **Other modes keep nothing.** A Loop that is not in learn mode holds no records after
   its policy is resolved, also when more records arrive or the condition is `Unknown`.
   An envtest spec changes a Loop to learn mode and shows that collecting starts.
10. **A drop is visible.** The operator logs once per Loop that a limit was reached. It
    names the Loop and the limit. The log line is on at the default log level.
11. **A long target does not break the status.** An envtest spec sends a blocked record
    with a 200,000-byte target. The status update succeeds, and the message holds at
    most 512 bytes of the target. It covers the healthy and the lower-bound message.
    The PR says whether the update failed before the change, with the output.
12. **The gates are proven.** Each of these mutations fails a named spec: (a) no length
    check in the proxy; (b) no limit per Loop; (c) no total limit; (d) a deleted Loop
    does not give its share back; (e) no cut in the message; (f) Loops outside learn
    mode keep records; (g) the condition decides the mode; (h) a finished Loop keeps its
    share; (i) `host-too-long` records enter the summary. The PR gives the diff, the
    command and the output.
13. **Long hosts are harmless on kind.** A Loop in learn mode sends at least 20,000
    CONNECT requests with distinct 4 KiB hosts. All are refused. The operator does not
    restart, the Loop's status still updates, and none of these hosts is in the
    ConfigMap or in the output of `cox policy suggest`. This run does not test the size
    limits. Criteria 3 to 5 do.
14. **The docs match.** `docs/OPERATOR.md` gives the limits. `docs/TROUBLESHOOTING.md`
    explains the log line and `host-too-long`. The next release notes name the defect,
    and the v0.3.10 page gets the notice that the release rules ask for (D136). The
    notice goes up when the release with the fix is published.
15. **A finished Loop frees its share.** Three learn-mode Loops with full summaries
    finish. After their records are saved, a fourth Loop can use its full 8 MiB. Specs
    also cover a failed save, which keeps the records until a later save works, and a
    ConfigMap name that another object owns.
16. **A refused long host is not suggested.** A `host-too-long` record raises the blocked
    count and is not in the summary. The spec covers a long host and a short host with a
    300-byte port. Another spec covers `suggest -f`, and fails without the skip.
17. **A Loop that got no room says so.** One spec covers a learn-mode Loop whose records
    were all dropped: its ConfigMap has no records and a dropped count above zero, and
    `cox policy suggest` says that the summary is incomplete, not that nothing is needed.
    Another spec shows that records that were already saved stay.

## Out of scope

- A rate limit in the egress proxy.
- The operator's log volume. Short records still add up there.
- The manager's memory limit.
- The 900 KiB limit on the learn summary ConfigMap.
