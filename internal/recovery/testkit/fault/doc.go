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
// # Validation the fake does like DynamoDB
//
//   - Reserved words (status, name, size, owner, ...) used without a #placeholder
//     are rejected with ValidationException, in conditions, updates and projections.
//     The list is the published DynamoDB one; check it against the AWS docs if a
//     new attribute name is suspect.
//   - Placeholders must be defined, and every ExpressionAttributeNames and
//     ExpressionAttributeValues entry must be used by an expression of the same
//     call (per member in a transaction).
//   - An update expression is validated (syntax, reserved words, overlapping
//     paths, writing PK/SK) even when its condition fails.
//   - Query needs an equality on PK and at most one SK clause; Limit must be >= 1;
//     a filter cannot name key attributes.
//   - A repeated ClientRequestToken with different parameters fails with
//     IdempotentParameterMismatchException. Tokens expire after 10 minutes; tests
//     move DynamoDB.Now (no sleeping).
//   - Sets compare as sets (order and duplicates ignored); contains works on
//     sets; BETWEEN with low > high and size() on numbers, booleans or null fail.
//
// # Known differences from the real service
//
//   - Reads are always strongly consistent (ConsistentRead is accepted and ignored).
//   - No 1 MB page limit and no 400 KB item limit; only Limit paginates.
//   - LastEvaluatedKey is set only when items remain after the page; the real
//     service can also return one when a page ends exactly at the limit.
//   - No throttling, capacity accounting, TTL, streams or secondary indexes; one
//     table with string keys PK and SK.
//   - Not supported (ValidationException, never ignored): Expected,
//     ConditionalOperator, AttributesToGet, KeyConditions, QueryFilter,
//     AttributeUpdates, the DELETE update clause, list-index paths, nested
//     ProjectionExpression paths, attribute_type and other functions, ReturnValues
//     other than NONE/ALL_OLD (Put, Delete) and NONE/ALL_OLD/ALL_NEW (Update),
//     ADD on sets.
//   - Duplicate members inside a set value are tolerated on input instead of rejected.
//   - Error messages are not byte-identical to AWS; error types and codes are.
//
// If the store needs something outside this slice, run the same tests against
// DynamoDB Local rather than growing the fake without bound.
//
// # Faultinject gotcha for CI
//
// Do not export DRAFT_DEPLOY_FAULT_CUT for a whole job that runs tests with
// -tags faultinject: the init of this package would kill every test binary of
// the job at the cut. Set it only on the one child process that must be cut.
package fault
