// Package dupscan detects content-similar duplicate documents: a sweep streams the live corpus, builds
// one-permutation MinHash signatures over word shingles, proposes candidate pairs through LSH banding,
// verifies them with exact shingle Jaccard and containment, and persists scored pairs with title and
// author signals alongside the review decisions that keep decided pairs from being re-flagged.
package dupscan

import (
	"encoding/json"
	"fmt"

	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// DupScanDedupKey is the active-dedup key of the duplicate-scan task: one full-corpus sweep is live at
// a time, and a second enqueue is skipped while the first still holds the key.
const DupScanDedupKey = "dupscan"

// DetectorFingerprint identifies the tokenizer, shingling, MinHash and LSH parameter set that produced a
// persisted pair; any change to those rules changes the fingerprint recorded with every new observation,
// so pairs scored under different detector versions stay distinguishable in the stored rows.
var DetectorFingerprint = fmt.Sprintf(
	"dupscan-v1:tok=unicode-alnum-lower:shingle=%d:minhash=1perm-%d:lsh=%dx%d",
	shingleSize, minhashRows, lshBands, lshBandSize,
)

// SweepSpec is the single pending task a duplicate sweep enqueues. The task carries an empty payload: a
// sweep scans every live document with extracted text at the threshold the running config holds.
func SweepSpec() task.TaskSpec {
	return task.TaskSpec{
		Type:    types.Task.Type.DupScan,
		Payload: json.RawMessage(`{}`),
	}
}
