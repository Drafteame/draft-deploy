package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// requestHashDomain separates this hash from any other use of SHA-256 over the
// same text and versions the algorithm. Changing it orphans every stored
// REQUEST row, so it never changes; a new algorithm gets a new domain.
const requestHashDomain = "draft-deploy/request/v1\x00"

// RequestHash returns the <hash> of REQUEST#<hash> for a --request-id
// (recovery.ResolveRequestID): lowercase hex of SHA-256 over
// "draft-deploy/request/v1" + NUL + requestID (64 characters).
//
// It is deterministic (a CI re-run passes the same id and lands on the same
// row), it does not contain the id (the id is a CI run identifier that can
// carry repository or branch names, and SK values show up in logs), and it is
// not reversible except by guessing the id. The service and stage are not
// hashed: the PK (model.PartitionKey) already scopes the row to one
// service/stage, so the same id on two services is two requests.
//
// Discrepancy with the SPEC: it says the hash "comes from the package and the
// service". Here it comes from the request id only (the PK carries service and
// stage). With the package in the hash, a re-run of the same deploy with a
// recompiled, different package would stop resuming. The substitute is an
// explicit comparison of the expected package with OP.packageRef:
// ResolveRequest(..., WithExpectedPackage(ref)) returns RequestPackageMismatch.
//
// An empty id means "no id" (the flag was not given) and returns "": there is
// no idempotency without an id, and CreateRequestWrite and ResolveRequest
// refuse an empty hash.
func RequestHash(requestID string) string {
	if requestID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(requestHashDomain + requestID))
	return hex.EncodeToString(sum[:])
}

// CreateRequestWrite is the Write that registers REQUEST#<hash> -> opID. It is
// a Create (attribute_not_exists(PK), race rule 1): of two runs registering the
// same request only one succeeds, and the loser gets ErrConditionFailed (or, in
// a transaction, ErrTransactionCanceled) carrying the winner's row.
//
// G1 and S6 combine it in ONE Transact with Create(OP) and the reservation
// (rule 2), so a REQUEST row never exists without its OP. Run alone (Do), it is
// idempotent: re-sending the identical row after a lost response succeeds.
// The loser then calls ResolveRequest.
func CreateRequestWrite(pk, hash, opID string) Write {
	if hash == "" || opID == "" {
		return invalidWrite(fmt.Errorf("%w: request needs a hash and an operation id", ErrInvalidInput))
	}
	return Create(model.Request{
		Key:         model.Key{PK: pk, SK: model.RequestSK(hash)},
		OperationID: opID,
	})
}

// RegisterRequest registers REQUEST#<hash> -> opID on its own (no OP creation).
// created is true when this call wrote the row (or recognised its own earlier,
// response-lost write). When another run registered the request first, created
// is false and existing is that run's row: its OperationID is the operation to
// resume. Any other error (throttling, timeouts) is returned as is, for the
// caller to retry.
//
// Prefer CreateRequestWrite inside the creation transaction; this is for
// callers that register before creating the OP, which can leave an orphan
// (RequestOrphan).
func (s *Store) RegisterRequest(ctx context.Context, pk, hash, opID string) (created bool, existing model.Request, err error) {
	defer func() {
		if err == nil {
			traceRequest(ctx, hash, existing.OperationID, false)
		}
	}()
	err = s.Do(ctx, CreateRequestWrite(pk, hash, opID))
	if err == nil {
		return true, model.Request{Key: model.Key{PK: pk, SK: model.RequestSK(hash)}, OperationID: opID}, nil
	}
	var cf *ConditionFailedError
	if !errors.As(err, &cf) {
		return false, model.Request{}, err
	}
	if derr := cf.Decode(&existing); derr != nil {
		return false, model.Request{}, derr
	}
	return false, existing, nil
}
