package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// ListOpsClosedAt returns the OP rows whose closedGeneration is gen: the
// operations that closed the service INTO generation gen. A close sets
// closedGeneration = baseGeneration+1 under the condition STATE.generation =
// baseGeneration, so at most one OP closes each generation; the result has zero
// or one row (more would be a corrupted ledger and the caller must not guess).
//
// STATE does not record which operation closed last (the close removes
// activeOperationId), so this reads the OP rows of the partition. It is a read
// of data already persisted, strongly consistent, and the server-side filter
// keeps the response to the matching rows; the cost is one Query over the
// partition's OP, FUNCTION and STEP rows (proportional to the history of the
// service), paid only when a package is behind the service by exactly one
// generation.
func (s *Store) ListOpsClosedAt(ctx context.Context, pk string, gen int64) ([]model.Op, error) {
	if gen < 1 {
		return nil, fmt.Errorf("%w: closedGeneration starts at 1, got %d", ErrInvalidInput, gen)
	}
	return queryPrefixFilter[model.Op](ctx, s, pk, model.OpSK(""), func(b *builder) string {
		return fmt.Sprintf("%s = %s", b.name("closedGeneration"),
			b.value(&types.AttributeValueMemberN{Value: strconv.FormatInt(gen, 10)}))
	})
}

// ListOpsByReleaseSHA returns the OP rows created from the commit sha (Op.ReleaseSHA,
// compared exactly), in any status and of any kind: the caller keeps the closed
// deploys it wants. `revert --to-sha` resolves a commit to the generation its deploy
// closed. Like ListOpsClosedAt it is one Query over the partition with a server-side
// filter (the cost is the history of the service, paid once per revert).
func (s *Store) ListOpsByReleaseSHA(ctx context.Context, pk, sha string) ([]model.Op, error) {
	if sha == "" {
		return nil, fmt.Errorf("%w: a commit sha is required", ErrInvalidInput)
	}
	return queryPrefixFilter[model.Op](ctx, s, pk, model.OpSK(""), func(b *builder) string {
		return fmt.Sprintf("%s = %s", b.name("releaseSha"), b.value(&types.AttributeValueMemberS{Value: sha}))
	})
}

// ListOpsByStatus returns the OP rows of the service whose status is one of statuses
// (one Query over the partition with a server-side filter; the cost is the history of
// the service). The leftover check reads FAILED and ROLLED_BACK operations with it,
// and only when the drift gate found a function that exists and the baseline lacks.
func (s *Store) ListOpsByStatus(ctx context.Context, pk string, statuses ...model.OpStatus) ([]model.Op, error) {
	if len(statuses) == 0 {
		return nil, fmt.Errorf("%w: at least one status is required", ErrInvalidInput)
	}
	return queryPrefixFilter[model.Op](ctx, s, pk, model.OpSK(""), func(b *builder) string {
		parts := make([]string, len(statuses))
		for i, st := range statuses {
			parts[i] = fmt.Sprintf("%s = %s", b.name("status"), b.value(&types.AttributeValueMemberS{Value: string(st)}))
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	})
}
