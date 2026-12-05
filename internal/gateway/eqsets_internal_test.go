package gateway

import "testing"

func TestSetNameRefusesDotNames(t *testing.T) {
	for _, n := range []string{".", "..", " .. "} {
		if _, err := setName(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if _, err := setName("v1.2"); err != nil {
		t.Errorf("a dot inside a name is fine: %v", err)
	}
}
