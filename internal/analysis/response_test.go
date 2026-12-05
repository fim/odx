package analysis

import "testing"

func TestResponseIsDetailsMagnitude(t *testing.T) {
	h := onePole(16000, 144, 0.99)
	d, err := Detail(h, fs, DetailParams{GateMs: 50, LowHz: 20, HighHz: 20000, Points: 150, SmoothOctaves: 1.0 / 6, Ref: -1})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Response(h, fs, ResponseParams{GateMs: 50, LowHz: 20, HighHz: 20000, Points: 150, SmoothOctaves: 1.0 / 6, Ref: -1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range d.MagDB {
		if r.DB[i] != d.MagDB[i] || r.Freqs[i] != d.Freqs[i] {
			t.Fatalf("point %d: response %v@%v, detail %v@%v", i, r.DB[i], r.Freqs[i], d.MagDB[i], d.Freqs[i])
		}
	}
	if _, err := Response(h, fs, ResponseParams{GateMs: 500, LowHz: 20, HighHz: 20000, Points: 150, Ref: -1}); err == nil {
		t.Fatal("a window past the record was accepted")
	}
}
