package gateway

import (
	"errors"
	"testing"
	"time"

	"github.com/fim/odx/internal/unit"
)

// Every change to the stored measurements and to the EQ sets moves its store's generation (what the runs' score
// cache holds by); a change that fails or changes nothing does not.
func TestStoreGenerationsMoveWithEveryChange(t *testing.T) {
	ms := newMeasureStore("")
	g0 := ms.generation()
	m := &Measurement{Channel: -1, At: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	if err := ms.put(m); err != nil {
		t.Fatal(err)
	}
	g1 := ms.generation()
	if g1 == g0 {
		t.Fatal("storing a measurement did not move the generation")
	}
	if _, err := ms.update(m.ID, func(m *Measurement) { m.Archived = true }); err != nil {
		t.Fatal(err)
	}
	g2 := ms.generation()
	if g2 == g1 {
		t.Fatal("changing a measurement did not move the generation")
	}
	if _, err := ms.update("nope", func(*Measurement) {}); err == nil || ms.generation() != g2 {
		t.Fatal("a failed change moved the generation")
	}
	if err := ms.remove(m.ID); err != nil {
		t.Fatal(err)
	}
	if ms.generation() == g2 {
		t.Fatal("removing a measurement did not move the generation")
	}

	es := newEQStore("")
	e0 := es.generation()
	if err := es.mutate(func(d *eqFile) error { d.Sets["a"] = []unit.Band{}; return nil }); err != nil {
		t.Fatal(err)
	}
	e1 := es.generation()
	if e1 == e0 {
		t.Fatal("saving a set did not move the generation")
	}
	_ = es.mutate(func(*eqFile) error { return errUnchanged })
	_ = es.mutate(func(*eqFile) error { return errors.New("refused") })
	if es.generation() != e1 {
		t.Fatal("a change that was not made moved the generation")
	}
}
