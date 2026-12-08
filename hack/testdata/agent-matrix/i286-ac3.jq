# AC3 (I286): every model-proxy audit line carries the full record.
# (I286 kind-run evidence assertion; used by PR #584 — see its body for the run.)
# Usage: grep '"source":"model-proxy"' <proxy.log> | jq -s --arg loop <LOOP> --arg ns <NS> -f hack/testdata/agent-matrix/i286-ac3.jq
# Expect: {"lines": N>0, "complete": true}
map(select(.source=="model-proxy")) as $lines
| { lines: ($lines|length),
    complete: ($lines|length>0 and ($lines|all(
      (.time|type=="string" and length>0)
      and .loop==$loop
      and (.namespace==$ns)
      and .source=="model-proxy"
      and .action=="usage"
      and (.model|type=="string" and length>0)
      and (.promptTokens|type=="number")
      and (.completionTokens|type=="number")
      and (.path|type=="string" and length>0)
      and (.status|type=="number")
      and (.usagePresent|type=="boolean")))) }
