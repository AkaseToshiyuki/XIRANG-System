package bolt

import "go.etcd.io/bbolt"

// The growth decision and the policy that permits it belong to the same write
// transaction. This also permits an administrator to raise a full database's
// budget without any out-of-band configuration or data removal.
func stateFileLimit(tx *bbolt.Tx) (int64, error) {
	policy, err := stateArchivePolicy(tx)
	return policy.LimitBytes, err
}
