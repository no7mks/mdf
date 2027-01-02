# Resume a delivery

Use this procedure after a handoff, Compaction, a pause or an uncertain operation.
Resume the existing delivery. Do not create a second PR or repeat completed actions.

## Find the delivery

1. Start with the supplied PR, Branch or Issue. [Identify the work](github-flow.md#identify-the-work) across Targets.
   If a PR exists, match the [original PR](pr-observe.md#identify-the-candidate), source Repo and Branch, Target and ownership.
   If several candidates remain, ask the caller which one to resume.
2. For maintenance work without a PR, check the [handoff](#maintenance-handoff-without-a-pr) first.
   [Check other routes](delivery.md#check-for-other-routes) against the request and actual work.
   Stop at the unavailable `hotfix` or `release` route for maintenance work or a Release merge back.
3. For an ordinary PR, recover the original Intent from the request, PR body, Context and authorization source.
   If you see a risk of [unintended closure](delivery-context.md#prevent-unintended-issue-closure), act immediately.

### Maintenance handoff without a PR

Check accessible Issue discussions, communications or engineering release materials against Git, logs and actual Tags.
Identify what a successor cannot verify:

- Maintenance line, fix source, goal, acceptance criteria, authorization and plan.
- Full mode or `--quick`, including the Owner's authorization for this specific use. Never infer it from `--yolo`.
- Effective Design and confirmation evidence. With an Issue, check its Comments.
- Actual Review and verification coverage, decisions, grounds for reuse and open risks.
- Completed merge and release steps, synchronization, actual CI status, triggers still ahead and remaining work.

Report missing evidence. If no accessible handoff exists, ask the Owner where to record it.
Do not require a PR, Issue or separate ledger. Do not put internal records in business release notes.
A local merge alone proves neither publication nor CI success. Do not wait for nonexistent PR checks.
Leave maintenance actions to `hotfix`.

## Reconstruct progress

- Recover the scope, acceptance and dependencies from the [effective decisions](decision-versions.md#find-the-effective-decision), instructions and PR body.
  For regular delivery, verify the published, human-confirmed FINAL. For `fix`, confirm the established behavior.
  For `adhoc`, verify the caller's chosen scope.
- [Verify authority](requirement.md#verify-authority) at its source. A summary or Context claim alone grants nothing.
  [Check authorization](delivery.md#check-authorization) for remaining actions. With a new caller, verify who can continue under the grant.
  Reuse applicable authorization, including verifiable `--yolo` within scope. Finishing alone needs no new implementation grant.
- Compare the [original discussions and timeline](pr-observe.md#read-feedback-and-events), PR history, actual Git state, reports and decisions.
  If necessary, [recover the Delivery Context](delivery-context.md#recover-the-delivery-context).
  Identify completed work, promised repairs, the specific failure or risk still open, and who acts next.
- [Restore earlier Review](recheck.md#restore-the-earlier-review) and [assess local results](test-selection.md#reuse-local-results).
  A handoff alone does not invalidate applicable evidence or confirmed Design.
  Investigate gaps first. Repeat only missing or invalid required work. Pause actions that depend on unresolved facts.

## Continue from the actual state

Before writing locally, confirm control of the Worktree. Inspect uncommitted and unpublished work.
If someone else uses it or ownership is uncertain, do not take over.
When necessary, use [resume or catch-up](github-flow.md#identify-the-work) for the verified source.
Read [project instructions and configuration](project.md) in the selected Worktree before development or rework.
Observation and inclusion checks alone need no separate Worktree.

1. For a changed Head or Target, [check candidate changes](pr-watch.md#check-candidate-changes) first.
2. For an existing PR, [confirm inclusion](pr-watch.md#confirm-inclusion).
   Follow that outcome. Continue below only for an open PR with `H` unreachable.
   On interrupted cleanup, recheck inclusion and handle only remaining resources.
3. For an open Ready PR, continue [Watch](pr-watch.md).
   For a Draft, check [Ready and Squash history](delivery.md#3-squash-once).
   If history is unclear, investigate before any rewrite. Even `convert_to_draft` alone proves prior Ready.
   If ever Ready, append only. Resume [rework](pr-watch.md#deliver-a-fix) or, if no repairs remain, [check readiness](delivery.md#check-readiness) again.
4. For local work, a confirmed missing PR or a Draft that was never Ready, resume at the first incomplete action.
   Check [formal Design](delivery.md#settle-formal-design), [development and Draft creation](delivery.md#develop-and-open-the-draft)
   or [readiness](delivery.md#check-readiness) as applicable. Never repeat a completed Squash after a timeout.
