package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

func (p *proxy) startRoute(ctx context.Context, s *session, sessionID string, id json.RawMessage, wire []byte, input routeInput) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	route := &routing{sessionID: sessionID, id: id, wire: wire, prompt: input.Prompt, cancel: cancel}
	s.route = route
	go func() {
		selected, err := p.classify(ctx, input)
		p.deliver(ctx, routeResult{route: route, decision: selected, err: err})
	}()
	context.AfterFunc(ctx, func() {
		if ctx.Err() == context.DeadlineExceeded {
			p.deliver(p.ctx, routeResult{route: route, timeout: true})
		}
	})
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
	if s == nil || s.route != route {
		return nil
	}
	if result.timeout || result.err != nil {
		if result.timeout {
			p.log.Printf("routing timed out; forwarding with the adapter's current settings")
		} else {
			p.log.Printf("classification failed (%v); forwarding without changing settings", result.err)
		}
		return p.dispatch(route)
	}
	if !s.idle() {
		return p.dispatch(route)
	}
	model := s.option("model", "model")
	if !model.allows(result.decision.Model) {
		p.log.Print("classifier selected an unavailable model; forwarding without changing settings")
		return p.dispatch(route)
	}

	route.decision = result.decision
	if model.current() != route.decision.Model {
		return p.setOption(route, model.id(), route.decision.Model, "model")
	}
	return p.setEffort(route, s)
}

func (p *proxy) setEffort(route *routing, s *session) error {
	effort := s.option("thought_level", "reasoning_effort")
	if effort.allows(route.decision.Effort) && effort.current() != route.decision.Effort {
		return p.setOption(route, effort.id(), route.decision.Effort, "effort")
	}
	return p.dispatch(route)
}

func (p *proxy) setOption(route *routing, configID, value, stage string) error {
	p.sequence++
	id := fmt.Sprintf("%s%d", p.internalPrefix, p.sequence)
	key := string(mustJSON(id))
	p.internal[key] = pending{sessionID: route.sessionID, route: route, owner: p.sessions[route.sessionID], stage: stage}
	p.sessions[route.sessionID].pendingConfigID = key
	params := map[string]any{"sessionId": route.sessionID, "configId": configID, "value": value}
	if p.protocol == 2 {
		params["type"] = "id"
	}
	return send(p.adapter, map[string]any{"id": id, "method": "session/set_config_option", "params": params})
}

func (p *proxy) onConfig(request pending, message rpc) error {
	route := request.route
	s := p.sessions[request.sessionID]
	if s == nil || s != request.owner {
		return nil
	}
	s.pendingConfigID = ""
	active := route != nil && s.route == route
	var response sessionResponse
	if len(message.Error) != 0 || json.Unmarshal(message.Result, &response) != nil || len(response.Options) == 0 {
		if !active {
			return nil
		}
		p.log.Printf("adapter did not confirm the requested %s; forwarding with its current settings", request.stage)
		return p.dispatch(route)
	}
	s.update(response.Options)
	// Some adapters already publish the config update before replying.
	if !bytes.Equal(s.reportedOptions, response.Options) {
		if err := p.sendSessionUpdate(request.sessionID, map[string]any{
			"sessionUpdate": "config_option_update", "configOptions": response.Options,
		}); err != nil {
			return err
		}
		s.reportedOptions = response.Options
	}
	if !active {
		return nil
	}
	if request.stage == "model" && s.option("model", "model").current() == route.decision.Model {
		return p.setEffort(route, s)
	}
	return p.dispatch(route)
}

func (p *proxy) dispatch(route *routing) error {
	s := p.sessions[route.sessionID]
	p.clearRoute(s)
	p.markPrompt(s, route.prompt)
	p.requests[string(route.id)] = pending{method: "session/prompt", sessionID: route.sessionID}
	return writeLine(p.adapter, route.wire)
}

func (p *proxy) modelLabel(s *session) string {
	model := s.option("model", "model").current()
	if model == "" {
		return ""
	}
	effort := s.option("thought_level", "reasoning_effort").current()
	p.log.Printf("route uses model=%q effort=%q", model, effort)
	title := "CodexP · Model: " + model
	if effort != "" {
		title += " · Reasoning: " + effort
	}
	return title
}

func (p *proxy) reportModel(sessionID string, s *session) error {
	title := s.modelLabel
	if title == "" {
		return nil
	}
	s.modelLabel = ""
	// Emit the label only once the adapter starts the reply.
	update := map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]string{"type": "text", "text": title + "\n\n"},
	}
	if p.protocol == 2 {
		p.sequence++
		update["messageId"] = fmt.Sprintf("%s%d", p.internalPrefix, p.sequence)
	}
	return p.sendSessionUpdate(sessionID, update)
}

func (p *proxy) sendSessionUpdate(sessionID string, update map[string]any) error {
	return send(p.editor, map[string]any{
		"method": "session/update",
		"params": map[string]any{"sessionId": sessionID, "update": update},
	})
}

func (p *proxy) markPrompt(s *session, prompt string) {
	if s.readyForRouting(prompt) {
		s.modelLabel = p.modelLabel(s)
	}
	s.active++
	if p.protocol == 2 {
		s.running = true
	}
	if p.history == 0 || !isRoutableText(prompt) {
		return
	}
	if len(s.history) == p.history {
		copy(s.history, s.history[1:])
		s.history = s.history[:p.history-1]
	}
	s.history = append(s.history, clip(prompt, 2000))
}

func (p *proxy) clearRoute(s *session) {
	s.route.cancel()
	id := s.pendingConfigID
	if request, ok := p.internal[id]; ok {
		// The adapter can still confirm this write after the prompt is released.
		request.route = nil
		p.internal[id] = request
	}
	s.route = nil
}

func (p *proxy) cancelPrompt(s *session, requestID json.RawMessage) error {
	id := s.route.id
	p.clearRoute(s)
	var err error
	if p.protocol == 1 {
		err = send(p.editor, map[string]any{"id": id, "result": map[string]any{"stopReason": "cancelled"}})
	} else {
		err = p.replyError(id, -32800, "Prompt cancelled before dispatch")
	}
	if err != nil || len(requestID) == 0 {
		return err
	}
	return send(p.editor, map[string]any{"id": requestID, "result": map[string]any{}})
}

func (p *proxy) replyError(id json.RawMessage, code int, message string) error {
	return send(p.editor, map[string]any{"id": id, "error": map[string]any{"code": code, "message": message}})
}

// String IDs are encoded with json.Marshal so internal and adapter responses share the same map key.
func mustJSON(id string) []byte {
	encoded, _ := json.Marshal(id)
	return encoded
}
