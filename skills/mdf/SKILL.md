---
name: mdf
description: Use MDF to guide software work from project setup and requirements through delivery, review, verification, and release.
---

# MDF

If the Intent is unknown or a required file is `Not available`, tell the user what is unavailable.
Stop there. Do not invent a procedure.

1. Read the `general` Guideline from the Guidelines table.
2. Select the Intent for the user's request from the table below.
3. Read the selected Intent.
4. Follow links from the Intent through the files you load. Read only the applicable instructions and project rules.

Use English for the Skill, References, Guidelines, CLI fields, and code.
Use the project `language` for conversation and human-readable materials.
If the project does not specify a language, use `zh-CN`.

## Intents

| Name | Use when | File |
| --- | --- | --- |
| `init` | Set up MDF in a repository. | [init](intents/init.md) |
| `rfc` | Clarify a requirement for human confirmation. | [rfc](intents/rfc.md) |
| `review` | Review or recheck a change, or check facts independently. | [review](intents/review.md) |
| `verify` | Verify a change. | [verify](intents/verify.md) |
| `deliver` | Deliver a confirmed requirement, optionally with `--yolo`. | [deliver](intents/deliver.md) |
| `adhoc` | Handle work that the caller explicitly selects as adhoc. | [adhoc](intents/adhoc.md) |
| `fix` | Restore established behavior. | [fix](intents/fix.md) |
| `release` | Prepare a regular release. | Not available |
| `hotfix` | Deliver a fix on a maintenance branch. | Not available |
| `upgrade` | Adapt a project to a specified MDF version. | Not available |

## References

| Name | Use when | File |
| --- | --- | --- |
| `github-flow` | Work with Git and GitHub. | [github-flow](references/github-flow.md) |
| `git-scope` | Find the Git range of a change. | [git-scope](references/git-scope.md) |
| `pr-observe` | Observe a PR without changes. | [pr-observe](references/pr-observe.md) |
| `delivery` | Take an ordinary PR from authorization through Ready and follow-up. | [delivery](references/delivery.md) |
| `delivery-context` | Maintain PR records and prevent unintended Issue closure. | [delivery-context](references/delivery-context.md) |
| `pr-watch` | Follow a PR after Ready, handle feedback, merge and clean up. | [pr-watch](references/pr-watch.md) |
| `delivery-recovery` | Resume an existing delivery after a pause, handoff or Compaction. | [delivery-recovery](references/delivery-recovery.md) |
| `project` | Read or check project files and capabilities. | [project](references/project.md) |
| `recheck` | Recheck changes after an earlier Review. | [recheck](references/recheck.md) |
| `ig-review` | Review for IG or assess IG reports. | [ig-review](references/ig-review.md) |
| `fact` | Maintain facts or check them for a change, a release or the whole repository. | [fact](references/fact.md) |
| `review-shards` | Split a large review or test a disputed assumption. | [review-shards](references/review-shards.md) |
| `verification` | Capture and judge verification results. | [verification](references/verification.md) |
| `test-selection` | Select checks, reuse local results and judge CI. | [test-selection](references/test-selection.md) |
| `coverage` | Configure and judge Coverage thresholds. | [coverage](references/coverage.md) |
| `requirement` | Classify input and verify authorization. | [requirement](references/requirement.md) |
| `design` | Decide on and record a formal Design. | [design](references/design.md) |
| `decision-versions` | Find, replace, or recover a FINAL or formal Design. | [decision-versions](references/decision-versions.md) |

## Guidelines

| Name | Use when | File |
| --- | --- | --- |
| `general` | Start any MDF task. | [general](guidelines/general.md) |
| `review` | Choose review angles for a change. | [review](guidelines/review.md) |
| `requirement-design-review` | Review a requirement or Design independently. | [requirement-design-review](guidelines/requirement-design-review.md) |
