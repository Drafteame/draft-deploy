package model

import "fmt"

// Sort keys inside one service/stage partition.
const (
	SKState         = "STATE"
	skRequestPrefix = "REQUEST#"
	skOpPrefix      = "OP#"
)

// PartitionKey returns the PK of a service/stage:
// SERVICE#<acct>#<region>#<service>#<stage>. There is no global item.
func PartitionKey(account, region, service, stage string) string {
	return fmt.Sprintf("SERVICE#%s#%s#%s#%s", account, region, service, stage)
}

// RequestSK returns REQUEST#<hash>.
func RequestSK(hash string) string { return skRequestPrefix + hash }

// OpSK returns OP#<id>.
func OpSK(opID string) string { return skOpPrefix + opID }

// FunctionSK returns OP#<id>#FUNCTION#<fn>.
func FunctionSK(opID, fn string) string { return fmt.Sprintf("%s#FUNCTION#%s", OpSK(opID), fn) }

// StepSK returns OP#<id>#STEP#<%012d>. Zero padding makes a Query by the
// "OP#<id>#STEP#" prefix return steps in order.
func StepSK(opID string, n int64) string { return fmt.Sprintf("%s#STEP#%012d", OpSK(opID), n) }

// StepPrefix returns the SK prefix shared by every step of an operation.
func StepPrefix(opID string) string { return OpSK(opID) + "#STEP#" }

// FunctionPrefix returns the SK prefix shared by every function row of an operation.
func FunctionPrefix(opID string) string { return OpSK(opID) + "#FUNCTION#" }
