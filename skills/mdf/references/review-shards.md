# Review shards

## Plan the work

As the top-level independent Reviewer, plan the split and any challenges together.
You remain responsible for the overall opinion.

- For a large change, you can assign parts of the scope as shards by business path or Module.
  Identify who will check calls across shards.
- For a disputed key assumption, you can ask independent Reviewers to seek counterexamples from different perspectives.
  Focus on the same question. Avoid duplicating the entire Review.
- Give each Reviewer the relevant scope, questions and evidence.
  As a shard Reviewer, apply the relevant sections of the Review Guideline. Do not delegate further.

## Use the host's capabilities

- If the host supports nested Subagents, the top-level Reviewer can dispatch independent shards through the host's native Subagents.
- If the host supports only peer Subagents, the lead Agent can dispatch independent peers under the Reviewer's plan.
  The lead Agent collects all results and forwards them unchanged to the top-level Reviewer.
  The lead Agent may split paths or Modules mechanically without an extra planning round.
  Leave all planning that requires judgment to the independent Reviewer.
- If parallel work is unavailable, the independent Reviewer can complete the work in sequence.
- If no independent Reviewer is available, follow the handoff in “Prepare the request” in the Review Intent.

For parallel work, limit active assignments according to host capacity and task dependencies.
As slots open, dispatch further work.
No separate scheduler, fixed shard count, fixed number of challenge rounds or multiple full reports are necessary.

## Check the results

As the top-level independent Reviewer, perform the following checks yourself.
The author cannot replace independent judgment by dispatching or summarizing work.

1. Compare the results with the assignments. Treat timeouts, failures, missing results and irrelevant answers as gaps.
2. Combine duplicate findings. Check interactions across shards, disagreements and omissions.
   For example, compare the units a producer returns with the units each caller expects.
3. Investigate gaps yourself or assign another independent Reviewer to check only the gaps.
   On a peer-only host, use the lead Agent to relay assignments and results.
4. Give the overall opinion. If gaps remain, identify the unchecked scope.
   Do not report a complete Review. Never treat a missing result as evidence that no problems exist.
