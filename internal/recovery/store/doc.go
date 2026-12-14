// Package store persists STATE, REQUEST, OP, FUNCTION and STEP rows in DynamoDB
// and implements the five race rules once, for every task that writes state.
//
// # Layout and who owns what
//
// Store is a concrete type (awsapi.DynamoDB, table name, clock). S1 owns
// store.go, store_errors.go, rows.go, conditional*.go and their tests: the
// primitives. S2 (lease), S3 (request), S5 (close) and S7 add METHODS on *Store
// in their own files (lease*.go, request*.go, close*.go, race_test.go) built on
// the primitives. There is deliberately no big Store interface for them to edit
// (it would make their PRs conflict): a consumer that needs a fake declares its
// own small interface with only the methods it calls (the Go idiom).
//
// # Primitives
//
// Writes are values (Write) built by Create, UpdateRow, UpdateState and Check,
// and run with Store.Do (one write) or Store.Transact (all or nothing, at most
// 100, never two on the same item). Every Write carries a condition; the package
// has no unconditional write. Reads (GetState, GetRequest, GetOp, GetFunction,
// GetStep, ListSteps, ListFunctions) are always ConsistentRead.
//
// # The five race rules
//
//  1. Every write is conditional: Create is attribute_not_exists(PK); UpdateRow
//     checks attribute_exists(PK) and revision = expected and bumps revision;
//     UpdateState checks attribute_exists(PK), leaseOwner and leaseEpoch (the
//     fence). Callers add conditions (Cond) for the rest (availability,
//     generation, leaseExpiresAt, step status).
//  2. A change to STATE together with another row is one Transact.
//  3. Reads that decide anything use ConsistentRead: true.
//  4. When a condition fails, DynamoDB returns the row as it is
//     (ReturnValuesOnConditionCheckFailure=ALL_OLD) and the write's own-write
//     criterion decides whether the write had in fact been applied (the response
//     was lost). If so the call succeeds idempotently; if not it returns
//     ErrConditionFailed carrying the current row so the caller decides. The
//     criterion lives in the constructors and is documented on each:
//     STATE: leaseOwner and leaseEpoch of the returned row equal what this write
//     set; OP, FUNCTION and STEP: revision equals the one this write set (and,
//     to tell a lost response from a lost race, the attributes it set have its
//     values); Create: the returned row is the row it tried to write. In a
//     transaction every operation must be recognised the same way (an operation
//     that passed is judged by a consistent read of its row).
//  5. Nothing touches AWS before holding the lease: not enforced here (S2 and
//     G1); this package never talks to AWS other than DynamoDB.
//
// # Reserved words
//
// Every attribute name in a condition, update, filter or key condition goes
// through an alias (#a0, #a1, ...) and every value through :v0, :v1, ...; the
// builder defines an alias only where it uses it. Nothing depends on DynamoDB's
// reserved-word list (status, result, name, owner, type, value, token, hash,
// region, role, state, action, ...).
//
// # Rules for callers
//
//   - Counters (blockedStep, closedGeneration, generation, ...) are written with
//     Set and the computed value. UpdateRow needs at least one Set and refuses
//     Incr (two writers on one revision that only Incr or only Remove would both
//     be reported as own writes and an increment would be lost). Incr is allowed
//     in UpdateState only when the write changes the lease identity (acquire,
//     takeover, release; leaseEpoch uses it); in a write that keeps the identity
//     counters are written with Set and the computed value (S5: generation =
//     base+1 with Set), because an Incr cannot be verified on replay. Incr needs
//     a delta >= 1, and leaseEpoch cannot be removed.
//   - In every STATE write the own-write criterion is identity AND values: the
//     row has the owner and epoch the write leaves, every Set holds its value and
//     every Remove is absent (the identity alone names nobody after a release or
//     close). A write that keeps the identity needs at least one Set to be
//     recognised. Incr is not verified, so it is only for writes that change the
//     identity to a unique one (acquire, takeover).
//   - Accepted limits of the own-write criterion: two processes with the same
//     leaseOwner string are indistinguishable (S2 builds a unique owner from
//     runID/attempt plus an execution id); two writers that set exactly the same
//     values on the same revision both succeed, and the revision goes up once.
//   - "A STEP is never modified once closed" is enforced by X1/S5 with an extra
//     condition (for example Eq("status", INTENT)); the store does not know it.
//
// # Errors
//
// ErrNotFound, ErrConditionFailed (*ConditionFailedError, with the current row),
// ErrTransactionCanceled (*TransactionCanceledError, with a reason per operation)
// and ErrInvalidInput work with errors.Is and errors.As. Throttling, 5xx and
// timeouts, and a transaction canceled for any reason other than a failed condition
// (TransactionConflict, ThrottlingError, ...), even next to one, are returned
// wrapped, untyped, for the caller to retry; the primitives
// never retry and never sleep (the SDK retries before the error reaches here; the
// policy above that is the step engine's, X1).
//
// # Telemetry
//
// The store emits no span. DoInfo and TransactInfo return a WriteInfo{OwnReplay,
// Items} so the span owner (X1, S2, S5, G1) annotates its span with
// telemetry.DBInfo; Do and Transact delegate to them. When rule 4 recognises an
// own write the store records the catalog event own_write_recognized on the span
// in ctx. The sentinels are registered with telemetry (conditional_failed,
// not_found, validation); a write that may have been applied (timeout, 5xx) wraps
// ErrResultUnknown, class lost_response; a transaction canceled for a retryable
// reason keeps that reason's class (conflict, throttle, validation).
//
// # Rows
//
// Rows are the model types, encoded with attributevalue and their dynamodbav
// tags. Times are epoch milliseconds in int64 (Store.NowMillis, from an injected
// clock); an attribute marked omitempty (leaseExpiresAt, blockedStep,
// closedGeneration, ...) is absent when zero, and Set of a zero value on such an
// attribute removes it so rows keep the shape the model marshals. FUNCTION and
// STEP rows have no revision field in the model: the store treats a missing
// revision as 0 and writes it on the first UpdateRow.
//
// See docs/recovery/CONTRACTS.md.
package store
