package proxy

import "encoding/json"

func observeText(s *session, raw json.RawMessage) {
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var blocks []block
	if len(raw) > 0 && raw[0] == '[' {
		if json.Unmarshal(raw, &blocks) != nil {
			return
		}
	} else {
		var chunk block
		if json.Unmarshal(raw, &chunk) != nil {
			return
		}
		blocks = []block{chunk}
	}
	for _, b := range blocks {
		if b.Type == "text" {
			s.ObserveAssistant(b.Text)
		}
	}
}

func (p *proxy) limitContextWindow(params sessionParams, line []byte) []byte {
	s := p.sessions[params.SessionID]
	if s == nil || params.Update.Size == nil {
		return line
	}
	limit := p.policy.ContextWindow(p.level, p.available(s))
	if limit == 0 || *params.Update.Size <= limit {
		return line
	}
	// Patch only the capacity. ACP extensions and token counts are preserved.
	var message, envelope, update map[string]json.RawMessage
	if json.Unmarshal(line, &message) != nil || json.Unmarshal(message["params"], &envelope) != nil || json.Unmarshal(envelope["update"], &update) != nil {
		return line
	}
	update["size"], _ = json.Marshal(limit)
	envelope["update"], _ = json.Marshal(update)
	message["params"], _ = json.Marshal(envelope)
	result, _ := json.Marshal(message)
	return result
}
