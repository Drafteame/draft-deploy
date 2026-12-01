//go:build regression

package regression

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// Call is one AWS call as seen on the wire, normalized so it is stable across
// runs and trees.
type Call struct {
	Service   string         `json:"service"`
	Operation string         `json:"operation"`
	Params    map[string]any `json:"params,omitempty"`
}

// awsEndpoint is an http.RoundTripper that plays AWS for the deployer's SDK
// clients. It records every request in order. Lambda is served by the B1 fake;
// CloudWatch, CloudWatch Logs and EventBridge get minimal canned answers.
type awsEndpoint struct {
	mu      sync.Mutex
	calls   []Call
	lambda  *fakes.Lambda
	aliases map[string]map[string]bool // function -> alias names (the fake has no ListAliases)

	// unhealthy lists qualifiers whose Invoke answers with a function error;
	// badStatus those whose healthcheck answers with HTTP status 500.
	unhealthy map[string]bool
	badStatus map[string]bool

	// metrics are the CloudWatch sums served, keyed "<MetricName>:<ExecutedVersion>".
	// A missing key means "no datapoints".
	metrics map[string]float64

	// throttleBefore / throttleApplied: operation -> 1-based call numbers that
	// answer 429 without applying / after applying the change.
	throttleBefore  map[string]map[int]bool
	throttleApplied map[string]map[int]bool
	rejectErr       map[string]map[int]error // operation -> nth call -> error returned without applying
	opCount         map[string]int

	esms     []map[string]any    // Lambda event source mappings
	policy   map[string][]string // "fn:qualifier" -> statement JSON
	policyAR map[string]string   // statement id -> source ARN
	targets  map[string][]string // EventBridge rule -> target ids
	esmSeq   int
}

func newEndpoint(l *fakes.Lambda) *awsEndpoint {
	return &awsEndpoint{
		lambda: l, aliases: map[string]map[string]bool{},
		unhealthy: map[string]bool{}, badStatus: map[string]bool{}, metrics: map[string]float64{},
		throttleBefore: map[string]map[int]bool{}, throttleApplied: map[string]map[int]bool{}, opCount: map[string]int{}, rejectErr: map[string]map[int]error{},
		policy: map[string][]string{}, policyAR: map[string]string{}, targets: map[string][]string{},
	}
}

func (e *awsEndpoint) record(service, op string, params map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, Call{Service: service, Operation: op, Params: params})
	if service != "lambda" {
		return
	}
	e.opCount[op]++
	n := e.opCount[op]
	if e.throttleBefore[op][n] {
		e.lambda.RejectNext(op, &types.TooManyRequestsException{Message: aws.String("Rate exceeded")})
	}
	if err := e.rejectErr[op][n]; err != nil {
		e.lambda.RejectNext(op, err)
	}
	if e.throttleApplied[op][n] {
		e.lambda.LoseResponse(op, 1)
	}
}

// reject makes the nth call of op fail with err without applying anything.
func (e *awsEndpoint) reject(op string, n int, err error) {
	if e.rejectErr[op] == nil {
		e.rejectErr[op] = map[int]error{}
	}
	e.rejectErr[op][n] = err
}

// throttle schedules a 429 for the nth call of op; applied=true applies the
// change first (the response is what gets lost).
func (e *awsEndpoint) throttle(op string, n int, applied bool) {
	m := e.throttleBefore
	if applied {
		m = e.throttleApplied
	}
	if m[op] == nil {
		m[op] = map[int]bool{}
	}
	m[op][n] = true
}

func (e *awsEndpoint) recorded() []Call {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Call{}, e.calls...)
}

func (e *awsEndpoint) trackAlias(fn, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.aliases[fn] == nil {
		e.aliases[fn] = map[string]bool{}
	}
	e.aliases[fn][name] = true
}

// config returns the aws.Config deployer.New is built from.
func (e *awsEndpoint) config() aws.Config {
	return aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIAFAKE", "fake", ""),
		HTTPClient:  &http.Client{Transport: e},
		Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		APIOptions:  []func(*middleware.Stack) error{e.cloudwatchOption},
	}
}

var (
	reFunctions = regexp.MustCompile(`^/(2015-03-31|2017-10-31|2019-09-30|2019-09-25)/functions(?:/([^/]+)(?:/(.*))?)?$`)
	reESM       = regexp.MustCompile(`^/2015-03-31/event-source-mappings(?:/([^/]+))?$`)
	reTags      = regexp.MustCompile(`^/2017-03-31/tags/(.+)$`)
)

func (e *awsEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	host := req.URL.Host
	switch {
	case strings.HasPrefix(host, "lambda."):
		return e.lambdaRT(req, body)
	case strings.HasPrefix(host, "logs."):
		return e.jsonRPCRT("logs", req, body)
	case strings.HasPrefix(host, "events."):
		return e.jsonRPCRT("events", req, body)
	}
	return nil, fmt.Errorf("regression harness: unexpected AWS host %q", host)
}

func respond(status int, header http.Header, body []byte) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Proto:         "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
}

func jsonResp(status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	return respond(status, h, b)
}

func lambdaErr(err error) *http.Response {
	if errors.Is(err, fakes.ErrResponseLost) { // applied, then throttled
		err = &types.TooManyRequestsException{Message: aws.String("Rate exceeded")}
	}
	status, typ := http.StatusInternalServerError, "ServiceException"
	var (
		nf    *types.ResourceNotFoundException
		cf    *types.ResourceConflictException
		pf    *types.PreconditionFailedException
		tm    *types.TooManyRequestsException
		pcnf  *types.ProvisionedConcurrencyConfigNotFoundException
		inval *types.InvalidParameterValueException
	)
	switch {
	case errors.As(err, &pcnf):
		status, typ = 404, "ProvisionedConcurrencyConfigNotFoundException"
	case errors.As(err, &nf):
		status, typ = 404, "ResourceNotFoundException"
	case errors.As(err, &cf):
		status, typ = 409, "ResourceConflictException"
	case errors.As(err, &pf):
		status, typ = 412, "PreconditionFailedException"
	case errors.As(err, &tm):
		status, typ = 429, "TooManyRequestsException"
	case errors.As(err, &inval):
		status, typ = 400, "InvalidParameterValueException"
	}
	r := jsonResp(status, map[string]string{"Message": err.Error()})
	r.Header.Set("X-Amzn-Errortype", typ)
	return r
}

// toMap re-encodes v as a generic JSON map and normalizes the volatile or bulky
// values so goldens stay small and stable.
func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return normalize(m).(map[string]any)
}

func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			switch {
			case k == "ZipFile":
				if s, ok := val.(string); ok {
					out[k] = zipDigest(s)
					continue
				}
			case k == "RevisionId":
				out[k] = "<revision>"
				continue
			}
			out[k] = normalize(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = normalize(t[i])
		}
		return out
	}
	return v
}

// zipDigest turns the base64 zip the SDK put on the wire into a short stable
// token (length and sha256 prefix of the raw bytes).
func zipDigest(b64 string) string {
	raw, err := decodeB64(b64)
	if err != nil {
		return "<zip:undecodable>"
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("<zip:%d:%s>", len(raw), hex.EncodeToString(sum[:4]))
}

func (e *awsEndpoint) lambdaRT(req *http.Request, body []byte) (*http.Response, error) {
	ctx := req.Context()
	path := req.URL.EscapedPath()
	q := req.URL.Query()
	m := req.Method

	if tm := reTags.FindStringSubmatch(path); tm != nil {
		arn, _ := url.PathUnescape(tm[1])
		switch m {
		case http.MethodGet:
			e.record("lambda", "ListTags", wire(nil, "Resource", arn))
			out, err := e.lambda.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
			return reply(out, err)
		case http.MethodPost:
			in := &lambda.TagResourceInput{}
			_ = json.Unmarshal(body, in)
			in.Resource = aws.String(arn)
			e.record("lambda", "TagResource", wire(body, "Resource", arn))
			out, err := e.lambda.TagResource(ctx, in)
			return reply(out, err)
		case http.MethodDelete:
			in := &lambda.UntagResourceInput{Resource: aws.String(arn), TagKeys: q["tagKeys"]}
			e.record("lambda", "UntagResource", wire(nil, "Resource", arn, "TagKeys", q["tagKeys"]))
			out, err := e.lambda.UntagResource(ctx, in)
			return reply(out, err)
		}
	}

	if em := reESM.FindStringSubmatch(path); em != nil {
		return e.esmRT(req, body, em[1])
	}

	fm := reFunctions.FindStringSubmatch(path)
	if fm == nil {
		return nil, fmt.Errorf("regression harness: unhandled Lambda request %s %s", m, path)
	}
	api, rest := fm[1], fm[3]
	fn, _ := url.PathUnescape(fm[2])
	qual := q.Get("Qualifier")
	if name, alias, ok := strings.Cut(fn, ":"); ok && qual == "" { // "name:alias" form
		fn, qual = name, alias
	}
	qualPtr := func() *string {
		if qual == "" {
			return nil
		}
		return aws.String(qual)
	}

	switch {
	case fm[2] == "" && m == http.MethodPost: // CreateFunction
		in := &lambda.CreateFunctionInput{}
		_ = json.Unmarshal(body, in)
		e.record("lambda", "CreateFunction", wire(body))
		out, err := e.lambda.CreateFunction(ctx, in)
		return reply(out, err)
	case rest == "" && m == http.MethodGet: // GetFunction
		in := &lambda.GetFunctionInput{FunctionName: aws.String(fn), Qualifier: qualPtr()}
		e.record("lambda", "GetFunction", wire(nil, "FunctionName", fn, "Qualifier", qual))
		out, err := e.lambda.GetFunction(ctx, in)
		if out != nil && out.Configuration != nil {
			c := *out.Configuration
			c.LastUpdateStatus = types.LastUpdateStatusSuccessful
			out.Configuration = &c
		}
		return reply(out, err)
	case rest == "" && m == http.MethodDelete: // DeleteFunction (a version)
		in := &lambda.DeleteFunctionInput{FunctionName: aws.String(fn), Qualifier: qualPtr()}
		e.record("lambda", "DeleteFunction", wire(nil, "FunctionName", fn, "Qualifier", qual))
		out, err := e.lambda.DeleteFunction(ctx, in)
		return reply204(out, err)
	case rest == "code" && m == http.MethodPut:
		in := &lambda.UpdateFunctionCodeInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = aws.String(fn)
		e.record("lambda", "UpdateFunctionCode", wire(body, "FunctionName", fn))
		out, err := e.lambda.UpdateFunctionCode(ctx, in)
		return reply(out, err)
	case rest == "configuration" && m == http.MethodPut:
		in := &lambda.UpdateFunctionConfigurationInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = aws.String(fn)
		e.record("lambda", "UpdateFunctionConfiguration", wire(body, "FunctionName", fn))
		out, err := e.lambda.UpdateFunctionConfiguration(ctx, in)
		return reply(out, err)
	case rest == "concurrency" && m == http.MethodPut:
		in := &lambda.PutFunctionConcurrencyInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = aws.String(fn)
		e.record("lambda", "PutFunctionConcurrency", wire(body, "FunctionName", fn))
		out, err := e.lambda.PutFunctionConcurrency(ctx, in)
		return reply(out, err)
	case rest == "concurrency" && m == http.MethodDelete:
		in := &lambda.DeleteFunctionConcurrencyInput{FunctionName: aws.String(fn)}
		e.record("lambda", "DeleteFunctionConcurrency", wire(nil, "FunctionName", fn))
		out, err := e.lambda.DeleteFunctionConcurrency(ctx, in)
		return reply204(out, err)
	case rest == "versions" && m == http.MethodPost:
		in := &lambda.PublishVersionInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = aws.String(fn)
		e.record("lambda", "PublishVersion", wire(body, "FunctionName", fn))
		out, err := e.lambda.PublishVersion(ctx, in)
		return reply(out, err)
	case rest == "versions" && m == http.MethodGet:
		in := &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)}
		if mk := q.Get("Marker"); mk != "" {
			in.Marker = aws.String(mk)
		}
		e.record("lambda", "ListVersionsByFunction", wire(nil, "FunctionName", fn, "Marker", q.Get("Marker")))
		out, err := e.lambda.ListVersionsByFunction(ctx, in)
		return reply(out, err)
	case rest == "aliases" && m == http.MethodPost:
		in := &lambda.CreateAliasInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = aws.String(fn)
		e.record("lambda", "CreateAlias", wire(body, "FunctionName", fn))
		out, err := e.lambda.CreateAlias(ctx, in)
		if err == nil {
			e.trackAlias(fn, aws.ToString(in.Name))
		}
		return reply(out, err)
	case rest == "aliases" && m == http.MethodGet: // ListAliases
		e.record("lambda", "ListAliases", wire(nil, "FunctionName", fn))
		e.mu.Lock()
		names := make([]string, 0, len(e.aliases[fn]))
		for n := range e.aliases[fn] {
			names = append(names, n)
		}
		e.mu.Unlock()
		list := []any{}
		for _, n := range sortedStrings(names) {
			a, err := e.lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(fn), Name: aws.String(n)})
			if err == nil {
				list = append(list, a)
			}
		}
		return jsonResp(200, map[string]any{"Aliases": list}), nil
	case strings.HasPrefix(rest, "aliases/") && m == http.MethodGet:
		name, _ := url.PathUnescape(strings.TrimPrefix(rest, "aliases/"))
		in := &lambda.GetAliasInput{FunctionName: aws.String(fn), Name: aws.String(name)}
		e.record("lambda", "GetAlias", wire(nil, "FunctionName", fn, "Name", name))
		out, err := e.lambda.GetAlias(ctx, in)
		return reply(out, err)
	case strings.HasPrefix(rest, "aliases/") && m == http.MethodPut:
		name, _ := url.PathUnescape(strings.TrimPrefix(rest, "aliases/"))
		in := &lambda.UpdateAliasInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName, in.Name = aws.String(fn), aws.String(name)
		e.record("lambda", "UpdateAlias", wire(body, "FunctionName", fn, "Name", name))
		out, err := e.lambda.UpdateAlias(ctx, in)
		return reply(out, err)
	case rest == "provisioned-concurrency" && api == "2019-09-30":
		switch m {
		case http.MethodPut:
			in := &lambda.PutProvisionedConcurrencyConfigInput{}
			_ = json.Unmarshal(body, in)
			in.FunctionName, in.Qualifier = aws.String(fn), qualPtr()
			e.record("lambda", "PutProvisionedConcurrencyConfig", wire(body, "FunctionName", fn, "Qualifier", qual))
			out, err := e.lambda.PutProvisionedConcurrencyConfig(ctx, in)
			return reply202(out, err)
		case http.MethodGet:
			in := &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: qualPtr()}
			e.record("lambda", "GetProvisionedConcurrencyConfig", wire(nil, "FunctionName", fn, "Qualifier", qual))
			out, err := e.lambda.GetProvisionedConcurrencyConfig(ctx, in)
			return reply(out, err)
		case http.MethodDelete:
			in := &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: qualPtr()}
			e.record("lambda", "DeleteProvisionedConcurrencyConfig", wire(nil, "FunctionName", fn, "Qualifier", qual))
			out, err := e.lambda.DeleteProvisionedConcurrencyConfig(ctx, in)
			return reply204(out, err)
		}
	case rest == "event-invoke-config" && m == http.MethodPut:
		in := &lambda.PutFunctionEventInvokeConfigInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName, in.Qualifier = aws.String(fn), qualPtr()
		e.record("lambda", "PutFunctionEventInvokeConfig", wire(body, "FunctionName", fn, "Qualifier", qual))
		out, err := e.lambda.PutFunctionEventInvokeConfig(ctx, in)
		if err == nil { // LastModified is epoch seconds on the wire, not the fake's time.Time encoding
			return jsonResp(200, map[string]any{"FunctionArn": aws.ToString(out.FunctionArn), "LastModified": fixedNow.Unix()}), nil
		}
		return reply(out, err)
	case rest == "policy" && m == http.MethodPost: // AddPermission
		in := map[string]any{}
		_ = json.Unmarshal(body, &in)
		sid := fmt.Sprint(in["StatementId"])
		e.record("lambda", "AddPermission", wire(body, "FunctionName", fn, "Qualifier", qual))
		key := fn + ":" + qual
		e.mu.Lock()
		defer e.mu.Unlock()
		if _, dup := e.policyAR[key+"/"+sid]; dup {
			return lambdaErr(&types.ResourceConflictException{Message: aws.String("statement already exists")}), nil
		}
		e.policyAR[key+"/"+sid] = fmt.Sprint(in["SourceArn"])
		stmt, _ := json.Marshal(map[string]any{"Sid": sid, "Effect": "Allow", "Action": in["Action"],
			"Condition": map[string]any{"ArnLike": map[string]string{"AWS:SourceArn": fmt.Sprint(in["SourceArn"])}}})
		e.policy[key] = append(e.policy[key], string(stmt))
		return jsonResp(201, map[string]any{"Statement": string(stmt)}), nil
	case rest == "policy" && m == http.MethodGet: // GetPolicy
		e.record("lambda", "GetPolicy", wire(nil, "FunctionName", fn, "Qualifier", qual))
		e.mu.Lock()
		defer e.mu.Unlock()
		stmts := e.policy[fn+":"+qual]
		if len(stmts) == 0 {
			return lambdaErr(&types.ResourceNotFoundException{Message: aws.String("no policy")}), nil
		}
		pol := `{"Version":"2012-10-17","Statement":[` + strings.Join(stmts, ",") + `]}`
		return jsonResp(200, map[string]any{"Policy": pol, "RevisionId": "r"}), nil
	case strings.HasPrefix(rest, "policy/") && m == http.MethodDelete: // RemovePermission
		sid, _ := url.PathUnescape(strings.TrimPrefix(rest, "policy/"))
		e.record("lambda", "RemovePermission", wire(nil, "FunctionName", fn, "Qualifier", qual, "StatementId", sid))
		key := fn + ":" + qual
		e.mu.Lock()
		defer e.mu.Unlock()
		kept := e.policy[key][:0:0]
		for _, st := range e.policy[key] {
			if !strings.Contains(st, `"Sid":"`+sid+`"`) {
				kept = append(kept, st)
			}
		}
		e.policy[key] = kept
		return respond(204, nil, nil), nil
	case rest == "invocations" && m == http.MethodPost:
		e.record("lambda", "Invoke", map[string]any{
			"FunctionName":   fn,
			"Qualifier":      qual,
			"InvocationType": req.Header.Get("X-Amz-Invocation-Type"),
			"ClientContext":  req.Header.Get("X-Amz-Client-Context"),
			"Payload":        string(body),
		})
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		if e.unhealthy[qual] {
			h.Set("X-Amz-Function-Error", "Unhandled")
			return respond(200, h, []byte(`{"errorType":"Boom","errorMessage":"unhealthy"}`)), nil
		}
		if e.badStatus[qual] {
			return respond(200, h, []byte(`{"statusCode":500}`)), nil
		}
		return respond(200, h, []byte(`{"statusCode":200}`)), nil
	}
	return nil, fmt.Errorf("regression harness: unhandled Lambda request %s %s", m, path)
}

// wire builds the recorded parameters of a Lambda call from what went on the
// wire: the JSON body as sent (so only fields the deployer actually set appear)
// plus the path and query parameters, with empty values dropped.
func wire(body []byte, kv ...any) map[string]any {
	m := map[string]any{}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &m)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		switch v := kv[i+1].(type) {
		case string:
			if v == "" {
				continue
			}
		case []string:
			if len(v) == 0 {
				continue
			}
		}
		m[kv[i].(string)] = kv[i+1]
	}
	return normalize(m).(map[string]any)
}

func reply(out any, err error) (*http.Response, error) {
	if err != nil {
		return lambdaErr(err), nil
	}
	return jsonResp(200, out), nil
}

func reply202(out any, err error) (*http.Response, error) {
	if err != nil {
		return lambdaErr(err), nil
	}
	r := jsonResp(202, out)
	return r, nil
}

func reply204(_ any, err error) (*http.Response, error) {
	if err != nil {
		return lambdaErr(err), nil
	}
	return respond(204, nil, nil), nil
}

// cloudwatchOption answers CloudWatch GetMetricStatistics at the SDK middleware
// level: the CloudWatch client speaks rpc-v2-cbor, and intercepting the typed
// input records exactly what the deployer asked for and lets a scenario script
// the datapoints without a CBOR encoder.
func (e *awsEndpoint) cloudwatchOption(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("reg1.cloudwatch",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			input, ok := in.Parameters.(*cloudwatch.GetMetricStatisticsInput)
			if !ok {
				return next.HandleInitialize(ctx, in)
			}
			dims := make([]string, 0, len(input.Dimensions))
			version := ""
			for _, d := range input.Dimensions {
				dims = append(dims, aws.ToString(d.Name)+"="+aws.ToString(d.Value))
				if aws.ToString(d.Name) == "ExecutedVersion" {
					version = aws.ToString(d.Value)
				}
			}
			stats := make([]string, 0, len(input.Statistics))
			for _, st := range input.Statistics {
				stats = append(stats, string(st))
			}
			metric := aws.ToString(input.MetricName)
			e.record("cloudwatch", "GetMetricStatistics", map[string]any{
				"Namespace":     aws.ToString(input.Namespace),
				"MetricName":    metric,
				"Period":        aws.ToInt32(input.Period),
				"Statistics":    stats,
				"Dimensions":    dims,
				"WindowSeconds": int64(input.EndTime.Sub(aws.ToTime(input.StartTime)).Seconds()),
			})
			out := &cloudwatch.GetMetricStatisticsOutput{}
			e.mu.Lock()
			sum, has := e.metrics[metric+":"+version]
			e.mu.Unlock()
			if has {
				out.Datapoints = []cwtypes.Datapoint{{Sum: aws.Float64(sum)}}
			}
			return middleware.InitializeOutput{Result: out}, middleware.Metadata{}, nil
		}), middleware.Before)
}

func (e *awsEndpoint) jsonRPCRT(service string, req *http.Request, body []byte) (*http.Response, error) {
	target := req.Header.Get("X-Amz-Target")
	op := target[strings.LastIndex(target, ".")+1:]
	var p map[string]any
	_ = json.Unmarshal(body, &p)
	e.record(service, op, normalize(p).(map[string]any))
	var out any = map[string]any{}
	if service == "events" {
		name, _ := p["Name"].(string)
		rule, _ := p["Rule"].(string)
		switch op {
		case "PutRule":
			arn := "arn:aws:events:us-east-1:123456789012:rule/" + name
			if bus, _ := p["EventBusName"].(string); bus != "" {
				arn = "arn:aws:events:us-east-1:123456789012:rule/" + bus + "/" + name
			}
			out = map[string]any{"RuleArn": arn}
		case "PutTargets":
			e.mu.Lock()
			if ts, ok := p["Targets"].([]any); ok {
				for _, t := range ts {
					if m, ok := t.(map[string]any); ok {
						e.targets[rule] = append(e.targets[rule], fmt.Sprint(m["Id"]))
					}
				}
			}
			e.mu.Unlock()
			out = map[string]any{"FailedEntryCount": 0, "FailedEntries": []any{}}
		case "ListTargetsByRule":
			e.mu.Lock()
			ts := []any{}
			for _, id := range e.targets[rule] {
				ts = append(ts, map[string]any{"Id": id, "Arn": "arn:aws:lambda:us-east-1:123456789012:function:x:live"})
			}
			e.mu.Unlock()
			out = map[string]any{"Targets": ts}
		case "RemoveTargets":
			out = map[string]any{"FailedEntryCount": 0, "FailedEntries": []any{}}
		}
	}
	return jsonResp(200, out), nil
}

// Golden is what a scenario produces and what is stored in testdata/golden.
type Golden struct {
	Scenario  string         `json:"scenario"`
	Preflight string         `json:"preflight,omitempty"`
	Calls     []Call         `json:"calls"`
	Result    map[string]any `json:"result"`
	Error     string         `json:"error,omitempty"`
}

func decodeB64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

func sortedStrings(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

// esmRT serves Lambda event source mappings from harness state.
func (e *awsEndpoint) esmRT(req *http.Request, body []byte, uuid string) (*http.Response, error) {
	in := map[string]any{}
	_ = json.Unmarshal(body, &in)
	view := func(m map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			if !strings.HasPrefix(k, "_") {
				out[k] = v
			}
		}
		return out
	}
	switch req.Method {
	case http.MethodGet:
		q := req.URL.Query()
		e.record("lambda", "ListEventSourceMappings", wire(nil, "FunctionName", q.Get("FunctionName"), "EventSourceArn", q.Get("EventSourceArn")))
		e.mu.Lock()
		defer e.mu.Unlock()
		list := []any{}
		for _, m := range e.esms {
			if m["_fn"] == q.Get("FunctionName") && (q.Get("EventSourceArn") == "" || m["EventSourceArn"] == q.Get("EventSourceArn")) {
				list = append(list, view(m))
			}
		}
		return jsonResp(200, map[string]any{"EventSourceMappings": list}), nil
	case http.MethodPost:
		e.record("lambda", "CreateEventSourceMapping", wire(body))
		e.mu.Lock()
		defer e.mu.Unlock()
		e.esmSeq++
		m := map[string]any{"UUID": fmt.Sprintf("esm-%d", e.esmSeq), "EventSourceArn": in["EventSourceArn"], "State": "Creating", "_fn": in["FunctionName"]}
		e.esms = append(e.esms, m)
		return jsonResp(202, view(m)), nil
	case http.MethodPut:
		e.record("lambda", "UpdateEventSourceMapping", wire(body, "UUID", uuid))
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, m := range e.esms {
			if m["UUID"] == uuid {
				return jsonResp(202, view(m)), nil
			}
		}
		return lambdaErr(&types.ResourceNotFoundException{Message: aws.String("no such mapping")}), nil
	case http.MethodDelete:
		e.record("lambda", "DeleteEventSourceMapping", wire(nil, "UUID", uuid))
		e.mu.Lock()
		defer e.mu.Unlock()
		for i, m := range e.esms {
			if m["UUID"] == uuid {
				e.esms = append(e.esms[:i], e.esms[i+1:]...)
				return jsonResp(202, view(m)), nil
			}
		}
		return lambdaErr(&types.ResourceNotFoundException{Message: aws.String("no such mapping")}), nil
	}
	return nil, fmt.Errorf("regression harness: unhandled ESM request %s", req.Method)
}

// seedESM / seedRule put pre-existing state in the endpoint (not recorded).
func (e *awsEndpoint) seedESM(qualifiedFn, sourceARN string) {
	e.esmSeq++
	e.esms = append(e.esms, map[string]any{"UUID": fmt.Sprintf("esm-%d", e.esmSeq), "EventSourceArn": sourceARN, "State": "Enabled", "_fn": qualifiedFn})
}

func (e *awsEndpoint) seedRule(fn, qual, rule, ruleARN string) {
	key := fn + ":" + qual
	sid := "eb-" + rule
	stmt, _ := json.Marshal(map[string]any{"Sid": sid, "Effect": "Allow", "Condition": map[string]any{"ArnLike": map[string]string{"AWS:SourceArn": ruleARN}}})
	e.policy[key] = append(e.policy[key], string(stmt))
	e.policyAR[key+"/"+sid] = ruleARN
	e.targets[rule] = append(e.targets[rule], rule+"-target")
}

// newFakeLambda returns the fake the golden harness runs on. Its GetFunction
// handler reports LastUpdateStatus Successful on the wire (the legacy deployer
// waits for it), so the fake itself must settle updates at once: otherwise the
// next update would hit the 409 of a function the fake still thinks InProgress.
func newFakeLambda() *fakes.Lambda {
	l := fakes.NewLambda(func() time.Time { return fixedNow })
	l.SetUpdateSettleReads(0)
	return l
}
