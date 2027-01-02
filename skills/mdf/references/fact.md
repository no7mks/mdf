# Maintain and check facts

A fact describes current behavior, an interface, a constraint or how to operate or maintain the project.
A plan, draft or historical rationale alone cannot establish what is true today.

## Maintain facts

As the author, maintain facts as you make changes.
Trace the implementation, configuration, callers and tests to the instructions and descriptions that readers rely on.

- Correct inaccurate statements.
- Add necessary information that readers lack.
- Remove obsolete instructions.

If behavior violates a confirmed contract, report the implementation error first.
Do not rewrite the documentation to make the error a new requirement.
Author checks cannot replace independent CR.

## Check facts during CR

As the independent Reviewer, check affected facts in the same CR. No separate routine Fact gate applies.

1. From the change, trace its effects to documentation, including files that did not change.
2. Check each changed claim against actual behavior and the applicable contract.
3. For each discrepancy, identify the original claim, a counterexample, the affected readers and the necessary correction.
4. After a fix, recheck the corresponding facts.

If an internal refactor leaves a description accurate, keep it.
For a default timeout, trace the paths where callers can omit the argument.
If every entry point overrides a private default, do not infer a user-visible change from that default alone.
If external SDK callers can omit the argument, check the public default even when every internal caller supplies a value.

## Check release facts

As the Reviewer, use `previous-release` in the [Git Scope Reference](git-scope.md).
Ask the caller for the previous actual release Tag on this line and the release candidate.
Keep that baseline when work resumes. Never guess it from a version number, the newest Tag or this release's Tag.
Only for a confirmed first release, compare against the empty tree. Include the root Commit with `first-history`.
Otherwise, if the Tag is missing or unclear, stop. Ask the caller to resolve the baseline.

- Compare the net behavior change with the claims about this release.
  Check for discrepancies that accumulated across deliveries, including partial deliveries and conflict resolutions.
- Compare delivery records with `history` or, for a first release, `first-history`.
  Look for reversals that the net diff can hide.
  For example, after a Revert, check whether the guide still promises the removed feature.
- Examine the actual release candidate. A merge with newer mainline changes alone cannot establish its behavior.
  After each fix, [recheck the affected scope](recheck.md) through the final candidate.

For a Hotfix, omit Release Review only if the Owner authorizes `--quick` for this specific Hotfix.
The `--yolo` option alone cannot authorize this.
Keep Fact checks in independent CR. Include fixes that accumulated since the previous actual Tag but have yet to ship.
Use existing CR results and materials from Consolidate to identify gaps. Check only what remains.
This requires neither another CR of the entire line nor a separate gate.

The release process determines timing and the final Commit to publish.
Leave Release Coverage to verification and the release process.

## Check facts on demand

As the Reviewer, use `full` in the [Git Scope Reference](git-scope.md) for a Full Fact Review.
Use this scope when the user requests a comprehensive check or systemic inaccuracies warrant one.
Check all tracked content at the selected endpoint, including facts that have not changed recently.
If you examine only part of it, state the actual scope.

For a standalone Fact request, answer only the Fact question.
Do not claim complete business CR. The request grants no permission to edit, merge or release.

## Limits

As the author or Reviewer, follow the project's documentation structure.
Do not impose fixed directories or line limits on semantic Review.
An edit or a change in timestamp, path or fingerprint alone does not prove a statement obsolete.
Do not require evidence locks, timestamp updates or routine sign-offs.

For document references, `mdf-check` only checks that paths in `docs` exist.
Until it is available, use the project Reference's “Read-only checklist” for that check.
Project Lint can scan Markdown prose for broken links.
A successful structure check cannot establish factual accuracy.
