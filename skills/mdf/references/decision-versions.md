# FINAL and formal Design versions

## Find the effective decision

Read all pages of Comments and the relevant original records.
For each part of the work, check [authority](requirement.md#verify-authority), confirmed content, assumptions, and replacements.
A new draft, later discussion, or another Design on the same Issue cannot override a decision by itself.

Point directly to the applicable FINAL and formal Design when links exist.
Use these links in the Delivery Context. A progress summary cannot replace the records.
For each PR, identify its part of the work. One merged PR does not prove completion of the whole Issue.

If parallel revisions conflict, confirmation evidence is missing, or assumptions change, pause actions that depend on the decision.
Check the original evidence and current conditions again. If uncertainty remains, ask the Owner to resolve it.
Never select a version by timestamp alone.

## Replace a decision

For a material requirement change, use the [requirement change rules](requirement.md#handle-requirement-changes).
For a material Design change, obtain independent Design Review of the affected choices and Owner confirmation.
Wording changes that preserve the decision need no new approval.

1. After confirmation, post each new FINAL or formal Design as a separate Comment.
   Include the complete decision for the scope it replaces. Identify the old version and the exact scope of replacement.
2. Read back the new Comment. Verify its location and contents before marking the old version.
3. At the top of the old Comment, add `Superseded` and a link to the new Comment.
   For partial replacement, specify the boundary on both versions. Keep the full original text.
4. Update references for the affected work. Keep the old version in effect for the remaining scope.

For example, if only PR B changes acceptance criteria, point B to the replacement.
If the assumptions for PR A still hold, A can continue under the unaffected part of the old FINAL.

Where no Comment applies, record the same relationship in the existing handoff materials.

## Recover from failed writes

If a result is uncertain, check for the write before retrying.
If publication fails, keep the confirmed content and evidence. Report publication as pending.
Do not mark the old version or claim an update. When access returns, complete the missing writes and verify them.

| Failure | Effect |
| --- | --- |
| New FINAL | Do not start regular `deliver` against an unpublished FINAL. Never continue under withdrawn requirements. |
| First or revised formal Design on an existing Issue or PR | Follow the disclosure and recovery steps below. |
| Old version marker or reference update after successful publication | Wherever you can write, point to the effective version and identify the missing updates. Repair them when possible. A missing marker or stale reference alone does not invalidate a verifiable decision. |

### Formal Design pending on an existing Issue or PR

For `adhoc` without an Issue or PR, publication normally waits until the Draft PR exists.
If a write fails on an existing Issue or PR, report the failure immediately.

1. Disclose the pending Comment in a discussion or handoff document that collaborators and successors can access.
   Identify the target Issue or PR, the effective scope, and any differences from the previous version.
   Point to the confirmed Design and its evidence. Never substitute the old version or a progress summary for that decision.
2. Check implementation authorization, current assumptions, and any conflicting decisions.
   Verify that collaborators and successors can check the independent Design Review and the Owner's confirmation of this version.
3. If disclosure is complete and all checks hold, you may continue within authorization without waiting for publication or renewed approval.
4. Otherwise, pause dependent actions, including high-risk changes. Recheck the evidence.
   Complete any missing disclosure. Obtain any missing Review or confirmation. If uncertainty remains, ask the Owner.
5. When access returns, post the complete Design as a separate Comment on the target.
   Read it back before marking any old version or updating references.

## GitHub examples

Use `REPO` for the owner and repository. Set `QUERY` to a search expression.
A limited search gives leads only. If a read fails or returns incomplete results, report the gap.
Do not infer that no record exists.

```sh
gh issue list -R "$REPO" --state all --search "$QUERY" --limit 30 --json number,url,title,state
```

Set `ISSUE` to the Issue number. Since `gh issue view` also accepts PR numbers, check the URL.

```sh
gh issue view "$ISSUE" -R "$REPO" --json number,url,title,state,author,body
```

For Comments, `ISSUE` can also identify a PR. Read every page.

```sh
gh api --paginate "repos/${REPO}/issues/${ISSUE}/comments?per_page=100"
```

Before each write, verify authorization and actual permissions. Check the target and the complete text in `BODY_FILE`.
For a new Issue, set `TITLE` to its title.

```sh
gh issue create -R "$REPO" --title "$TITLE" --body-file "$BODY_FILE"
```

To add a Comment, use the target Issue or PR number.

```sh
gh api -X POST "repos/${REPO}/issues/${ISSUE}/comments" -F "body=@${BODY_FILE}" --jq .html_url
```

To verify or edit a Comment, set `COMMENT_ID` to its ID. Read it again immediately before editing.

```sh
gh api "repos/${REPO}/issues/comments/${COMMENT_ID}"
```

Check the parent (for example, `issue_url`) and current text. If either differs from your expectation, reassess before writing.
`PATCH` replaces the entire body. Include the full original text when adding a marker. Edit by ID only.

```sh
gh api -X PATCH "repos/${REPO}/issues/comments/${COMMENT_ID}" -F "body=@${BODY_FILE}" --jq .html_url
```
