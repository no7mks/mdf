# Restore established behavior

To continue existing work, start with [delivery recovery](../references/delivery-recovery.md). For new work, continue below.

[Check the route](../references/requirement.md#choose-the-route). A clear request to repair a regression can express `fix` without a keyword.
Keep the caller's explicit choice of `adhoc` or regular delivery.
For Release or maintenance work, check the [other routes](../references/delivery.md#check-for-other-routes).

1. Compare the fault with the Issue, contract, past behavior or reproduction evidence.
   Identify the deviation, established expectation and regression boundary.
2. A fault report alone grants no implementation authority.
   If a repair needs a new product decision, [pause dependent work](../references/requirement.md#keep-repairs-within-scope).
   Refer new permissions or major trade-offs to the Owner.
3. With a clear goal and implementation authorization, take the [handoff](../references/requirement.md#hand-off) into [ordinary delivery](../references/delivery.md).
   Require no Bug Issue or new RFC for restoration. Keep all high-risk Design requirements.
