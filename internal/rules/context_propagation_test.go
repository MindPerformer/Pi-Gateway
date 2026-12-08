package rules

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Exercise interpreter boundaries directly: Apply's initial cancellation check
// must not be the only point that observes a caller's cancellation.
func TestRuntimeBoundariesObserveExplicitContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := &evaluation{body: map[string]any{"unchanged": true}, vars: map[string]any{}}
	condition := &compiledCondition{raw: Condition{Op: "always"}}
	action := compiledAction{raw: Action{Type: "let", Params: map[string]any{"name": "changed", "value": true}}}
	checks := map[string]func() error{
		"computed expression": func() error {
			_, _, err := state.compute(ctx, map[string]any{"op": "array", "args": []any{}})
			return err
		},
		"nested expression": func() error { _, err := state.requiredExpression(ctx, expr("array", true)); return err },
		"condition":         func() error { _, err := condition.matches(ctx, state); return err },
		"action":            func() error { _, err := action.execute(ctx, state); return err },
		"flow steps":        func() error { _, err := state.runSteps(ctx, []compiledAction{action}); return err },
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			if err := check(); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation not propagated: %v", err)
			}
		})
	}
	assertJSON(t, state.body, map[string]any{"unchanged": true})
	if len(state.vars) != 0 {
		t.Fatal("canceled runtime mutated variables")
	}
}

func TestRuleConditionCancellationRetainsCause(t *testing.T) {
	for _, onError := range []string{OnErrorAbort, OnErrorSkipRule} {
		t.Run(onError, func(t *testing.T) {
			definition := rule("canceled-condition")
			definition.OnError = onError
			engine := compileTest(t, definition)
			input := &Input{Body: map[string]any{}}
			state, err := newPhaseEvaluation(PhaseRequest, input)
			if err != nil {
				t.Fatal(err)
			}
			run := &phaseExecution{input: input, phase: PhaseRequest, state: state, collector: newTraceCollector(input)}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			// Enter at the per-rule boundary to model cancellation after Apply's
			// outer context check and before the condition finishes evaluating.
			_, err = run.applyRule(ctx, engine.phases[PhaseRequest][0])
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("condition cancellation was hidden or skipped: %v", err)
			}
		})
	}
}

func TestRuleFailureIsNotHiddenByConcurrentCancellation(t *testing.T) {
	for _, onError := range []string{OnErrorAbort, OnErrorSkipRule} {
		t.Run(onError, func(t *testing.T) {
			definition := rule("failed-policy")
			definition.OnError = onError
			engine := compileTest(t, definition)
			input := &Input{Body: map[string]any{}}
			state, err := newPhaseEvaluation(PhaseRequest, input)
			if err != nil {
				t.Fatal(err)
			}
			phase := &phaseExecution{input: input, phase: PhaseRequest, state: state, collector: newTraceCollector(input)}
			compiled := engine.phases[PhaseRequest][0]
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			failure := errors.New("policy evaluation failed")
			action := &ruleExecution{phase: phase, rule: compiled, pending: newTraceCollector(input), actionErr: failure, errorPath: "/0/actions/0"}
			for name, err := range map[string]error{
				"condition": phase.matchFailure(ctx, compiled, time.Now(), failure),
				"action":    action.rollback(ctx),
			} {
				if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), failure.Error()) {
					t.Fatalf("%s failure became a client cancellation: %v", name, err)
				}
			}
		})
	}
}
