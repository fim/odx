package gateway

import (
	"fmt"
	"testing"

	"github.com/fim/odx/internal/measure"
)

func TestDistCacheKeepsTheMostRecentlyUsed(t *testing.T) {
	var c distCache
	ins := map[string]*measure.DistortionInput{}
	for i := 0; i <= distCacheSize; i++ {
		id := fmt.Sprint(i)
		ins[id] = &measure.DistortionInput{}
		c.put(id, ins[id])
		if i == distCacheSize-1 && c.get("0") != ins["0"] { // using 0 makes 1 the oldest
			t.Fatal("0 missing before the cache is full")
		}
	}
	if c.get("1") != nil || c.get("0") != ins["0"] || c.get(fmt.Sprint(distCacheSize)) == nil {
		t.Fatalf("after %d puts: ids %v", distCacheSize+1, c.ids)
	}
	c.drop("0")
	if c.get("0") != nil || len(c.ids) != distCacheSize-1 {
		t.Fatalf("after drop: ids %v", c.ids)
	}
}
