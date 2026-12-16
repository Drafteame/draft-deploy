package opsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	testTable   = "state"
	testAccount = "111111111111"
	testRegion  = "us-east-1"
)

var testNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

type memAudit struct {
	mu   sync.Mutex
	recs []AuditRecord
}

func (a *memAudit) Record(_ context.Context, rec AuditRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recs = append(a.recs, rec)
}

// fakeReader serves GetItem and Query from the in-memory table and counts the
// calls, so tests can tell whether the table was read at all.
type fakeReader struct {
	ddb   *fault.DynamoDB
	reads int
}

func (f *fakeReader) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.reads++
	return f.ddb.GetItem(ctx, in, opts...)
}

func (f *fakeReader) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.reads++
	return f.ddb.Query(ctx, in, opts...)
}

func (f *fakeReader) Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	f.reads++
	return &dynamodb.ScanOutput{}, nil
}

type harness struct {
	srv    *Server
	audit  *memAudit
	reader *fakeReader
}

// newHarness seeds service "orders" in stage "prod" as BUSY with one deploy
// running, and serves it through ReadOnlyDynamoDB.
func newHarness(t *testing.T, policy Policy) *harness {
	t.Helper()
	ddb := fault.NewDynamoDB(testTable)
	seed, err := store.New(ddb, testTable, store.WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	pk := model.PartitionKey(testAccount, testRegion, "orders", "prod")
	rows := []store.Write{
		store.Create(model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityBusy, Generation: 7, ActiveOperationID: "op1"}),
		store.Create(model.Op{
			Key: model.Key{PK: pk, SK: model.OpSK("op1")}, Kind: model.OpKindDeploy, Status: model.OpRunning,
			Direction: model.DirectionForward, Revision: 1, BaseGeneration: 7,
		}),
	}
	for _, w := range rows {
		if err := seed.Do(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}

	reader := &fakeReader{ddb: ddb}
	ro := ReadOnlyDynamoDB{R: reader}
	st, err := store.New(ro, testTable, store.WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	audit := &memAudit{}
	srv, err := New(Config{
		Auth: SimulatedAuthenticator{}, Policy: policy, Audit: audit,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:      func() time.Time { return testNow },
		Backends: map[string]Backend{"prod": {Account: testAccount, Region: testRegion, Store: st, Table: testTable, Scanner: ro}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{srv: srv, audit: audit, reader: reader}
}

func (h *harness) get(t *testing.T, path, user, perms string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if user != "" {
		req.Header.Set(HeaderSimUser, user)
	}
	if perms != "" {
		req.Header.Set(HeaderSimPermissions, perms)
	}
	rr := httptest.NewRecorder()
	h.srv.ServeHTTP(rr, req)
	return rr
}

var readers = Policy{ReadPermission: "deploys.read", AllowSimulated: true}

func TestStatusReturnsTheRecordedState(t *testing.T) {
	t.Parallel()
	h := newHarness(t, readers)

	rr := h.get(t, "/v1/stages/prod/services/orders/status", "ana@example.com", "deploys.read")

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
	}
	var got struct {
		Registered   bool   `json:"registered"`
		Availability string `json:"availability"`
		Account      string `json:"account"`
		Operation    struct {
			ID string `json:"id"`
		} `json:"operation"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Registered || got.Availability != "BUSY" || got.Operation.ID != "op1" || got.Account != testAccount {
		t.Fatalf("unexpected status %s", rr.Body)
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("responses must not be cached")
	}
	rec := h.onlyAudit(t)
	if !rec.Allowed || rec.Email != "ana@example.com" || !rec.Simulated || rec.HTTPStatus != http.StatusOK || rec.Service != "orders" {
		t.Fatalf("unexpected audit %+v", rec)
	}
}

func TestRefusedRequestsReadNothingAndAreAudited(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, user, perms string
		policy                  Policy
		want                    int
	}{
		{"no identity", "/v1/stages/prod/services/orders/status", "", "", readers, http.StatusUnauthorized},
		{"malformed identity", "/v1/stages/prod/services/orders/status", "not-an-email", "deploys.read", readers, http.StatusUnauthorized},
		{"missing read permission", "/v1/stages/prod/services/orders/status", "ana@example.com", "users.read", readers, http.StatusForbidden},
		{"simulated identity not allowed", "/v1/stages/prod/services/orders/status", "ana@example.com", "deploys.read", Policy{ReadPermission: "deploys.read"}, http.StatusForbidden},
		{"invalid service name", "/v1/stages/prod/services/Orders%2F..%2Fx/status", "ana@example.com", "deploys.read", readers, http.StatusBadRequest},
		{"unknown stage", "/v1/stages/staging/services/orders/status", "ana@example.com", "deploys.read", readers, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, tc.policy)

			rr := h.get(t, tc.path, tc.user, tc.perms)

			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d, body %s", rr.Code, tc.want, rr.Body)
			}
			if h.reader.reads != 0 {
				t.Fatalf("a refused request read the table %d time(s)", h.reader.reads)
			}
			if bytes.Contains(rr.Body.Bytes(), []byte("permission")) {
				t.Fatal("the reason of a refusal must not reach the caller")
			}
			if rec := h.onlyAudit(t); rec.Allowed || rec.HTTPStatus != tc.want || rec.Reason == "" {
				t.Fatalf("unexpected audit %+v", rec)
			}
		})
	}
}

func TestOnlyGetIsRouted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, readers)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequestWithContext(t.Context(), method, "/v1/stages/prod/services/orders/status", nil)
		req.Header.Set(HeaderSimUser, "ana@example.com")
		req.Header.Set(HeaderSimPermissions, "deploys.read")
		rr := httptest.NewRecorder()
		h.srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: status = %d, want 405", method, rr.Code)
		}
	}
	if h.reader.reads != 0 {
		t.Fatal("a non-GET request read the table")
	}
}

func TestBlockedListsFromTheStageTable(t *testing.T) {
	t.Parallel()
	h := newHarness(t, readers)

	rr := h.get(t, "/v1/stages/prod/blocked", "ana@example.com", "deploys.read")

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
	}
	var got struct {
		SchemaVersion int               `json:"schemaVersion"`
		Blocked       []json.RawMessage `json:"blocked"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 1 || got.Blocked == nil {
		t.Fatalf("unexpected blocked report %s", rr.Body)
	}
}

func TestReadOnlyDynamoDBRefusesEveryWrite(t *testing.T) {
	t.Parallel()
	ro := ReadOnlyDynamoDB{}
	ctx := t.Context()
	_, e1 := ro.PutItem(ctx, &dynamodb.PutItemInput{})
	_, e2 := ro.UpdateItem(ctx, &dynamodb.UpdateItemInput{})
	_, e3 := ro.DeleteItem(ctx, &dynamodb.DeleteItemInput{})
	_, e4 := ro.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{})
	for i, err := range []error{e1, e2, e3, e4} {
		if !errors.Is(err, ErrReadOnly) {
			t.Fatalf("write %d: err = %v, want ErrReadOnly", i, err)
		}
	}
}

func (h *harness) onlyAudit(t *testing.T) AuditRecord {
	t.Helper()
	h.audit.mu.Lock()
	defer h.audit.mu.Unlock()
	if len(h.audit.recs) != 1 {
		t.Fatalf("got %d audit records, want 1", len(h.audit.recs))
	}
	return h.audit.recs[0]
}
