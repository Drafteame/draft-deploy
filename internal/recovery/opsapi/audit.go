package opsapi

import (
	"context"
	"log/slog"
	"time"
)

// AuditRecord is one decided request: who, what, on which service and stage,
// whether it was allowed and how it ended. Every request that reaches a route,
// allowed or not, produces exactly one.
type AuditRecord struct {
	At        time.Time
	RequestID string
	Subject   string
	Email     string
	Simulated bool
	Action    Action
	Route     string
	Service   string
	Stage     string
	// Allowed is true only when the request was authorized AND served.
	Allowed    bool
	Reason     string
	HTTPStatus int
}

// AuditSink receives the audit records. The target sink publishes actions as
// usertracking audit events (metadata.isInternal); reads only go to logs.
type AuditSink interface {
	Record(ctx context.Context, rec AuditRecord)
}

// SlogAudit writes each record as one structured log line.
type SlogAudit struct {
	Logger *slog.Logger
}

// Record writes rec.
func (a SlogAudit) Record(ctx context.Context, rec AuditRecord) {
	a.Logger.LogAttrs(ctx, slog.LevelInfo, "opsapi.audit",
		slog.Time("at", rec.At),
		slog.String("requestId", rec.RequestID),
		slog.String("subject", rec.Subject),
		slog.String("email", rec.Email),
		slog.Bool("simulated", rec.Simulated),
		slog.String("action", string(rec.Action)),
		slog.String("route", rec.Route),
		slog.String("service", rec.Service),
		slog.String("stage", rec.Stage),
		slog.Bool("allowed", rec.Allowed),
		slog.String("reason", rec.Reason),
		slog.Int("httpStatus", rec.HTTPStatus),
	)
}
