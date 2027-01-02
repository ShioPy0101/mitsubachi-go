package audioanalysis

import "encoding/json"

// Computation is the Gateway's record of something it worked out itself for a
// request, such as the station search. It is passed on as received, to be
// recorded. It is never a request to a provider: those are ProviderPosts, and
// only they are counted as such.
type Computation = json.RawMessage

// ComputationFailed reports that the Gateway's own computation failed after
// the provider had been asked. Sending the request again would ask the
// provider the same question once more.
func ComputationFailed(f Failure) bool {
	if f.Source != "gateway" || len(f.ProviderPosts) == 0 {
		return false
	}
	for _, computation := range f.Computations {
		var record struct {
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(computation, &record) == nil && record.Outcome == "failed" {
			return true
		}
	}
	return false
}
