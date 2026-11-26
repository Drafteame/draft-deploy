//go:build parity

package parity

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
)

// errNotModeled is what the fake target returns for calls the B1 fake does not
// implement (AddPermission, RemovePermission, GetPolicy).
var errNotModeled = errors.New("parity: call not modeled by the fake")

// docStatus is the HTTP status the Lambda API reference documents for each
// error code. The fake has no HTTP layer, so its status is derived from this
// table; against AWS the real status is read from the response.
var docStatus = map[string]int{
	"ResourceNotFoundException":                     404,
	"ProvisionedConcurrencyConfigNotFoundException": 404,
	"ResourceConflictException":                     409,
	"PreconditionFailedException":                   412,
	"TooManyRequestsException":                      429,
	"InvalidParameterValueException":                400,
	"ValidationException":                           400,
	"ResourceInUseException":                        400,
	"ServiceException":                              500,
}

// errInfo normalizes an error to its smithy API code and HTTP status.
func errInfo(err error) (code string, status int) {
	if err == nil {
		return "ok", 0
	}
	if errors.Is(err, errNotModeled) {
		return "NOT_MODELED", 0
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		status = re.HTTPStatusCode()
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		code = ae.ErrorCode()
		if status == 0 {
			status = docStatus[code]
		}
		return code, status
	}
	return fmt.Sprintf("unclassified(%T)", err), status
}

// Fact is one normalized observation, keyed "step.field".
type Fact struct{ Key, Val string }

// Obs is the ordered list of facts a scenario recorded on one target.
type Obs struct {
	Facts []Fact
	idx   map[string]int
}

// Rec records a fact. Keys must be unique inside a scenario.
func (o *Obs) Rec(key, val string) {
	if o.idx == nil {
		o.idx = map[string]int{}
	}
	if _, dup := o.idx[key]; dup {
		panic("parity: duplicate fact key " + key)
	}
	o.idx[key] = len(o.Facts)
	o.Facts = append(o.Facts, Fact{key, val})
}

// RecErr records "<step>.err" (the API code, or "ok") and, for failures that
// carry one, "<step>.http".
func (o *Obs) RecErr(step string, err error) {
	code, status := errInfo(err)
	o.Rec(step+".err", code)
	if err != nil && status != 0 {
		o.Rec(step+".http", strconv.Itoa(status))
	}
}

// Get returns a fact value and whether it exists.
func (o *Obs) Get(key string) (string, bool) {
	i, ok := o.idx[key]
	if !ok {
		return "", false
	}
	return o.Facts[i].Val, true
}

const missing = "<missing>"

// Value normalization helpers. Volatile values (ids, timestamps, account ARNs,
// code hashes) are never recorded verbatim: only their presence or their
// relation to an earlier value.

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func num[T ~int32 | ~int64](p *T) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.FormatInt(int64(*p), 10)
}

func present(p *string) string {
	if p == nil || *p == "" {
		return "<nil>"
	}
	return "set"
}

func changed(before, after string) string {
	if before == after {
		return "same"
	}
	return "changed"
}

func weights(m map[string]float64) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.FormatFloat(m[k], 'f', -1, 64))
	}
	return strings.Join(parts, ",")
}

// matchKey reports whether key matches pattern; a trailing "*" matches a prefix.
func matchKey(pattern, key string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(key, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == key
}
