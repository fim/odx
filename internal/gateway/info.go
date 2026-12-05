package gateway

import "net/http"

// getInfo says where the gateway keeps what it stores and how it is set up, for Library › Manage: the files and
// folders (empty: kept in memory only, lost on restart), the volume and sweep ceilings, whether MCP (/mcp) is
// on, and how many measurements are stored. Read-only; nothing here is secret beyond what
// the same LAN can already read through the rest of the API.
func (g *Gateway) getInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"files": map[string]string{
			"measurements": g.cfg.DataDir,
			"eqSets":       g.cfg.EQSetsPath,
			"groups":       g.cfg.GroupsPath,
			"prefs":        g.cfg.PrefsPath,
			"micCal":       g.cfg.CalDir,
		},
		"maxVolumeDb":  g.cfg.Limits.MaxVolumeDB,
		"maxSweepDb":   g.cfg.MaxSweepDB,
		"mcp":          g.cfg.MCP != nil,
		"setupUrl":     g.cfg.SetupURL,
		"measurements": g.measure.store.count(),
		"writes":       allowedList(g.cfg.Writes),
	})
}
