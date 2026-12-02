// Package observe reads AWS (read-only) and returns a model.Snapshot.
//
// # Read-only by construction
//
// Observe takes an awsapi.LambdaReader, never awsapi.Lambda or LambdaWriter,
// so this package cannot mutate AWS: there is no writer to call. A test checks
// the signature and that a full observation makes zero write calls.
//
// # Best-effort photo
//
// AWS calls are not atomic. The Snapshot is a best-effort photo: a function can
// change between the reads that make it up (and between functions). Callers
// (L3 drift, X2 verify) must tolerate that; RevisionID and AliasRevID let them
// detect a change by observing again and comparing. No lock is taken.
//
// # Failure model
//
// Reads go alias first, then versions (the alias version must be listed; one
// reread, else ErrAliasVersionNotListed). A NotFound on the alias or on the
// async config triggers a new GetFunction: if the function is gone the whole
// observation fails with ErrFunctionVanished. The async config is read only on
// the alias; a function without alias reports none.
//
// A function that does not exist is information, not an error: its entry has
// Exists=false (L2 reads it as "new"). Any other AWS error (access denied,
// exhausted throttling, 5xx), a cancelled context (wrapped, errors.Is still works) or a pagination loop fails the
// WHOLE observation with a *Error; the Snapshot is then empty, never partial.
//
// # Comparing with the manifest
//
// model.Manifest.Functions[key].Config holds the desired fields. These
// FunctionSnapshot fields are comparable with them, using the same names
// (the json tags of model.PublishedConfig and model.FunctionSnapshot):
//
//	runtime, handler, memoryMb, timeoutSec, layers, env, snapStart, role
//	    (Published: the config of the version the live alias points at)
//	reservedConcurrency, provisionedConcurrency, asyncInvoke, tags
//	    (outside the version)
//
// Only in the Snapshot (observed state, never desired): revisionId,
// aliasName, aliasRevisionId, aliasRouting, versions, codeSha256 (compared
// with ManifestFunction.ZipSHA256, not with a Config field) and exists.
package observe
