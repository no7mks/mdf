# General Guideline

MDF Guidelines give common requirements. Project rules add local facts and procedures.
If a project rule conflicts materially with a mandatory requirement, explain the impact.
Ask the Owner how to adapt the project. Do not overwrite the rule with a template.

## Human decisions

- For a regular new requirement, use an RFC. Obtain human confirmation of the FINAL.
- Before delivery, obtain separate implementation authorization.
- The caller can select `adhoc` directly. You can suggest `rfc` or `fix`. Never switch routes to bypass confirmation.
- For high-risk changes, obtain an independent Design Review. Ask the Owner to confirm the effective Design version.
- Refer major trade-offs and substantive disagreements to the Owner.

## Agent decisions

- Within your authorization, you may plan the work, investigate issues, and make fixes.
- For business changes, obtain an independent CR.
- Independent Reviewers provide evidence. The lead Agent decides and explains the reasons.
- Reuse valid results for unaffected work. Never reuse a PASS for unreviewed or untested work or where the result no longer applies.
- Never report an invalid result or a missing capability as PASS.

## Automation

- Run `deliver` within the existing authorization.
- When all requirements hold, `--yolo` also permits Ready, Watch, Fix, Pull, and cleanup.
- Respect human decisions, project merge policy, and actual permissions even with `--yolo`.
- By default, `merge_managed_externally` is `true`. IG, GitHub, or a person manages the merge.
- If the setting is `false`, MDF merges only when project conditions hold and MDF has permission.
- If blocked, report verified facts, the impact, and what you need to continue.
  Never write without permission. Never claim success without evidence.

## Exceptions

- Use a PR for ordinary mainline delivery and regular release merges back to mainline. Never rebase.
- Use a local merge to `support` only for maintenance work.
- For a Hotfix with `--quick`, obtain the Owner's authorization for that specific Hotfix.
  Never infer this permission from `--yolo`.

## Failures and risk

- Do not waive pre-existing failures. Report failures outside the scope and environment problems to the Owner.
- Investigate flaky tests. Try to fix them first.
- If you confirm test instability and cannot fix it yet, you may move the test from `quick` or `smoke` to `release`.
- Before removing a test from `release` or shipping with an unresolved failure, obtain Owner confirmation.
  The `--yolo` option cannot grant this permission.
- Even when the Owner accepts the risk, report FAIL as FAIL.
