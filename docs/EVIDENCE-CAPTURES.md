# Evidence capture headers (`# sha:` / `# NOTE`)

Convention for every evidence capture saved as a file — operator/pod logs,
`kubectl` output, relay streams, job logs, rendered manifests. A capture is
provenance-bearing only if a reader can see, from the file itself, which
tree it belongs to and how to read it.

## The header (first line, always)

Every capture file opens with exactly one header line before the raw output:

- **The capture belongs to one tree (one build, one run):**

  ```
  # sha: <full 40-hex commit sha the running/deployed artifact was built from>
  ```

  The sha is the artifact's build sha — for a cluster run, the sha in the
  image's `org.opencontainers.image.revision` label (or the `git rev-parse
  HEAD` of the worktree the image was built from), **not** the sha of the
  checkout the file was written from.

- **No single sha applies** (the capture spans two builds, the build is
  unknown, or it is an ad-hoc non-cluster capture):

  ```
  # NOTE: <one line saying why no sha and what the file is>
  ```

  This is the shape #344 note 3b used. A capture with no sha line must carry
  a `# NOTE` header — a bare raw file with no header at all is not a
  capture (this is the gap T-47's `24b` relay capture had).

Optional context lines (topic, what was captured, capture time) follow the
header as further `# `-prefixed lines, before the raw output. Everything
after the header block is raw, verbatim output — do not trim, reformat or
paraphrase lines (if you truncate, say so in a `#` line).

## File layout

- Location: `.samples/<topic>-<tag>/` in the working tree (never committed —
  the lint guard fails on tracked `.samples/` content; paths are cited in
  PRs and reports instead).
- Naming: `NN-<what>.<ext>` with a two-digit prefix so evidence reads in
  order (`01-deploy.md`, `03-forwarder-log.txt`, …).
- One run per file: a re-capture is a new file, never an append to a file
  from an earlier run.

## Claims

- An evidence claim names the file (path relative to the repo or the
  evidence dir) and, where practical, the line or a grep pattern (R25 I84).
- Count-or-grep evidence carries a positive control (R28 I92): show the same
  pattern matching a line known to contain it, or a before/after pair where
  the "before" is non-zero.

## Origin

- R42 I168: captures open with a `# sha:` header.
- #344 note 3b: the `# NOTE` header for a capture that carries no sha.
- T-48 AC4: the convention written down so lab captures (kind runs, hermes
  runs, relay streams) all carry it; T-47's `24b` capture is the motivating
  counterexample (raw relay log with no header).
