package aws

// APIErrorCode is an AWS service error code returned by Smithy API errors.
type APIErrorCode string

const (
	ErrNotFound         APIErrorCode = "NotFoundException"
	ErrResourceNotFound APIErrorCode = "ResourceNotFoundException"
	ErrAccessDenied     APIErrorCode = "AccessDeniedException"
	ErrForbidden        APIErrorCode = "ForbiddenException"
	ErrNoSuchEntity     APIErrorCode = "NoSuchEntity"
)
