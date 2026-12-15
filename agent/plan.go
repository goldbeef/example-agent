package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// update_plan gives the model a to-do list for longer tasks. The model sends the whole list every
// time (stateless, so it can never drift out of sync); the CLI shows it as a checklist.
// See docs/implementation.md for the design.

// PlanStep is one step of the plan.
type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"` // pending, in_progress or done
}

// Planner keeps the latest plan and reports changes.
type Planner struct {
	Steps []PlanStep
	// OnUpdate is called with the new plan each time the model updates it.
	OnUpdate func(steps []PlanStep)
}

var planStatuses = map[string]bool{"pending": true, "in_progress": true, "done": true}

// Tool returns the update_plan tool.
func (p *Planner) Tool() Tool {
	return Tool{
		Def: tool("update_plan",
			"Write or update the plan for the current task as a list of steps; the user sees it as a checklist. "+
				"Call it before any other tool when the request asks for several separate things (listed steps, or changes to more than one file), even if each is easy. "+
				"Not needed for questions or a single small change. Send the complete list every time. "+
				"Mark a step in_progress before starting it (at most one at a time) and done as soon as it is finished. "+
				"Add or remove steps when you learn more.",
			schema(map[string]any{
				"steps": map[string]any{
					"type":        "array",
					"description": "All steps of the plan, in order",
					"items": schema(map[string]any{
						"step":   str("What to do, in a few words"),
						"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "done"}},
					}, "step", "status"),
				},
			}, "steps")),
		Run: p.update,
	}
}

func (p *Planner) update(_ context.Context, raw json.RawMessage) (string, error) {
	in, err := decode[struct {
		Steps []PlanStep `json:"steps"`
	}](raw)
	if err != nil {
		return "", err
	}
	if len(in.Steps) == 0 {
		return "", errors.New("steps must not be empty")
	}
	done, inProgress := 0, 0
	next := ""
	for i, s := range in.Steps {
		if strings.TrimSpace(s.Step) == "" {
			return "", fmt.Errorf("step %d has no text", i+1)
		}
		if !planStatuses[s.Status] {
			return "", fmt.Errorf("step %d has status %q; use pending, in_progress or done", i+1, s.Status)
		}
		switch s.Status {
		case "done":
			done++
		case "in_progress":
			inProgress++
			next = s.Step
		default:
			if next == "" {
				next = s.Step
			}
		}
	}
	if inProgress > 1 {
		return "", fmt.Errorf("%d steps are in_progress; work on one step at a time", inProgress)
	}

	p.Steps = in.Steps
	if p.OnUpdate != nil {
		p.OnUpdate(p.Steps)
	}
	if done == len(in.Steps) {
		return fmt.Sprintf("plan updated: all %d steps done", done), nil
	}
	return fmt.Sprintf("plan updated: %d/%d done. Next: %s. Keep the plan updated as you work.", done, len(in.Steps), next), nil
}
