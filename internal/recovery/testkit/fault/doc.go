// Package fault is the fault-injection half of the recoverable-deploys testkit (B2).
//
// It has three parts:
//
//   - A client interceptor (build tag faultinject): Injector wraps the awsapi
//     interfaces (DynamoDB, S3, Lambda, CloudFormation, GitHub) and fails call N
//     with throttling, timeout, 5xx or a lost response (the inner call is applied
//     and an ambiguous error is returned).
//   - A process cut (build tag faultinject): CutHook implements the hook of
//     internal/recovery/fault. When the binary is built with -tags faultinject,
//     init reads DRAFT_DEPLOY_FAULT_CUT=<step>:<phase> and installs a hook that
//     kills the process at that point. No file without the tag reads the variable
//     (the guard test in internal/recovery/fault enforces it).
//   - A DynamoDB fake (no tag, no external dependency): DynamoDB implements
//     awsapi.DynamoDB in memory.
//
// # DynamoDB: fake, not DynamoDB Local
//
// Docker was available on the authoring machine, but DynamoDB Local needs a
// container (or a JVM and a downloaded jar) and a network port. CI would have to
// provide it, and `go test ./...` would stop being self-contained. The store only
// needs a small, well-defined slice of DynamoDB, so an in-memory fake that runs in
// plain `go test` was preferred. It models what the five race rules rely on:
//
//   - ConditionExpression on PutItem, UpdateItem, DeleteItem and every
//     TransactWriteItems member (comparisons, AND/OR/NOT, BETWEEN, IN,
//     attribute_exists, attribute_not_exists, begins_with, contains, size).
//   - ReturnValuesOnConditionCheckFailure=ALL_OLD: the failure carries the row as
//     it was (ConditionalCheckFailedException.Item, or the item of the matching
//     CancellationReason of a TransactionCanceledException).
//   - TransactWriteItems is all-or-nothing, conditions are evaluated against the
//     state before the transaction, two operations on one item are rejected, and
//     a repeated ClientRequestToken is a no-op.
//   - UpdateItem with SET (including if_not_exists, list_append, + and -), REMOVE
//     and ADD (numbers).
//   - Query with KeyConditionExpression, FilterExpression, ScanIndexForward,
//     Limit and ExclusiveStartKey; GetItem and Query accept ConsistentRead.
//
// Differences from the real service that tests must know about: reads are always
// strongly consistent (ConsistentRead is accepted and ignored), the table has a
// string hash key PK and string range key SK, there are no secondary indexes, and
// unsupported expression features (DELETE clause, attribute paths with list
// indexes, attribute_type) return a ValidationException instead of being ignored.
// If the store ever needs something outside this slice, the right move is to run
// the same tests against DynamoDB Local, not to grow the fake without bound.
package fault
