// Package recover implements status, cancel, takeover, resume, rollback, adopt and reauthorize.
//
// K0 only fixes the package and its (still empty) interface; R1-R6 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package recover

// Recoverer is intentionally empty in K0.
type Recoverer any
