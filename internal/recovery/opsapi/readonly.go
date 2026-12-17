// Package opsapi is a proof of concept of the HTTP API that exposes draft-deploy
// to a web front. It only reads: see docs/api-exposure-design.md. It lives
// under internal/recovery because it only reads the recoverable-mode ledger.
package opsapi

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// ErrReadOnly is returned by every write of ReadOnlyDynamoDB.
var ErrReadOnly = errors.New("opsapi: the state table is read-only in this API")

// DynamoDBReader is the only part of the DynamoDB client the API is given.
// *dynamodb.Client satisfies it.
type DynamoDBReader interface {
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

var (
	_ awsapi.DynamoDB        = ReadOnlyDynamoDB{}
	_ awsapi.DynamoDBScanner = ReadOnlyDynamoDB{}
)

// ReadOnlyDynamoDB adapts a DynamoDBReader to awsapi.DynamoDB, which store.New
// requires. Reads go through; every write fails with ErrReadOnly before any
// call. It is the code half of the read-only guarantee; the IAM role of the API
// (no dynamodb:PutItem/UpdateItem/DeleteItem/TransactWriteItems) is the other.
type ReadOnlyDynamoDB struct {
	R DynamoDBReader
}

// GetItem reads one item.
func (d ReadOnlyDynamoDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return d.R.GetItem(ctx, in, opts...)
}

// Query reads a partition.
func (d ReadOnlyDynamoDB) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return d.R.Query(ctx, in, opts...)
}

// Scan reads the table (status --blocked).
func (d ReadOnlyDynamoDB) Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	return d.R.Scan(ctx, in, opts...)
}

// PutItem always fails with ErrReadOnly.
func (ReadOnlyDynamoDB) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, ErrReadOnly
}

// UpdateItem always fails with ErrReadOnly.
func (ReadOnlyDynamoDB) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return nil, ErrReadOnly
}

// DeleteItem always fails with ErrReadOnly.
func (ReadOnlyDynamoDB) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return nil, ErrReadOnly
}

// TransactWriteItems always fails with ErrReadOnly.
func (ReadOnlyDynamoDB) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, ErrReadOnly
}
