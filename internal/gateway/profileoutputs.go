package gateway

import (
	"net/http"
)

// getProfileOutputs answers which of the unit's eight outputs a profile's filter drives (the channels that are not
// silent), for the Library's inventory: {"name", "outputs": [2, 3]}. The filter is read through the profile's export
// once and kept until a profile operation changes that name (cachedProfileFIR), so the inventory asks freely.
// Refused during a blind test, which hides the profiles.
func (g *Gateway) getProfileOutputs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if err := g.requireProfile(name, false); err != nil {
		fail(w, err)
		return
	}
	f, err := g.cachedProfileFIR(r.Context(), name, false)
	if err != nil {
		fail(w, err)
		return
	}
	outs := []int{}
	for ch, taps := range f.Channels {
		if !silentTaps(taps) {
			outs = append(outs, ch)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "outputs": outs})
}
