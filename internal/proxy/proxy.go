package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/otakakot/codexp/internal/classifier"
	"github.com/otakakot/codexp/internal/health"
	"github.com/otakakot/codexp/internal/policy"
	routestate "github.com/otakakot/codexp/internal/session"
)

var errAdapterClosed = errors.New("ACP adapter closed its output")

// Run parses the CLI arguments and proxies ACP messages between the client and adapter.
func Run(ctx context.Context, args []string, input io.Reader, output, diagnostic io.Writer) error {
	flags := flag.NewFlagSet("codexp", flag.ContinueOnError)
	flags.SetOutput(diagnostic)
	adapter := flags.String("adapter", "codex-acp", "ACP adapter executable")
	codex := flags.String("codex", "codex", "Codex CLI executable for classification and review")
	model := flags.String("classifier-model", "", "classification model (default: Codex's native default)")
	timeout := flags.Duration("timeout", 20*time.Second, "maximum time for an automatic route")
	history := flags.Int("history", 3, "number of recent turns to include (0–8)")
	policyPath := flags.String("policy", "", "JSON routing policy")
	level := flags.String("effort", "standard", "Fusion effort level (standard, high, max)")
	workflowTimeout := flags.Duration("workflow-timeout", 2*time.Minute, "maximum time for draft and review")
	flags.Usage = func() {
		fmt.Fprintln(diagnostic, "Usage: codexp [flags] [-- adapter arguments...]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *timeout <= 0 || *history < 0 || *history > 8 {
		return errors.New("timeout must be positive and history must be between 0 and 8")
	}
	if !slices.Contains([]string{"standard", "high", "max"}, *level) || *workflowTimeout <= 0 {
		return errors.New("effort must be standard, high, or max and workflow-timeout must be positive")
	}
	routingPolicy, err := policy.Load(*policyPath)
	if err != nil {
		return fmt.Errorf("load routing policy: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	child := exec.CommandContext(ctx, *adapter, flags.Args()...)
	child.Env = classifier.SubscriptionEnv(os.Environ())
	child.Stderr = diagnostic
	toChild, err := child.StdinPipe()
	if err != nil {
		return err
	}
	fromChild, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return fmt.Errorf("start ACP adapter: %w", err)
	}

	p := newProxy(output, toChild, diagnostic, classifier.Client{Executable: *codex, Model: *model}.Choose, *timeout, *history)
	p.policy = routingPolicy
	p.level = *level
	p.classifierModel = *model
	p.workflowTimeout = *workflowTimeout
	p.call = newRoleCaller(*codex)
	err = p.run(ctx, input, fromChild)
	cancel()
	waitErr := child.Wait()
	if errors.Is(err, errAdapterClosed) && waitErr != nil {
		return fmt.Errorf("ACP adapter stopped: %w", waitErr)
	}
	return err
}

type rpc struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type sessionParams struct {
	IdempotencyKey json.RawMessage `json:"idempotencyKey"`
	SessionID      string          `json:"sessionId"`
	RequestID      json.RawMessage `json:"requestId"`
	Prompt         []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"prompt"`
	Update struct {
		Kind       string          `json:"sessionUpdate"`
		State      string          `json:"state"`
		Status     string          `json:"status"`
		StopReason string          `json:"stopReason"`
		Error      json.RawMessage `json:"error"`
		Options    json.RawMessage `json:"configOptions"`
		Title      string          `json:"title"`
		Content    json.RawMessage `json:"content"`
		Used       json.RawMessage `json:"used"`
		Size       *int            `json:"size"`
	} `json:"update"`
}

type configOption struct {
	ID       string          `json:"id"`
	ConfigID string          `json:"configId"`
	Category string          `json:"category"`
	Type     string          `json:"type"`
	Current  json.RawMessage `json:"currentValue"`
	Options  []struct {
		classifier.Choice
		Options []classifier.Choice `json:"options"`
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

func (o configOption) choices() []classifier.Choice {
	var values []classifier.Choice
	for _, entry := range o.Options {
		if entry.Value != "" {
			values = append(values, entry.Choice)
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
	routestate.State
	active    int
	trackTurn bool
	running   bool
	route     *routing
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
		s.ObserveRoot(s.option("model", "model").current())
	}
}

type pending struct {
	method        string
	sessionID     string
	route         *routing
	stage         string
	owner         *session
	resumeRunning bool
	model         string
}

type routing struct {
	sessionID  string
	prompt     string
	id         json.RawMessage
	wire       []byte
	cancel     context.CancelFunc
	decision   classifier.Decision
	classified bool
	fullText   bool
	plan       policy.Plan
	context    context.Context
	phase      int
}

type routeResult struct {
	route    *routing
	decision classifier.Decision
	err      error
	timeout  bool
	phase    int
	reviewed bool
	advice   string
}

type proxy struct {
	editor, adapter io.Writer
	log             *log.Logger
	classify        func(context.Context, classifier.Input) (classifier.Decision, error)
	timeout         time.Duration
	history         int
	policy          policy.Policy
	level           string
	classifierModel string
	workflowTimeout time.Duration
	call            roleCaller
	health          health.Monitor
	protocol        int
	internalPrefix  string
	sequence        uint64
	sessions        map[string]*session
	requests        map[string]pending
	internal        map[string]pending
	results         chan routeResult
}

func newProxy(editor, adapter, diagnostic io.Writer, classify func(context.Context, classifier.Input) (classifier.Decision, error), timeout time.Duration, history int) *proxy {
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	return &proxy{
		internalPrefix: fmt.Sprintf("codexp-%x-", nonce),
		editor:         editor, adapter: adapter, log: log.New(diagnostic, "codexp: ", 0),
		classify: classify, timeout: timeout, history: history, policy: policy.Default(), level: "standard", workflowTimeout: 2 * time.Minute,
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
			return p.dispatchCurrent(s.route)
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
		if err := p.dispatchCurrent(s.route); err != nil {
			return err
		}
	}
	prompt := promptText(params)
	if p.protocol != 0 && s.readyForRouting(prompt) {
		model := s.option("model", "model")
		if models := model.choices(); len(models) > 0 {
			input := classifier.Input{
				Prompt: prompt, History: s.Recent(),
				CurrentModel: model.current(), Models: p.choices(s),
			}
			if len(input.Models) == 0 {
				return p.replyError(message.ID, -32000, "No healthy model is allowed for this routing level")
			}
			for _, choice := range s.option("thought_level", "reasoning_effort").choices() {
				if choice.Value != "" && !slices.Contains(input.Efforts, choice.Value) {
					input.Efforts = append(input.Efforts, choice.Value)
				}
			}
			p.startRoute(ctx, s, params.SessionID, message.ID, line, input, completeText(params) && (len(params.IdempotencyKey) == 0 || string(params.IdempotencyKey) == "null"))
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
			request := pending{method: message.Method, sessionID: sessionID, owner: p.sessions[sessionID]}
			if message.Method == "session/prompt" && request.owner != nil {
				request.model = request.owner.option("model", "model").current()
			}
			p.requests[string(message.ID)] = request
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
		var params sessionParams
		if json.Unmarshal(message.Params, &params) == nil {
			if params.Update.Kind == "user_message" || params.Update.Kind == "user_message_chunk" {
				line = filterAdviceEcho(line, message.Params)
				if line == nil {
					return nil
				}
			}
			if err := p.observeUpdate(params); err != nil {
				return err
			}
			if params.Update.Kind == "usage_update" {
				line = p.limitContextWindow(params, line)
			}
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

func (p *proxy) observeUpdate(params sessionParams) error {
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
		if s.trackTurn {
			observeText(s, params.Update.Content)
		}
		return p.reportModel(params.SessionID, s)
	case "usage_update":
		var used *int
		if json.Unmarshal(params.Update.Used, &used) == nil && used != nil {
			s.ObserveUsage(*used)
		}
	case "compaction_update":
		if params.Update.Status == "completed" {
			s.Compacted()
		}
	case "tool_call", "tool_call_update":
		if s.trackTurn {
			s.ObserveTool(params.Update.Title)
		}
	case "config_option_update":
		s.update(params.Update.Options)
		s.reportedOptions = params.Update.Options
	case "state_update":
		if p.protocol == 2 {
			if s.running && params.Update.State == "idle" {
				switch params.Update.StopReason {
				case "error":
					if upstreamFailure(params.Update.Error) {
						p.health.Failed(s.option("model", "model").current(), time.Now())
					}
					s.LastActive = time.Time{}
				case "cancelled":
					s.LastActive = time.Time{}
				default:
					s.Complete(time.Now())
				}
			}
			s.running = params.Update.State != "idle"
			if !s.running {
				s.trackTurn = false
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
		if s == nil || s != request.owner {
			return nil
		}
		if upstreamFailure(message.Error) {
			p.health.Failed(request.model, time.Now())
		}
		return p.finishPrompt(request.sessionID, s, message)
	}
	if len(message.Error) != 0 {
		return nil
	}
	if request.method == "session/close" || request.method == "session/delete" {
		if s != nil {
			if s.route != nil {
				if err := p.cancelPrompt(s, nil); err != nil {
					return err
				}
			}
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
			s.Complete(time.Now())
			if err := p.reportModel(sessionID, s); err != nil {
				return err
			}
		}
		s.modelLabel = ""
		s.trackTurn = false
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
		p.log.Printf("adapter did not confirm the requested %s", request.stage)
		return p.dispatchCurrent(route)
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
	if request.stage == "effort" && s.option("thought_level", "reasoning_effort").current() == route.decision.Effort {
		return p.configured(route, s)
	}
	return p.dispatchCurrent(route)
}

func (p *proxy) dispatch(route *routing) error {
	return p.sendPrompt(route, route.wire, policy.Plan{})
}

func (p *proxy) sendPrompt(route *routing, wire []byte, actual policy.Plan) error {
	s := p.sessions[route.sessionID]
	if route.classified && actual.Root.Model != "" {
		s.Record(actual, route.decision.Score)
		s.LastActive = time.Time{}
	} else {
		s.LastPlan = policy.Plan{}
	}
	p.clearRoute(s)
	p.markPrompt(s, route.prompt)
	p.requests[string(route.id)] = pending{method: "session/prompt", sessionID: route.sessionID, owner: s, model: s.option("model", "model").current()}
	return writeLine(p.adapter, wire)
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
	s.trackTurn = isRoutableText(prompt)
	if s.trackTurn {
		s.Begin(prompt, p.history)
	}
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
