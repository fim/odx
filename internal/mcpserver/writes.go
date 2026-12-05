package mcpserver

import "github.com/fim/odx/internal/writes"

// toolClasses gives every write tool the classes of the gateway route it calls (internal/gateway/writes.go), or 0
// when it writes only the gateway's own files. In Full mode a tool is registered only when the gateway allows all its
// classes (WithWrites): the gateway would refuse it anyway, and a tool that can only fail misleads an AI client.
// odx_play and odx_live_start need more by what they are asked (a test signal is measure, a Master level): the
// gateway refuses those calls with its reason.
var toolClasses = map[string]writes.Set{
	"odx_volume_set":  writes.Only(writes.Level),
	"odx_volume_step": writes.Only(writes.Level),
	"odx_mute_set":    writes.Only(writes.Level),
	"odx_source_set":  writes.Only(writes.Level),

	"odx_play":           writes.Only(writes.Stream),
	"odx_play_stop":      writes.Only(writes.Stream),
	"odx_stream_control": writes.Only(writes.Stream),

	"odx_eq_set":         writes.Only(writes.Tone),
	"odx_eq_clear":       writes.Only(writes.Tone),
	"odx_eq_sets_use":    writes.Only(writes.Tone),
	"odx_eq_off":         writes.Only(writes.Tone),
	"odx_eq_on":          writes.Only(writes.Tone),
	"odx_undo":           writes.Only(writes.Tone),
	"odx_trim_set":       writes.Only(writes.Tone),
	"odx_polarity_set":   writes.Only(writes.Tone),
	"odx_delay_set":      writes.Only(writes.Tone),
	"odx_roomeq_apply":   writes.Only(writes.Tone),
	"odx_import_eq_text": writes.Only(writes.Tone),

	"odx_profile_use":       writes.Only(writes.Profile),
	"odx_profile_bypass":    writes.Only(writes.Profile),
	"odx_profile_rename":    writes.Only(writes.Profile),
	"odx_profile_duplicate": writes.Only(writes.Profile),
	"odx_profile_delete":    writes.Only(writes.Profile),
	"odx_profile_import":    writes.Only(writes.Profile),
	"odx_correct_install":   writes.Only(writes.Profile),
	"odx_import_fir":        writes.Only(writes.Profile),

	"odx_setup_mode":     writes.Only(writes.Measure),
	"odx_measure_sweep":  writes.Only(writes.Measure, writes.Level),
	"odx_measure_stop":   writes.Only(writes.Measure),
	"odx_measure_auto":   writes.Only(writes.Measure, writes.Stream, writes.Level),
	"odx_validate_now":   writes.Only(writes.Measure, writes.Stream, writes.Level),
	"odx_live_start":     writes.Only(writes.Measure),
	"odx_live_stop":      writes.Only(writes.Measure),
	"odx_compare_create": writes.Only(writes.Measure),
	"odx_compare_select": writes.Only(writes.Measure),
	"odx_compare_trim":   writes.Only(writes.Measure),

	// The gateway's own files: measurements, groups, sets, calibrations, prefs, comparisons' records.
	"odx_compare_rate":         0,
	"odx_compare_abx_start":    0,
	"odx_compare_answer":       0,
	"odx_compare_end":          0,
	"odx_compare_abandon":      0,
	"odx_measure_group_rename": 0,
	"odx_measure_delete":       0,
	"odx_measure_rename":       0,
	"odx_measure_archive":      0,
	"odx_measure_recording":    0,
	"odx_import_measurement":   0,
	"odx_mic_cal_add":          0,
	"odx_mic_cal_remove":       0,
	"odx_favourite_set":        0,
	"odx_note_add":             0,
	"odx_note_edit":            0,
	"odx_note_delete":          0,
	"odx_notes_orphans_clear":  0,
	"odx_notes_orphan_restore": 0,
	"odx_source_rename":        0,
	"odx_eq_sets_save":         0,
	"odx_eq_sets_rename":       0,
	"odx_eq_sets_forget":       0,
}

// Option adjusts what New and Handler register.
type Option func(*options)

type options struct {
	writes writes.Set
}

// WithWrites tells a Full server which classes of writes the gateway allows (its serve --writes); without it, Full
// offers no tool of any class.
func WithWrites(s writes.Set) Option { return func(o *options) { o.writes = s } }

// offered reports whether a tool is registered in mode with the allowed classes.
func (t toolDef) offered(mode Mode, allowed writes.Set) bool {
	if t.read {
		return true
	}
	if mode != Full {
		return false
	}
	return toolClasses[t.name].Missing(allowed) == 0
}
