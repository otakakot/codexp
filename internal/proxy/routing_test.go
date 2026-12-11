package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/otakakot/codexp/internal/classifier"
	"github.com/otakakot/codexp/internal/policy"
)

const editorPrompt = `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"Find the bug"}]}}`

// Drive the same ACP handlers as the event loop, with deterministic delivery of
// classifier and workflow results so cancellation races need no sleeps.
type routingFixture struct {
	t               *testing.T
	ctx             context.Context
	p               *proxy
	editor, adapter bytes.Buffer
}

func newRoutingFixture(t *testing.T, protocol int, current, effort string) *routingFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &routingFixture{t: t, ctx: ctx}
	choose := func(context.Context, classifier.Input) (classifier.Decision, error) {
		return classifier.Decision{
			Model: "id-a", Effort: "high", Score: .8, Scores: policy.Scores{Debugging: .8},
			Hints: []classifier.ModelHint{{Model: "id-a", Strength: new(0.8)}, {Model: "id-b", Strength: new(0.3)}},
		}, nil
	}
	f.p = newProxy(&f.editor, &f.adapter, io.Discard, choose, time.Minute, 3)
	f.p.level = "high"
	f.fromEditor(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	f.fromAdapter(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":%d}}`, protocol))
	f.fromEditor(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}`)
	f.fromAdapter(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s","configOptions":%s}}`, optionList(current, effort)))
	f.editor.Reset()
	f.adapter.Reset()
	return f
}

func optionList(model, effort string) string {
	return fmt.Sprintf(`[
		{"id":"model","type":"select","currentValue":%q,"options":[{"value":"id-a"},{"value":"id-b"}]},
		{"id":"reasoning_effort","type":"select","currentValue":%q,"options":[{"value":"low"},{"value":"high"}]}
	]`, model, effort)
}

func (f *routingFixture) fromEditor(line string) {
	f.t.Helper()
	if err := f.p.fromEditor(f.ctx, []byte(line)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *routingFixture) fromAdapter(line string) {
	f.t.Helper()
	if err := f.p.fromAdapter([]byte(line)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *routingFixture) receive() routeResult {
	f.t.Helper()
	select {
	case result := <-f.p.results:
		return result
	case <-time.After(5 * time.Second):
		f.t.Fatal("timed out waiting for routing result")
		return routeResult{}
	}
}

func (f *routingFixture) deliver(r routeResult) {
	f.t.Helper()
	if err := f.p.onRoute(r); err != nil {
		f.t.Fatal(err)
	}
}

func (f *routingFixture) confirmOption(id, value, model, effort string) {
	f.t.Helper()
	var request rpc
	if err := json.Unmarshal(f.adapter.Bytes(), &request); err != nil {
		f.t.Fatalf("expected one config request: %v, %s", err, &f.adapter)
	}
	var params struct{ ConfigID, Value string }
	if err := json.Unmarshal(request.Params, &params); err != nil || params.ConfigID != id || params.Value != value || request.Method != "session/set_config_option" {
		f.t.Fatalf("unexpected config write: %s", &f.adapter)
	}
	f.adapter.Reset()
	f.fromAdapter(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"configOptions":%s}}`, request.ID, optionList(model, effort)))
}

func TestACPWorkflowAfterConfirmedOptions(t *testing.T) {
	f := newRoutingFixture(t, 1, "id-b", "low")
	f.p.call = func(_ context.Context, stage string, _ policy.Role, _ string, _ []byte) ([]byte, classifier.Usage, error) {
		if stage == "draft" {
			return []byte(`{"text":"private draft"}`), classifier.Usage{}, nil
		}
		return []byte(`{"score":2}`), classifier.Usage{}, nil
	}
	f.fromEditor(editorPrompt)
	classified := f.receive()
	f.deliver(classified)
	f.confirmOption("model", "id-a", "id-a", "low")
	f.confirmOption("reasoning_effort", "high", "id-a", "high")

	// The old classification deadline may have raced with the final config reply.
	f.deliver(routeResult{route: classified.route, phase: classified.phase, timeout: true})
	if f.adapter.Len() != 0 {
		t.Fatalf("sent prompt before review: %s", &f.adapter)
	}
	reviewed := f.receive()
	f.deliver(reviewed)
	f.deliver(reviewed)
	var request rpc
	if err := json.Unmarshal(f.adapter.Bytes(), &request); err != nil {
		t.Fatalf("expected a single prompt: %v, %s", err, &f.adapter)
	}
	if request.Method != "session/prompt" || string(request.ID) != "3" || !bytes.Contains(request.Params, []byte("private draft")) {
		t.Fatalf("unexpected final request: %s", &f.adapter)
	}
	f.fromAdapter(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"final answer"}}}}`)
	f.fromAdapter(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)
	if strings.Contains(f.editor.String(), "private draft") || strings.Contains(f.editor.String(), f.p.internalPrefix) || !strings.Contains(f.editor.String(), "final answer") {
		t.Fatalf("unexpected client stream: %s", &f.editor)
	}
	s := f.p.sessions["s"]
	if !s.idle() || s.LastActive.IsZero() || s.LastPlan.Pattern != policy.Cascade || s.LastPlan.Root.Model != "id-a" {
		t.Fatalf("completed session did not retain its plan: %+v", s)
	}
}

func TestACPWorkflowFailureDispatchesOriginalOnce(t *testing.T) {
	f := newRoutingFixture(t, 1, "id-a", "high")
	f.p.call = func(context.Context, string, policy.Role, string, []byte) ([]byte, classifier.Usage, error) {
		return nil, classifier.Usage{}, errors.New("unavailable")
	}
	f.fromEditor(editorPrompt)
	f.deliver(f.receive())
	failed := f.receive()
	f.deliver(failed)
	f.deliver(failed)
	if got := f.adapter.String(); got != editorPrompt+"\n" {
		t.Fatalf("fallback changed or replayed the original prompt: %s", got)
	}
	if f.p.health.Available("id-b", time.Now()) || f.p.sessions["s"].LastPlan.Pattern != policy.Single {
		t.Fatal("failed draft model was not excluded from the fallback")
	}
}

func TestACPCancelDuringWorkflowIgnoresLateResult(t *testing.T) {
	f := newRoutingFixture(t, 2, "id-a", "high")
	cancelled := make(chan struct{})
	f.p.call = func(ctx context.Context, _ string, _ policy.Role, _ string, _ []byte) ([]byte, classifier.Usage, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, classifier.Usage{}, ctx.Err()
	}
	f.fromEditor(editorPrompt)
	f.deliver(f.receive())
	route := f.p.sessions["s"].route
	phase := route.phase
	f.fromEditor(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":3}}`)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("review continued after client cancellation")
	}
	f.deliver(routeResult{route: route, phase: phase, reviewed: true, advice: "stale result"})
	var response rpc
	if err := json.Unmarshal(f.editor.Bytes(), &response); err != nil || string(response.ID) != "3" || !bytes.Contains(response.Error, []byte("-32800")) {
		t.Fatalf("unexpected cancellation response: %s", &f.editor)
	}
	if f.adapter.Len() != 0 || f.p.sessions["s"].route != nil || !f.p.sessions["s"].idle() || !f.p.health.Available("id-b", time.Now()) {
		t.Fatal("cancelled review affected the live session or model health")
	}
}

// A late adapter confirmation must update the observed settings, without
// starting a speculative review or dispatching the timed-out prompt again.
func TestACPConfigTimeoutAndLateConfirmation(t *testing.T) {
	f := newRoutingFixture(t, 1, "id-b", "low")
	f.fromEditor(editorPrompt)
	classified := f.receive()
	f.deliver(classified)
	var write rpc
	if err := json.Unmarshal(f.adapter.Bytes(), &write); err != nil || write.Method != "session/set_config_option" {
		t.Fatalf("missing config write: %s", &f.adapter)
	}
	f.adapter.Reset()
	timeout := routeResult{route: classified.route, phase: classified.phase, timeout: true}
	f.deliver(timeout)
	if f.adapter.String() != editorPrompt+"\n" || f.p.sessions["s"].pendingConfigID == "" {
		t.Fatal("timeout did not forward once while awaiting config confirmation")
	}
	f.fromAdapter(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"configOptions":%s}}`, write.ID, optionList("id-a", "low")))
	f.deliver(timeout)
	s := f.p.sessions["s"]
	if f.adapter.String() != editorPrompt+"\n" || s.pendingConfigID != "" || s.option("model", "model").current() != "id-a" {
		t.Fatal("late config confirmation replayed the route or left stale options")
	}
}
