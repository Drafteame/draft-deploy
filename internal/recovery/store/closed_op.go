package store

import (
	"context"
	"fmt"
	"strconv"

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
