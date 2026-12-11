package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/otakakot/codexp/internal/classifier"
	"github.com/otakakot/codexp/internal/policy"
)

// The classifier can score excerpts, but a reviewer needs the whole task.
func completeText(params sessionParams) bool {
	size := max(0, len(params.Prompt)-1)
	for _, part := range params.Prompt {
		size += len(part.Text)
		if part.Type != "text" || size > 12000 {
			return false
		}
	}
	return true
}

func (p *proxy) available(s *session) []string {
	var ids []string
	now := time.Now()
	for _, c := range s.option("model", "model").choices() {
		if p.health.Available(c.Value, now) {
			ids = append(ids, c.Value)
		} else {
			p.log.Printf("event=unhealthy_model_skipped model=%q", c.Value)
		}
	}
	return p.policy.Candidates(p.level, ids)
}

func (p *proxy) choices(s *session) []classifier.Choice {
	allowed := p.available(s)
	return slices.DeleteFunc(s.option("model", "model").choices(), func(c classifier.Choice) bool {
		return !slices.Contains(allowed, c.Value)
	})
}

// Only provider/server errors affect availability. Client cancellation, permission
// denials and invalid requests say nothing about the model's health.
func upstreamFailure(raw json.RawMessage) bool {
	var e struct{ Code int }
	return json.Unmarshal(raw, &e) == nil && (e.Code == -32603 || e.Code == 429 || e.Code >= 500 && e.Code <= 599)
}

func (p *proxy) startRoute(ctx context.Context, s *session, sessionID string, id json.RawMessage, wire []byte, input classifier.Input, fullText bool) {
	route := &routing{sessionID: sessionID, id: id, wire: wire, prompt: input.Prompt, context: ctx, fullText: fullText}
	s.route = route
	work, phase := p.deadline(route, p.timeout)
	go func() {
		start := time.Now()
		selected, err := p.classify(work, input)
		p.logUsage("classifier", p.classifierModel, start, selected.Usage, err)
		p.deliver(work, routeResult{route: route, decision: selected, err: err, phase: phase})
	}()
}

// A phase number also invalidates already-queued timeouts when a workflow starts.
func (p *proxy) deadline(route *routing, limit time.Duration) (context.Context, int) {
	if route.cancel != nil {
		route.cancel()
	}
	work, cancel := context.WithTimeout(route.context, limit)
	route.cancel = cancel
	route.phase++
	phase := route.phase
	context.AfterFunc(work, func() {
		if work.Err() == context.DeadlineExceeded {
			p.deliver(route.context, routeResult{route: route, timeout: true, phase: phase})
		}
	})
	return work, phase
}

func (p *proxy) deliver(ctx context.Context, result routeResult) {
	select {
	case p.results <- result:
	case <-ctx.Done():
	}
}

func (p *proxy) onRoute(result routeResult) error {
	route := result.route
	s := p.sessions[route.sessionID]
	if s == nil || s.route != route || result.phase != route.phase {
		return nil
	}
	if !s.idle() {
		return p.dispatchCurrent(route)
	}
	if result.timeout || result.err != nil {
		var failed *roleError
		if errors.As(result.err, &failed) && !errors.Is(result.err, context.Canceled) {
			p.health.Failed(failed.model, time.Now())
			p.log.Printf("role=%s model=%q result=failed", failed.stage, failed.model)
		}
		p.log.Printf("event=routing_fallback rule=%q timeout=%t", route.plan.RuleID, result.timeout)
		if s.pendingConfigID != "" || route.plan.Pattern == policy.Single {
			return p.dispatchCurrent(route)
		}
		return p.fallback(route, s)
	}
	available := p.available(s)
	model := s.option("model", "model").current()
	if result.reviewed {
		if !p.policy.AllowsPlan(p.level, route.plan, available) || model != route.plan.Root.Model ||
			s.option("thought_level", "reasoning_effort").current() != route.plan.Root.Effort {
			return p.fallback(route, s)
		}
		wire, err := withAdvice(route.wire, result.advice)
		if err != nil {
			return p.fallback(route, s)
		}
		return p.sendPrompt(route, wire, route.plan)
	}
	route.decision = result.decision
	plan, ok := classifier.Plan(p.policy, p.level, result.decision, available, model, &s.State, time.Now())
	if !ok {
		return p.fallback(route, s)
	}
	route.classified = true
	if !route.fullText && plan.Pattern != policy.Single {
		plan = policy.Plan{RuleID: plan.RuleID + ".full_context", Pattern: policy.Single, Root: plan.Root}
	}
	return p.configure(route, s, plan)
}

func (p *proxy) configure(route *routing, s *session, plan policy.Plan) error {
	route.plan = plan
	route.decision.Model, route.decision.Effort = plan.Root.Model, plan.Root.Effort
	p.log.Printf("rule=%q level=%s pattern=%s model=%q", plan.RuleID, p.level, plan.Pattern, plan.Root.Model)
	model := s.option("model", "model")
	if model.current() != plan.Root.Model {
		return p.setOption(route, model.id(), plan.Root.Model, "model")
	}
	return p.setEffort(route, s)
}

func (p *proxy) setEffort(route *routing, s *session) error {
	effort := s.option("thought_level", "reasoning_effort")
	if effort.allows(route.plan.Root.Effort) && effort.current() != route.plan.Root.Effort {
		return p.setOption(route, effort.id(), route.plan.Root.Effort, "effort")
	}
	return p.configured(route, s)
}

func (p *proxy) configured(route *routing, s *session) error {
	plan := route.plan
	if !s.idle() || s.option("model", "model").current() != plan.Root.Model {
		return p.dispatchCurrent(route)
	}
	// The adapter may advertise different efforts after switching model.
	route.plan.Root.Effort = s.option("thought_level", "reasoning_effort").current()
	if plan.Pattern == policy.Single {
		if !slices.Contains(p.available(s), plan.Root.Model) {
			return p.fallback(route, s)
		}
		return p.sendPrompt(route, route.wire, route.plan)
	}
	if p.call == nil || !p.policy.AllowsPlan(p.level, plan, p.available(s)) {
		return p.fallback(route, s)
	}
	work, phase := p.deadline(route, p.workflowTimeout)
	plan.Root.Effort = route.plan.Root.Effort
	go func() {
		advice, err := prepareWorkflow(work, plan, route.prompt, p.callRole)
		p.deliver(work, routeResult{route: route, reviewed: true, advice: advice, err: err, phase: phase})
	}()
	return nil
}

func (p *proxy) callRole(ctx context.Context, stage string, role policy.Role, instruction string, schema []byte) ([]byte, classifier.Usage, error) {
	start := time.Now()
	data, usage, err := p.call(ctx, stage, role, instruction, schema)
	if err != nil && ctx.Err() != context.Canceled {
		p.health.Failed(role.Model, time.Now())
	}
	p.logUsage(stage, role.Model, start, usage, err)
	return data, usage, err
}

func (p *proxy) logUsage(stage, model string, start time.Time, usage classifier.Usage, err error) {
	p.log.Printf("role=%s model=%q elapsed_ms=%d success=%t usage_reported=%t input_tokens=%d cached_input_tokens=%d output_tokens=%d",
		stage, model, time.Since(start).Milliseconds(), err == nil, usage.Reported, usage.InputTokens, usage.CachedInputTokens, usage.OutputTokens)
}

func (p *proxy) fallback(route *routing, s *session) error {
	available := p.available(s)
	role, ok := route.decision.RoutingPolicy(p.policy).Fallback(p.level, route.decision.Scores, available)
	if !ok {
		return p.unavailable(route)
	}
	// Before classification succeeds, favor the adapter's current healthy model.
	if current := s.option("model", "model").current(); !route.classified && slices.Contains(available, current) {
		role = policy.Role{Model: current}
	}
	p.deadline(route, p.timeout)
	return p.configure(route, s, policy.Plan{RuleID: "healthy_single", Pattern: policy.Single, Root: role})
}

func (p *proxy) dispatchCurrent(route *routing) error {
	s := p.sessions[route.sessionID]
	if !slices.Contains(p.available(s), s.option("model", "model").current()) {
		return p.unavailable(route)
	}
	return p.dispatch(route)
}

func (p *proxy) unavailable(route *routing) error {
	p.clearRoute(p.sessions[route.sessionID])
	return p.replyError(route.id, -32000, "No confirmed healthy model is allowed for this routing level")
}
