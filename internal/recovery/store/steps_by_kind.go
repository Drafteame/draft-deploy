package store

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// ListStepsOfKind returns the steps of kind across every operation of the
// partition, in key order. It is one Query over the partition's OP rows and
// steps, filtered server side; used to read what every deploy declared (the
// HTTP API routes), not the steps of one operation.
func (s *Store) ListStepsOfKind(ctx context.Context, pk string, kind model.StepKind) ([]model.Step, error) {
	return queryPrefixFilter[model.Step](ctx, s, pk, model.OpSK(""), func(b *builder) string {
		return fmt.Sprintf("%s = %s", b.name("kind"), b.value(&types.AttributeValueMemberS{Value: string(kind)}))
	})
}
