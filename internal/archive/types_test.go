package archive

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPlanUnknownSize(t *testing.T) {
	b, e := json.Marshal(PlanResult{})
	if e != nil || !strings.Contains(string(b), `"estimated_free_bytes":null`) {
		t.Fatalf("unknown size: %s, %v", b, e)
	}
}
