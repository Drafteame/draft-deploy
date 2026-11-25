// Package fakes holds in-memory fakes of the AWS and GitHub clients declared in
// internal/recovery/awsapi: Lambda, S3, CloudFormation and GitHub. They let the
// recoverable deploy tests run without AWS.
//
// The fakes are deliberately small models of the behavior the recoverable mode
// depends on (RevisionId, versions, aliases, concurrency, conditional S3 writes),
// not complete emulators. Every fake is safe for concurrent use and takes an
// injectable clock instead of reading the wall clock where time is visible.
package fakes
