package secretsync

import (
	"fmt"
	"strings"
)

// StayWarning is the line of the report when a deploy that synced a secret does not complete: the secret is not
// rolled back. res are the names and versions of the SYNC_SECRETS step.
func StayWarning(name string, res Result) string {
	switch {
	case res.Created:
		return fmt.Sprintf("secret %s was created by the deploy and remains", name)
	case res.PreviousVersion != "" && res.Version != "":
		return fmt.Sprintf("secret %s was updated by the deploy (added %s, modified %s) and is not rolled back. To restore its previous value: %s",
			name, keyList(res.Added), keyList(res.Modified), RestoreCommand(name, res.PreviousVersion, res.Version))
	}
	return fmt.Sprintf("secret %s was synced by the deploy and is not rolled back; list its versions with: aws secretsmanager list-secret-version-ids --secret-id %s", name, name)
}

// RestoreCommand is the command that moves AWSCURRENT of a secret back to a previous version. It is a manual
// step: nothing runs it.
func RestoreCommand(name, previous, current string) string {
	return fmt.Sprintf("aws secretsmanager update-secret-version-stage --secret-id %s --version-stage AWSCURRENT --move-to-version-id %s --remove-from-version-id %s", name, previous, current)
}

func keyList(keys []string) string {
	if len(keys) == 0 {
		return "no keys"
	}
	return strings.Join(keys, ", ")
}

// DeletedKeysWarning is the line of rollback and revert for a deploy that deleted keys from a secret once it completed:
// the previous aliases do not read them, but nothing puts them back. previous and current are the secret versions around
// the deletion (empty when the OP did not record them).
func DeletedKeysWarning(name string, keys []string, previous, current string) string {
	msg := fmt.Sprintf("the deploy deleted key(s) %s from secret %s after it completed and they are not restored", keyList(keys), name)
	if previous != "" && current != "" {
		return msg + ". To restore them: " + RestoreCommand(name, previous, current)
	}
	return msg + fmt.Sprintf("; list the versions of the secret with: aws secretsmanager list-secret-version-ids --secret-id %s", name)
}
