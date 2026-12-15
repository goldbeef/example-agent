package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestPlan(t *testing.T) {
	var shown [][]PlanStep
	p := &Planner{OnUpdate: func(s []PlanStep) { shown = append(shown, s) }}
	update := func(steps ...PlanStep) (string, error) {
		raw, _ := json.Marshal(map[string]any{"steps": steps})
		return p.Tool().Run(context.Background(), raw)
	}

	out, err := update(PlanStep{"read code", "done"}, PlanStep{"fix bug", "in_progress"}, PlanStep{"run tests", "pending"})
	if err != nil || !strings.HasPrefix(out, "plan updated: 1/3 done. Next: fix bug.") {
		t.Errorf("out=%q err=%v", out, err)
	}
	if len(p.Steps) != 3 || len(shown) != 1 {
		t.Errorf("plan not stored/shown: %v, %d updates", p.Steps, len(shown))
	}
	if out, _ := update(PlanStep{"read code", "done"}, PlanStep{"fix bug", "done"}); out != "plan updated: all 2 steps done" {
		t.Errorf("all done: %q", out)
	}

	// Invalid plans are rejected and do not replace the current one.
	for _, bad := range [][]PlanStep{
		nil,
		{{"a", "in_progress"}, {"b", "in_progress"}},
		{{"a", "started"}},
		{{" ", "pending"}},
	} {
		if _, err := update(bad...); err == nil {
			t.Errorf("plan %v should be rejected", bad)
		}
	}
	if len(p.Steps) != 2 || len(shown) != 2 {
		t.Errorf("a rejected plan changed state: %v, %d updates", p.Steps, len(shown))
	}
}
