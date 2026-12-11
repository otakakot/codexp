package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otakakot/codexp/internal/classifier"
	"github.com/otakakot/codexp/internal/policy"
)

func TestCascadeJudge(t *testing.T) {
	plan := policy.Plan{Pattern: policy.Cascade, Draft: policy.Role{Model: "light"}, Judge: policy.Role{Model: "review"}}
	for _, tc := range []struct {
		grade  string
		expect string
	}{
		{`{"score":3}`, "judge accepted"},
		{`{"score":2}`, "judge rejected"},
		{`{"score":6}`, ""},
		{`{"score":0}`, ""},
		{`{}`, ""},
	} {
		t.Run(tc.grade, func(t *testing.T) {
			var stages []string
			call := func(ctx context.Context, stage string, role policy.Role, instructions string, schema []byte) ([]byte, classifier.Usage, error) {
				stages = append(stages, stage+"/"+role.Model)
				if stage == "draft" {
					return []byte(`{"text":"a candidate"}`), classifier.Usage{}, nil
				}
				if !strings.Contains(instructions, `"draft":"a candidate"`) || !strings.Contains(instructions, `"task":"the request"`) {
					t.Errorf("judge input missing task or draft: %s", instructions)
				}
				return []byte(tc.grade), classifier.Usage{}, nil
			}
			advice, err := prepareWorkflow(t.Context(), plan, "the request", call)
			if !slices.Equal(stages, []string{"draft/light", "judge/review"}) {
				t.Fatalf("unexpected calls %v", stages)
			}
			if tc.expect == "" {
				var failure *roleError
				if !errors.As(err, &failure) || failure.model != "review" || advice != "" {
					t.Fatalf("invalid score produced %q, %v", advice, err)
				}
			} else if err != nil || !strings.Contains(advice, tc.expect) || !strings.Contains(advice, "a candidate") {
				t.Fatalf("got advice %q, %v", advice, err)
			}
		})
	}
}

func TestCritiqueRunsReviewersConcurrently(t *testing.T) {
	plan := policy.Plan{Pattern: policy.Critique, Root: policy.Role{Model: "root"}, Critics: []policy.Role{{Model: "first"}, {Model: "second"}}}
	entered := make(chan string, len(plan.Critics))
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	call := func(ctx context.Context, stage string, role policy.Role, instructions string, schema []byte) ([]byte, classifier.Usage, error) {
		if stage == "draft" && role.Model == "root" {
			return []byte(`{"text":"proposed"}`), classifier.Usage{}, nil
		}
		if stage != "critic" || !strings.Contains(instructions, `"draft":"proposed"`) {
			return nil, classifier.Usage{}, fmt.Errorf("unexpected %s call", stage)
		}
		entered <- role.Model
		select {
		case <-release:
			return fmt.Appendf(nil, `{"text":"%s feedback"}`, role.Model), classifier.Usage{}, nil
		case <-ctx.Done():
			return nil, classifier.Usage{}, ctx.Err()
		}
	}
	go func() {
		for range plan.Critics {
			select {
			case <-entered:
			case <-ctx.Done():
				return
			}
		}
		close(release)
	}()
	advice, err := prepareWorkflow(ctx, plan, "task", call)
	if err != nil || !strings.Contains(advice, `"reviews":["first feedback","second feedback"]`) {
		t.Fatalf("got %q, %v", advice, err)
	}
}

func TestWorkflowAdvicePreservesWireFields(t *testing.T) {
	wire := []byte(`{"id":9007199254740993,"method":"session/prompt","params":{"sessionId":"s","_meta":{"task":"one"},"prompt":[{"type":"text","text":"request","annotations":{"priority":0.5}}]},"extension":true}`)
	modified, err := withAdvice(wire, "internal notes")
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		ID        json.RawMessage
		Extension bool
		Params    struct {
			Meta   json.RawMessage `json:"_meta"`
			Prompt []struct {
				Text        string
				Annotations json.RawMessage
			}
		}
	}
	if err := json.Unmarshal(modified, &message); err != nil {
		t.Fatal(err)
	}
	if string(message.ID) != "9007199254740993" || !message.Extension || string(message.Params.Meta) != `{"task":"one"}` ||
		len(message.Params.Prompt) != 2 || string(message.Params.Prompt[0].Annotations) != `{"priority":0.5}` || message.Params.Prompt[0].Text != "request" || !strings.HasSuffix(message.Params.Prompt[1].Text, "\ninternal notes") {
		t.Fatalf("lost wire fields: %s", modified)
	}
	if original, err := withAdvice(wire, ""); err != nil || string(original) != string(wire) {
		t.Fatalf("forwarded request changed: %s, %v", original, err)
	}
}
