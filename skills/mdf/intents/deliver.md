# Deliver a confirmed requirement

To continue existing work, start with [delivery recovery](../references/delivery-recovery.md). For new work, continue below.

For `$mdf deliver [--yolo]`, [check the route](../references/requirement.md#choose-the-route).
For regular delivery, verify the [effective FINAL](../references/decision-versions.md#find-the-effective-decision) on the specified Issue.

1. Require human confirmation and publication of the full FINAL in an Issue Comment.
   If either is missing, explain the gap. Continue the [RFC](rfc.md) within authorization. Do not implement.
2. Verify separate [implementation authorization](../references/requirement.md#verify-authority) for this scope.
   One message can express both decisions. If only confirmation exists, report the missing authorization and stop.
3. Identify which acceptance criteria this PR covers.
   Take the [handoff](../references/requirement.md#hand-off) into [ordinary delivery](../references/delivery.md).

Even with `--yolo`, do not treat a raw request as a FINAL or choose adhoc for the caller.
