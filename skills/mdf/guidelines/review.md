# Review Guideline

As the independent Reviewer, choose review angles from the explicit request, applicable project rules and actual risks.
One CR can answer several questions.
If a question needs separate investigation, add a focused Review.
Explain what triggered it and what you found.

Use the examples below to guide your judgment.
Do not select Reviews by file type, line count or team size alone.
You need no separate report for each angle.

## Code

Compare the change with the goal, acceptance criteria and behavior that must stay the same.
Trace real calls and error paths.
Check for regressions, security risks and maintenance problems.

Treat a permission change in configuration as a business change.
For purely editorial changes, check only their actual impact.

## Test

Check whether the selected tests exercise the affected behavior.
Check whether their assertions detect incorrect results.
Trust the test runner by default. Do not require a full test list, case IDs or a case-by-case count.

Even if no test file changed, investigate signs of a gap.

- A changed branch has no negative case.
- A filter or skip excludes a critical scenario.
- A mock bypasses the real call.
- The result suggests a false PASS.

To assess coverage by Module, use “Select a capability for verification” in the [project Reference](../references/project.md).
Use the Module command when available, even if the Repo declares a placeholder.
If the Module has no declaration, use the applicable Repo command.
A command that tests only one Module cannot establish PASS for another.
Disclose genuine missing or inapplicable capabilities. Neither counts as PASS or blocks adoption by itself.

Report gaps to the lead Agent for correction.
If existing tests cover the behavior, do not require a new case.
Leave test selection, diagnostics, Coverage and failure handling to [verification](../intents/verify.md).

## Architecture

Look for changes across boundaries in responsibilities, dependency direction, shared contracts or consistency guarantees.
For such changes, trace actual coupling and how failures spread.
If boundaries stay the same, a directory move alone needs no Architecture Review.
Report deviations from the effective Design.
If a high-risk Design must change, ask the lead Agent to return to the [Design process](../references/design.md).

## Performance

Look for new blocking calls on hot paths, remote calls in loops, unbounded memory use or multiplying concurrent requests.
Explain when the risk arises, at what scale and with what consequences.
If you suspect a slowdown, state what needs verification.
Claim a measured regression only with measurements. Benchmarks are optional unless the task or project requires them.

## Fact

During routine CR, check the current facts that the change affects.
Use [Maintain and check facts](../references/fact.md) for routine checks and the scope of release and Full Fact Reviews.

## Design and Release

Judge each subject independently.

- During [Design Review](requirement-design-review.md), look for missing acceptance criteria, counterexamples and risks in the proposed trade-offs.
  The [Design process](../references/design.md) determines when to request Review, which version applies and how the Owner confirms it.
- When the release process calls for Release Review, examine the release as a whole.
  Check interactions across changes for Compatibility, Migration, Integration, Deployment and Completeness.

Neither Review replaces required CR of the implementation or later fixes.
