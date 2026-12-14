package ratelimit

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// IsThrottle says whether err is AWS telling the caller to slow down:
// TooManyRequestsException, ThrottlingException and the other throttle codes, or
// an HTTP 429. A conflict (ResourceConflictException, 409) is NOT a throttle: the
// function is busy, the account is not over quota, so it must not slow the process.
func IsThrottle(err error) bool {
	return err != nil && telemetry.ClassifyError(err) == telemetry.ClassThrottle
}

// IsRolePropagation says whether err is Lambda refusing a function because IAM has not propagated its
// role yet: InvalidParameterValueException "The role defined for the function cannot be assumed by
// Lambda.", the answer right after the role was created or its trust policy changed. AWS rejects the call
// before doing anything, so sending it again cannot duplicate an effect.
func IsRolePropagation(err error) bool {
	var ip *types.InvalidParameterValueException
	return errors.As(err, &ip) && strings.Contains(ip.ErrorMessage(), "cannot be assumed")
}

// RetryAfter returns the pause AWS asked for: TooManyRequestsException's
// RetryAfterSeconds, or the Retry-After header of the HTTP response (seconds or
// an HTTP date). ok is false when there is none.
func RetryAfter(err error) (time.Duration, bool) {
	var tm *types.TooManyRequestsException
	if errors.As(err, &tm) && tm.RetryAfterSeconds != nil {
		if d, ok := parseRetryAfter(*tm.RetryAfterSeconds, time.Now()); ok {
			return d, true
		}
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.Response != nil {
		if v := re.Response.Header.Get("Retry-After"); v != "" {
			return parseRetryAfter(v, time.Now())
		}
	}
	return 0, false
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
		return time.Duration(f * float64(time.Second)), true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, t.Sub(now)), true
	}
	return 0, false
}
