package tags

import "encoding/json"

// TagMeasureDedupKey is the shared active-dedup key of every standalone measurement sweep: one sweep is
// enough for the whole store, so a scope-less payload collapses onto it. It is declared here because this
// package sits below the curation package that shares it.
const TagMeasureDedupKey = "tagmeasure"

// MeasureDedupKey derives the measurement task's active-dedup key from its payload: a scope names the
// composite batch family the sweep belongs to, so one family's leading sweep never collapses another
// family's batch while same-family sweeps still dedup; a scope-less payload is the standalone sweep and
// keeps the shared key. A payload that cannot be decoded reads as scope-less, matching the handler that
// ignores it.
func MeasureDedupKey(payload json.RawMessage) string {
	var p struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || p.Scope == "" {
		return TagMeasureDedupKey
	}
	return TagMeasureDedupKey + ":" + p.Scope
}
