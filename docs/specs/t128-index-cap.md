# The relay's emitted-lines index needs a limit (T-128 follow-up)

**Status:** ready to build. P1. It must merge before the next release and before
main is deployed to the homelab.
**Origin:** the reviewer's finding on T-128 (PR #718, merged as 879f056).
**Replaces:** ruling 2 and criterion 9 (retention) in
`docs/specs/t128-relay-resync-dedup.md`. The other rulings stay.

## Problem

T-128 added an index of every line the alert relay accepted, so that a re-read
never counts a line twice. The index grows for as long as the relay follows the
pod. My ruling allowed that because I assumed few alert lines. An agent can
break that assumption.

- The reviewer measured about 100 bytes per distinct line: 96 MiB for 1,000,000
  lines. The manager's memory limit is 128Mi (`config/manager/manager.yaml`).
- By the reviewer's reading, the egress proxy writes a line for each request and
  has no rate limit. A new host name each time makes each line distinct.
- One Loop could therefore get the operator killed, and the operator serves
  every Loop.

Nobody has reproduced this on a cluster. It comes from reading the code and from
the measurement above.

## Users

- **The platform operator.** One Loop must not stop the others.
- **The person reading a blocked count.** It may be too low, and then it says so.
  It is never too high.

## Decisions

1. **Empty the index only when a re-read can no longer need it.** That is when a
   line is accepted whose time is **strictly later than the latest accepted
   time** and also **later than the cut-off**. This spec calls such a line a
   *clearing line*.
   - **Not on an equal time.** An identical line at that time would let an older
     line be counted twice.
   - **The cut-off** is the operator's clock when a tail attach reads its first
     line, plus 5 seconds. A tail attach is one that starts with no accepted line,
     so it reads only the newest 2,000 lines (`firstAttachTailLines`). If the
     first one accepts nothing, the next one is a tail attach too. The latest one
     sets the cut-off.
   - **Why a cut-off.** A line from before the tail was never accepted, but a
     re-read can return it. If its time is not earlier than the anchor's, it ends
     the re-attach filter too early, and an older line after it is counted twice.
     Such a line was written before the cut-off, so it cannot be as late as a
     clearing line. builder-1 found this case and showed it with scripted streams.
   - **Known limit.** The cut-off compares the node's clock with the operator's.
     The 5 seconds cover a small difference. If the node's clock is further ahead,
     the case can still happen until the operator's clock catches up.
2. **Add a hard limit of 5,000 lines per followed container.** Decision 1 should
   keep the index far below it. The limit covers cases such as a clock that
   jumps.
3. **Reaching the limit is not a gap.** Nothing is lost while the stream stays
   attached. A gap is never cleared, and one KubeArmor stream covers every Loop
   on its node. An early gap would let one Loop spoil the count of the others.
4. **After the limit was reached, the next re-attach is careful.** It skips every
   line until the first clearing line. Lines after that one are new. The relay
   reports the gap that exists today (`AuditStreamGap`), so the count becomes a
   lower bound.
   - **When the gap is reported.** The relay reports it when it skips the first
     line. It does not wait for a later line, because the skipped line may be new
     and the re-read may end there. If nothing is skipped, today's rule applies.
   - **When this state ends.** It ends when a clearing line is accepted, on any
     attach. Decision 1 then empties the index, and the index is complete again. A
     re-attach after that is an ordinary one.

Decision 1 comes from reading `follow()`. If the builder finds a case where it
counts a line twice, that case wins: stop and send it to me.

## Acceptance criteria

1. **Bounded when time moves.** One attach delivers 1,000,000 distinct lines whose
   time moves forward, from before the cut-off to after it. Up to the cut-off the
   index never holds more than 5,000 lines. After it, the index never holds more
   than the lines accepted since the last clearing line, that line included.
2. **Bounded when time stands still.** One attach delivers 1,000,000 distinct
   lines with the same time. The index never holds more than 5,000 lines.
3. **All replay state is bounded.** `sinceAtMax`, `boundarySeen` and
   `attachSeenAtBoundary` also hold accepted lines. The same limit and the same
   test cover them. They do not keep whole raw lines, which can be 256 KiB each.
4. **Memory is measured.** The PR gives the heap used by one follower at the
   limit, with the command and its output. It is at most 2 MiB.
5. **The count is exact while attached.** In criteria 1 and 2, the count is
   1,000,000 and the stream is Healthy until it re-attaches.
6. **Never too high.** After the limit was reached, at least 3 re-attaches re-read
   the same lines. No line is emitted or counted twice. The Loop's stream state
   is `Gap`, with reason `AuditStreamGap`.
7. **Counting goes on.** In criterion 6, a new clearing line is counted once. So is
   an out-of-order line that follows it.
8. **The limit is visible.** The operator logs once per follower that the limit was
   reached, and names the pod. The log line is on at the default log level.
9. **T-128 still holds.** Its specs pass unchanged, including the one for
   identical lines within one attach. A new spec covers decision 1's equal-time
   case: anchor, older line, then a line identical to the anchor.
10. **The gates are proven.** Each of these mutations fails a named spec: (a) no
    limit; (b) the index is emptied on an equal time too; (c) after the limit, the
    re-attach accepts lines that are not in the index; (d) the "limit was reached"
    state does not end on a clearing line; (e) the gap waits for the first later
    line; (f) the index is emptied without the cut-off; (g) the careful re-attach
    ends without the cut-off; (h) the first tail attach sets the cut-off, not the
    latest one. The PR gives the diff, the command and the output.
11. **A real run stays below the limit.** One Loop on kind builds and tests Go code
    with KubeArmor on. The evidence gives the largest index size seen. The limit
    is not reached and no gap is reported.
12. **The docs match.** `docs/TROUBLESHOOTING.md` explains the log line and what a
    lower bound means. Comments that call the index lifetime-long are corrected.
13. **The state ends.** The limit is reached, then a clearing line is accepted, and
    then the stream re-attaches with the anchor in the re-read. No gap is reported,
    and the count is exact.
14. **The gap does not wait.** The limit is reached and the stream re-attaches. The
    re-read ends before any later line. The Loop's stream state is already `Gap`.
15. **A line from before the tail.** The tail starts just after line P. It holds an
    out-of-order line X and then line A, which has P's time. The stream re-attaches
    at least 3 times, and each re-read returns P, X, A. X and A are each emitted and
    counted once. There is one spec with P identical to A, and one with P different
    from A. In the second one P is counted once, as a new line.
16. **The latest tail attach counts.** The first attach accepts no line. The second
    one is a tail attach and meets the case in criterion 15, with times later than
    the first attach's cut-off. The result is the same.
17. **The careful re-attach uses the cut-off too.** The limit is reached before the
    cut-off. The re-read returns a line from before the tail that is later than the
    latest accepted time but not later than the cut-off, and then accepted lines.
    None of the accepted lines is counted twice, and the state is `Gap`.

## Out of scope

- A rate limit in the egress proxy.
- The limit on the learn summary (`learnSummaryMax`, 20,000 records per Loop). It
  is bounded, but I have not checked its size against 128Mi.
- The manager's memory limit.
