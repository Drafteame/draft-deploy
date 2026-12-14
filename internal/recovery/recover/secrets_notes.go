package recover

import (
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
)

// secretsNotes are the warnings for what an operation did to the Secrets Manager secret of its service: neither rollback
// nor revert changes the secret (the previous release may even need the keys the next one added), so the operator is told
// what stays and the command that puts it back. Only key names and secret versions appear, never values.
func secretsNotes(op model.Op, steps []model.Step) []string {
	var out []string
	for _, s := range steps {
		if s.Kind != model.StepSyncSecrets || s.Status != model.StepConfirmed || op.SecretsSyncName == "" {
			continue
		}
		res, _ := secretsync.ParseResult(s.Result)
		out = append(out, secretsync.StayWarning(op.SecretsSyncName, res))
		break
	}
	if keys := secretsync.DecodeKeys(op.SecretsDeletedKeys); len(keys) > 0 {
		out = append(out, secretsync.DeletedKeysWarning(op.SecretsDeletedFrom, keys, op.SecretsPrunePreviousVersion, op.SecretsPruneVersion))
	}
	return out
}
