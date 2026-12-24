package drover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"filippo.io/age"
	"g5d.dev/runcage/sops"
)

// backupRecipient is the Recipients entry of the operator-held backup key.
// Node names are never empty, so it cannot match a node:key-file entry.
const backupRecipient = ":backup"

// backupInstall carries the new public key from the generating client to the locked command.
const backupInstall = "--install"

func newBackupIdentity(now time.Time) (string, []byte, error) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		return "", nil, err
	}
	r := id.Recipient().String()
	return r, fmt.Appendf(nil, "# created: %s\n# public key: %s\n%s\n", now.Format(time.RFC3339), r, id), nil
}

// installBackupKey records recipient as the backup key, retiring the previous
// one, then rekeys every secret file.
func (st *store) installBackupKey(ctx context.Context, stacks, recipient string) error {
	if _, err := sops.ParseRecipient(recipient); err != nil {
		return fmt.Errorf("backup key: %w", err)
	}
	if old := st.state.Recipients[backupRecipient]; old != recipient {
		recipients := maps.Clone(st.state.Recipients)
		if recipients == nil {
			recipients = map[string]string{}
		}
		recipients[backupRecipient] = recipient
		retired := slices.DeleteFunc(slices.Clone(st.state.Retired), func(r string) bool { return r == recipient })
		if old != "" && !slices.Contains(retired, old) {
			retired = append(retired, old)
		}
		st.state.Recipients, st.state.Retired = recipients, retired
		if err := st.save(st.state.Stacks); err != nil {
			return err
		}
	}
	fmt.Fprintf(output, "backup key %s recorded\n", recipient)
	changed, pending, err := st.rekeyStacks(ctx, stacks)
	if msg := rekeyWarning(changed, pending); msg != "" {
		warnf(output, "%s", msg)
	}
	return err
}
