# CNCF landscape entry (draft)

This is the draft of the Coxswain entry for the [CNCF landscape](https://landscape.cncf.io).
The owner submits it. Nothing has been sent to `cncf/landscape`.

The format was checked on 2026-12-27 against `cncf/landscape` commit
`d90a116a2263315b11e11f950784360db12c30fe`.

## Not ready to submit

| Open point | Why it matters | Who |
|---|---|---|
| The repo has 0 GitHub stars (2026-12-27). | The landscape asks an open source project for at least 300 stars, in its README ("New entries") and in its pull request checklist. The README says such projects are "generally included", so an exception is the maintainers' decision. | Owner: wait, or ask the maintainers first |
| There is no logo. | `logo` is a required field. The file must be an SVG that shows the name "Coxswain" in English, on a white or transparent background. This repo has no SVG file. | Owner |
| The QUICKSTART proof is not on `main`. | The entry cites it. See the TODO in the block. | Builder, after T-106 merges |
| D159, the time of the submission, is still open (`docs/PLAN-PHASE9-ADOPTION.md:356`). | The recommendation is to submit after the QUICKSTART proof is green. | Owner |

## The entry

File: `landscape.yml`. Category: `AI Agent`. Subcategory: `Workflow Orchestration`.
Position: after `Astron Agent` and before `Dify`, because the list is alphabetical.

```yaml
          - item:
            name: Coxswain
            description: Kubernetes operator that runs plan, implement and verify loops for coding agents in isolated sandboxes and opens a pull request with the result. Acceptance checks run in a separate, locked-down Job, and an optional judge model gives advice on each change. In two recorded test runs, the changes planted to cheat the tests ended as draft pull requests.
            homepage_url: https://github.com/papawattu/coxswain
            repo_url: https://github.com/papawattu/coxswain
            license: Apache-2.0
            logo: coxswain.svg
            extra:
              documentation_url: https://github.com/papawattu/coxswain/blob/main/docs/README.md
              other_links:
                - name: Test runs with planted changes
                  url: https://github.com/papawattu/coxswain/blob/main/docs/CANARY-CHANNEL.md#measured
                # TODO(T-106): add the two lines below when docs/QUICKSTART-PROOF.md is on main.
                # Until then the proof must not be cited. Remove this comment before submission.
                # - name: Quickstart proof
                #   url: https://github.com/papawattu/coxswain/blob/main/docs/QUICKSTART-PROOF.md
```

**Validation.** On 2026-12-27 the block was put into `landscape.yml` of the commit above.
The landscape's own validator (`ghcr.io/cncf/landscape2@sha256:6fc75ca945fb85ad5ff029ffbb32cbfd0bb0b152fee493de7d81dfcf7115181d`)
printed "The landscape data file provided is valid!". It rejected a copy without the
`logo` line: "missing field `logo`". The validator does not check that the logo file exists.

**Why this subcategory.** It already lists Hive Commons, a Kubernetes-native
orchestrator for AI coding agents. That is the closest entry to Coxswain.
`docs/PLAN-PHASE9-ADOPTION.md:275-276` suggested a scheduling category "or the closest fit".

## Where each field comes from

| Field | Value | Source |
|---|---|---|
| `name` | Coxswain | `README.md:1` |
| `description`, sentence 1 | operator, loops, sandboxes, pull request | `README.md:3`; `README.md:113` for the delivery |
| `description`, sentence 2 | locked-down Job, optional advisory judge | `README.md:111` and `README.md:112` |
| `description`, sentence 3 | two recorded runs, planted changes ended as drafts | `docs/CANARY-CHANNEL.md:388` (E0, one planted change) and `docs/CANARY-CHANNEL.md:410-411` (E1, two planted changes) |
| `homepage_url`, `repo_url` | the GitHub repo | `docs/PLAN-PHASE9-ADOPTION.md:277`; the images in the v0.3.10 `install.yaml` have the same owner and name (line 3266) |
| `license` | Apache-2.0 | `LICENSE:2-3`, `LICENSE:192`, `README.md:252` |
| `logo` | `coxswain.svg` | Does not exist yet |

`install.yaml` is rendered for each release and is not in git (`.gitignore:55`).
The line numbers are from the [v0.3.10 release file](https://github.com/papawattu/coxswain/releases/download/v0.3.10/install.yaml),
sha256 `89b45179bed114d891164dd0e86ff5fdebf98af07def0b5c16aab711b5806299`.
Its resource definitions use the API group `coxswain.wattu.com` (lines 17, 387 and 770).

**Limits of the measured claim.** The two runs had one model, on kind, and three
planted changes in total. The Judge is advisory: all three Loops still ended as
Succeeded. The canary note states the limits (`docs/CANARY-CHANNEL.md:390-394` and
`docs/CANARY-CHANNEL.md:416-421`).

**Maturity.** `README.md:5` says "Status: pre-alpha". The landscape has no field for
this, so a maintainer who opens the repo will see it there.

### Fields that are left out

- **CNCF status (`project`).** This field is only for projects that belong to the CNCF.
  Coxswain is not a CNCF project, so the entry must not have it.
- **Size.** The item format has no such field.
- **Crunchbase (`crunchbase`).** The field is optional, and no organization is recorded in
  this repo. The checklist asks the submitter to verify Crunchbase data, so the owner can
  add the URL if there is an organization.

## Steps for the owner

1. Close the open points in the table above.
2. Check again that there is no Coxswain entry. In a new clone, the first command must
   print nothing. The second is the control, and must print at least one line.

   ```sh
   grep -n -i 'coxswain' landscape.yml
   grep -n 'name: Hive Commons' landscape.yml
   ```

3. Fork `cncf/landscape` and create the branch `add-coxswain` from `master`.
4. Add the logo as `hosted_logos/coxswain.svg`.
5. Add the block to `landscape.yml`, at the position given above. Keep the indentation.
   Resolve the TODO comment first.
6. Commit the two files with `git commit -s` and push the branch to the fork. The
   landscape runs a DCO check, so each commit needs the sign-off line. That line makes
   the name and email address from your git settings public.
7. Open a pull request to `master` with the title `Add Coxswain to Workflow Orchestration`.
   Complete the checklist in the pull request template.
8. Wait for the checks "Validate landscape.yml file" and "DCO". A bot comment gives a
   preview link.
9. After the merge, record the URL of the entry in `docs/OPERATOR.md`
   (`docs/PLAN-PHASE9-ADOPTION.md:279`).
