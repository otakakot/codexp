package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"
)

var errAdapterClosed = errors.New("ACP adapter closed its output")

type rpc struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type sessionParams struct {
	SessionID string          `json:"sessionId"`
	RequestID json.RawMessage `json:"requestId"`
	Prompt    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"prompt"`
	Update struct {
		Kind    string          `json:"sessionUpdate"`
		State   string          `json:"state"`
		Options json.RawMessage `json:"configOptions"`
	} `json:"update"`
}

type configOption struct {
	ID       string          `json:"id"`
	ConfigID string          `json:"configId"`
	Category string          `json:"category"`
	Type     string          `json:"type"`
	Current  json.RawMessage `json:"currentValue"`
	Options  []struct {
		choice
		Options []choice `json:"options"`
	} `json:"options"`
}

func (o configOption) id() string {
	if o.ConfigID != "" {
		return o.ConfigID
	}
	return o.ID
}

func (o configOption) current() string {
	var current string
	_ = json.Unmarshal(o.Current, &current)
	return current
}

func (o configOption) choices() []choice {
	var values []choice
	for _, entry := range o.Options {
		if entry.Value != "" {
			values = append(values, entry.choice)
		}
		values = append(values, entry.Options...)
	}
	return values
}

func (o configOption) allows(value string) bool {
	for _, entry := range o.choices() {
		if entry.Value != "" && entry.Value == value {
			return true
		}
	}
	return false
}

type session struct {
	options         []configOption
	reportedOptions json.RawMessage
	pendingConfigID string
	modelLabel      string
	history         []string
	active          int
	running         bool
	route           *routing
}

func (s *session) idle() bool {
	return s.active == 0 && !s.running
}

func (s *session) readyForRouting(prompt string) bool {
	return s.idle() && s.pendingConfigID == "" && isRoutableText(prompt)
}

func (s *session) option(category, id string) configOption {
	for _, option := range s.options {
		if option.Type == "select" && (option.Category == category || option.id() == id) {
			return option
		}
	}
	return configOption{}
}

func (s *session) update(raw json.RawMessage) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return
	}
	var options []configOption
	if json.Unmarshal(raw, &options) == nil {
		s.options = options
	}
}

type pending struct {
	method        string
	sessionID     string
	route         *routing
	stage         string
	owner         *session
	resumeRunning bool
}

type routing struct {
	sessionID string
	prompt    string
	id        json.RawMessage
	wire      []byte
	cancel    context.CancelFunc
	decision  decision
}

type routeResult struct {
	route    *routing
	decision decision
	err      error
	timeout  bool
}

type proxy struct {
	editor, adapter io.Writer
	log             *log.Logger
	classify        func(context.Context, routeInput) (decision, error)
	timeout         time.Duration
	history         int
	protocol        int
	ctx             context.Context
	internalPrefix  string
	sequence        uint64
	sessions        map[string]*session
	requests        map[string]pending
	internal        map[string]pending
	results         chan routeResult
}

func newProxy(editor, adapter, diagnostic io.Writer, classify func(context.Context, routeInput) (decision, error), timeout time.Duration, history int) *proxy {
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	return &proxy{
		internalPrefix: fmt.Sprintf("codexp-%x-", nonce),
		editor:         editor, adapter: adapter, log: log.New(diagnostic, "codexp: ", 0),
		classify: classify, timeout: timeout, history: history,
		sessions: make(map[string]*session), requests: make(map[string]pending),
		internal: make(map[string]pending), results: make(chan routeResult),
	}
}

type frame struct {
	data []byte
	err  error
}

func readFrames(ctx context.Context, input io.Reader) <-chan frame {
	frames := make(chan frame)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
		for scanner.Scan() {
			data := bytes.TrimSpace(scanner.Bytes())
			if len(data) == 0 {
				continue
			}
			select {
			case frames <- frame{data: bytes.Clone(data)}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case frames <- frame{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return frames
}

func (p *proxy) run(ctx context.Context, editor, adapter io.Reader) error {
	p.ctx = ctx
	fromEditor, fromAdapter := readFrames(ctx, editor), readFrames(ctx, adapter)
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result := <-p.results:
			err = p.onRoute(result)
		case item, ok := <-fromEditor:
			if !ok {
				return nil
			}
			if item.err != nil {
				return fmt.Errorf("read editor: %w", item.err)
			}
			err = p.fromEditor(ctx, item.data)
		case item, ok := <-fromAdapter:
			if !ok {
				return errAdapterClosed
			}
			if item.err != nil {
				return fmt.Errorf("read adapter: %w", item.err)
			}
			err = p.fromAdapter(item.data)
		}
		if err != nil {
			return err
		}
	}
}

func writeLine(w io.Writer, line []byte) error {
	_, err := w.Write(append(bytes.Clone(line), '\n'))
	return err
}

func send(w io.Writer, fields map[string]any) error {
	fields["jsonrpc"] = "2.0"
	line, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return writeLine(w, line)
}

func (p *proxy) fromEditor(ctx context.Context, line []byte) error {
	var message rpc
	if err := json.Unmarshal(line, &message); err != nil {
		return fmt.Errorf("invalid editor JSON: %w", err)
	}
	if message.Method == "" {
		return writeLine(p.adapter, line)
	}

	var params sessionParams
	_ = json.Unmarshal(message.Params, &params)
	s := p.sessions[params.SessionID]
	switch message.Method {
	case "$/cancel_request":
		for _, candidate := range p.sessions {
			if candidate.route != nil && bytes.Equal(candidate.route.id, params.RequestID) {
				return p.cancelPrompt(candidate, nil)
			}
		}
	case "session/cancel":
		if s != nil && s.route != nil {
			if p.protocol != 2 {
				return p.cancelPrompt(s, message.ID)
			}
			if err := p.cancelPrompt(s, nil); err != nil {
				return err
			}
			return writeLine(p.adapter, line)
		}
	case "session/close", "session/delete":
		if s != nil && s.route != nil {
			if err := p.cancelPrompt(s, nil); err != nil {
				return err
			}
		}
	case "session/set_config_option", "session/set_model", "session/set_mode":
		if s != nil && s.route != nil {
			// Forward the user's setting before releasing the held prompt.
			if err := p.forward(message, params.SessionID, line); err != nil {
				return err
			}
			return p.dispatch(s.route)
		}
	case "session/prompt":
		if s != nil && len(message.ID) != 0 {
			return p.handlePrompt(ctx, s, params, message, line)
		}
	}
	return p.forward(message, params.SessionID, line)
}

func (p *proxy) handlePrompt(ctx context.Context, s *session, params sessionParams, message rpc, line []byte) error {
	if s.route != nil {
		if p.protocol != 2 {
			return p.replyError(message.ID, -32000, "A prompt is already being routed in this session")
		}
		// Release the held prompt first to preserve insertion order.
		if err := p.dispatch(s.route); err != nil {
			return err
		}
	}
	prompt := promptText(params)
	if p.protocol != 0 && s.readyForRouting(prompt) {
		model := s.option("model", "model")
		if models := model.choices(); len(models) > 0 {
			input := routeInput{
				Prompt: prompt, History: append([]string(nil), s.history...),
				CurrentModel: model.current(), Models: models,
			}
			p.startRoute(ctx, s, params.SessionID, message.ID, line, input)
			return nil
		}
	}
	if err := p.forward(message, params.SessionID, line); err != nil {
		return err
	}
	p.markPrompt(s, prompt)
	return nil
}

func (p *proxy) forward(message rpc, sessionID string, line []byte) error {
	if len(message.ID) != 0 {
		switch message.Method {
		case "initialize", "session/new", "session/load", "session/resume", "session/fork", "session/set_config_option",
			"session/set_model", "session/set_mode", "session/prompt", "session/close", "session/delete":
			p.requests[string(message.ID)] = pending{method: message.Method, sessionID: sessionID}
		}
	}
	return writeLine(p.adapter, line)
}

func (p *proxy) fromAdapter(line []byte) error {
	var message rpc
	if err := json.Unmarshal(line, &message); err != nil {
		return fmt.Errorf("invalid adapter JSON: %w", err)
	}
	if message.Method == "session/update" {
		if err := p.observeUpdate(message.Params); err != nil {
			return err
		}
	}
	if message.Method != "" || len(message.ID) == 0 {
		return writeLine(p.editor, line)
	}
	id := string(message.ID)
	if request, ok := p.internal[id]; ok {
		delete(p.internal, id)
		return p.onConfig(request, message)
	}
	if strings.HasPrefix(id, "\""+p.internalPrefix) {
		return nil
	}
	if request, ok := p.requests[id]; ok {
		delete(p.requests, id)
		if err := p.observeResponse(request, message); err != nil {
			return err
		}
	}
	return writeLine(p.editor, line)
}

func (p *proxy) observeUpdate(raw json.RawMessage) error {
	var params sessionParams
	if json.Unmarshal(raw, &params) != nil {
		return nil
	}
	s := p.sessions[params.SessionID]
	if s == nil {
		if p.protocol == 2 && params.Update.Kind == "state_update" {
			for id, request := range p.requests {
				if request.method == "session/resume" && request.sessionID == params.SessionID {
					request.resumeRunning = params.Update.State != "idle"
					p.requests[id] = request
				}
			}
		}
		return nil
	}
	switch params.Update.Kind {
	case "agent_message_chunk", "agent_message":
		return p.reportModel(params.SessionID, s)
	case "config_option_update":
		s.update(params.Update.Options)
		s.reportedOptions = params.Update.Options
	case "state_update":
		if p.protocol == 2 {
			s.running = params.Update.State != "idle"
			if !s.running {
				s.modelLabel = ""
			}
		}
	}
	return nil
}

type sessionResponse struct {
	SessionID string          `json:"sessionId"`
	Version   int             `json:"protocolVersion"`
	Options   json.RawMessage `json:"configOptions"`
}

func (p *proxy) observeResponse(request pending, message rpc) error {
	s := p.sessions[request.sessionID]
	if request.method == "session/prompt" {
		if s == nil {
			return nil
		}
		return p.finishPrompt(request.sessionID, s, message)
	}
	if len(message.Error) != 0 {
		return nil
	}
	if request.method == "session/close" || request.method == "session/delete" {
		if s != nil {
			delete(p.internal, s.pendingConfigID)
		}
		delete(p.sessions, request.sessionID)
		return nil
	}
	var response sessionResponse
	_ = json.Unmarshal(message.Result, &response)
	switch request.method {
	case "initialize":
		if response.Version == 1 || response.Version == 2 {
			p.protocol = response.Version
		}
	case "session/new", "session/load", "session/resume", "session/fork":
		id := response.SessionID
		if id == "" && (request.method == "session/load" || request.method == "session/resume") {
			id = request.sessionID
		}
		if id != "" {
			if p.sessions[id] == nil {
				p.sessions[id] = &session{running: request.resumeRunning}
			}
			p.sessions[id].update(response.Options)
		}
	case "session/set_config_option", "session/set_model", "session/set_mode":
		if s != nil && len(response.Options) > 0 {
			s.update(response.Options)
			s.reportedOptions = response.Options
			// A newer user setting supersedes the outstanding automatic write.
			if s.pendingConfigID != "" && s.route == nil {
				delete(p.internal, s.pendingConfigID)
				s.pendingConfigID = ""
			}
		}
	}
	return nil
}

func (p *proxy) finishPrompt(sessionID string, s *session, message rpc) error {
	if p.protocol == 1 {
		var result struct {
			StopReason string `json:"stopReason"`
		}
		if len(message.Error) == 0 && json.Unmarshal(message.Result, &result) == nil && result.StopReason != "cancelled" {
			if err := p.reportModel(sessionID, s); err != nil {
				return err
			}
		}
		s.modelLabel = ""
	}
	if s.active > 0 {
		s.active--
	}
	if p.protocol == 2 && len(message.Error) != 0 && s.active == 0 {
		s.running = false
		s.modelLabel = ""
	}
	return nil
}

func promptText(params sessionParams) string {
	var text strings.Builder
	for _, part := range params.Prompt {
		if part.Type == "text" && text.Len() < 12000 {
			remaining := 12000 - text.Len()
			if text.Len() > 0 {
				text.WriteByte('\n')
				remaining--
			}
			text.WriteString(clip(part.Text, remaining))
		}
	}
	return strings.TrimSpace(text.String())
}

func isRoutableText(prompt string) bool {
	return prompt != "" && !strings.HasPrefix(prompt, "/")
}

func clip(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && value[limit]&0xc0 == 0x80 {
		limit--
	}
	return value[:limit]
}
