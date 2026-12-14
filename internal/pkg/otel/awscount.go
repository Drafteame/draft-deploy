package otel

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go/middleware"

	"github.com/Drafteame/draft-deploy/internal/pkg/spanstat"
)

// AppendCountingMiddlewares adds to the AWS client a middleware that counts its
// calls, attempts and throttles into the spanstat.Counter of the call's context
// and makes no span. It is what the default detail uses in place of otelaws.
func AppendCountingMiddlewares(opts *[]func(*middleware.Stack) error) {
	*opts = append(*opts, func(s *middleware.Stack) error {
		calls := middleware.InitializeMiddlewareFunc("DraftDeployCountCalls",
			func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				if c := spanstat.From(ctx); c != nil {
					c.AddCall()
				}
				return next.HandleInitialize(ctx, in)
			})
		if err := s.Initialize.Add(calls, middleware.Before); err != nil {
			return err
		}
		// The Deserialize step runs once per attempt, inside the retry loop. This
		// middleware goes first so it wraps the deserializer and sees the decoded
		// error (a throttle is an HTTP 400, not a transport error).
		attempts := middleware.DeserializeMiddlewareFunc("DraftDeployCountAttempts",
			func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
				out, md, err := next.HandleDeserialize(ctx, in)
				if c := spanstat.From(ctx); c != nil {
					throttled := err != nil && retry.IsErrorThrottles(retry.DefaultThrottles).IsErrorThrottle(err).Bool()
					c.AddAttempt(throttled)
				}
				return out, md, err
			})
		return s.Deserialize.Add(attempts, middleware.Before)
	})
}
