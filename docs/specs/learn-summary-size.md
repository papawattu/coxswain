# The learn summary needs a size limit, and long hosts must not reach it

**Status:** ready to build. P1. It must merge before the next release.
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
   longer. The proxy refuses it before the allowlist check, with
   `reason=host-too-long`.
2. **The proxy never logs more than 300 bytes of one agent-supplied value.** It cuts
   a longer one and ends it with `...[cut]`. This covers the target and any
   agent-supplied text in the detail, such as an SNI name, in every audit record.
3. **The relay does not trust the source.** KubeArmor records and records from an
   older proxy can also be long. The limits in decisions 4 to 6 apply to every
   record.
4. **The summary has a limit in bytes.** It is 8 MiB for one Loop and 32 MiB for all
   Loops together. The limit of 20,000 records stays. A new record that would pass
   any limit is dropped and counted in `dropped`, as today. A record that is
   already in the summary still gets its count and time updated.
5. **Only learn mode keeps a summary.** The operator keeps records for a Loop that is
   in learn mode, or whose mode is not known yet. The mode is not known while the
   `PolicyEnforced` condition is absent or `Unknown`. `isLearnMode` returns false in
   that case, so it is not enough on its own. When the operator learns that a Loop is
   not in learn mode, it frees the records and stops collecting. If the Loop moves to
   learn mode later, collecting starts then.
6. **A condition message shows at most 512 bytes of a target.** It cuts between
   characters and ends with `...[cut]`. The operator's audit line keeps the target it
   received.

The byte limits are my choice, not a measurement. If criterion 5 cannot be met with
them, send me the numbers and I will change them.

## Acceptance criteria

1. **Long hosts are refused.** CONNECT and plain HTTP requests with a 254-byte host
   get a refusal and one audit record with `reason=host-too-long`. This also holds
   when an allowlist wildcard matches the host. A 253-byte host is handled as today.
2. **Proxy records are short.** Requests with a 200,000-byte host, through each path
   that writes an audit record with text from the agent, never log more than 300 bytes
   of that text. The relay's `ClassifyLine` accepts each line.
3. **One Loop is limited.** 20,000 distinct records with 4 KiB targets go to one Loop.
   Its summary stays at or below 8 MiB. `dropped` equals the number refused.
4. **All Loops are limited.** Ten Loops each receive records up to their own limit. The
   total stays at or below 32 MiB. When one Loop is deleted, its share is free again
   for the others.
5. **The operator survives.** The PR gives the peak heap with the total limit reached
   while a learn-mode Loop reconciles, because the reconcile copies and merges the
   summary. It is at most 80 MiB. The PR gives the command and its output.
6. **Size means memory.** The byte count includes the key and every text field of the
   record. The PR compares the count with the measured heap for 40-byte and 4 KiB
   targets.
7. **Ordinary learning is unchanged.** 20,000 records with 40-byte targets are handled
   as today, or the PR gives the number dropped and asks me. The existing learn
   summary specs pass unchanged.
8. **No learn record is lost at the start.** Records that arrive before the mode is
   known are in the `<loop>-learn-summary` ConfigMap once the Loop is in learn mode.
9. **Other modes keep nothing.** A Loop that is not in learn mode holds no records after
   its first reconcile with a known mode, also when more records arrive. An envtest
   spec changes a Loop to learn mode and shows that collecting starts.
10. **A drop is visible.** The operator logs once per Loop that a limit was reached. It
    names the Loop and the limit. The log line is on at the default log level.
11. **A long target does not break the status.** An envtest spec sends a blocked record
    with a 200,000-byte target. The status update succeeds, and the message holds at
    most 512 bytes of the target. It covers the healthy and the lower-bound message.
    The PR says whether the update failed before the change, with the output.
12. **The gates are proven.** Each of these mutations fails a named spec: (a) no length
    check in the proxy; (b) no limit per Loop; (c) no total limit; (d) a deleted Loop
    does not give its share back; (e) no cut in the message; (f) Loops outside learn
    mode keep records. The PR gives the diff, the command and the output.
13. **It works on kind.** A Loop in learn mode sends at least 20,000 refused CONNECT
    requests with distinct 4 KiB hosts. The operator does not restart, and the Loop's
    status still updates. The evidence gives the operator's restart count and its
    memory use before and after.
14. **The docs match.** `docs/OPERATOR.md` gives the limits. `docs/TROUBLESHOOTING.md`
    explains the log line and `host-too-long`. The next release notes name the defect,
    and the v0.3.10 page gets the notice that the release rules ask for (D136).

## Out of scope

- A rate limit in the egress proxy.
- The operator's log volume. Short records still add up there.
- The manager's memory limit.
- The 900 KiB limit on the learn summary ConfigMap.
