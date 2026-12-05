package gateway

import (
	"testing"

	"github.com/fim/odx/internal/media"
)

// A session ending drops only the track it decoded or took over, never a newer session's.
func TestDropTrackDropsOnlyItsOwnTrack(t *testing.T) {
	g := &Gateway{}
	g.play.track = &decodedTrack{path: "b.flac", audio: &media.Audio{}, owner: "new"}
	g.dropTrack("old")
	if g.play.track == nil {
		t.Fatal("an older session dropped a newer session's track")
	}
	g.dropTrack("new")
	if g.play.track != nil {
		t.Fatal("the owner's end left its track")
	}
}
