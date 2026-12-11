package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	adviceMeta   = "codexp.dev/internal-review"
	advicePrefix = "<codexp-internal-review-v1:"
)

// Some adapters preserve block metadata on live echo, but replay a new text
// block from stored model input. The digest identifies an intact suffix even
// when the adapter joined it to the user's original text.
func adviceBlock(advice string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type":        "text",
		"text":        fmt.Sprintf("%s%x>\n%s", advicePrefix, sha256.Sum256([]byte(advice)), advice),
		"annotations": map[string]any{"audience": []string{"assistant"}},
		"_meta":       map[string]bool{adviceMeta: true},
	})
}

func publicBlock(block json.RawMessage) (json.RawMessage, bool) {
	var value struct {
		Type string
		Text string
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(block, &value) != nil || value.Type != "text" {
		return block, false
	}
	if bytes.Equal(value.Meta[adviceMeta], []byte("true")) {
		return nil, true
	}
	offset := strings.LastIndex(value.Text, advicePrefix)
	if offset < 0 {
		return block, false
	}
	digest, advice, ok := strings.Cut(value.Text[offset+len(advicePrefix):], ">\n")
	if !ok || len(digest) != sha256.Size*2 || fmt.Sprintf("%x", sha256.Sum256([]byte(advice))) != digest {
		return block, false
	}
	if offset == 0 {
		return nil, true
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(block, &fields)
	fields["text"], _ = json.Marshal(value.Text[:offset])
	clean, _ := json.Marshal(fields)
	return clean, true
}

// filterAdviceEcho handles both ACP update forms, including replay before a
// loaded session exists in the proxy. A nil result suppresses a private chunk.
func filterAdviceEcho(line []byte, params json.RawMessage) []byte {
	var envelope struct {
		Update struct {
			Kind    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
		}
	}
	if json.Unmarshal(params, &envelope) != nil {
		return line
	}
	var content json.RawMessage
	switch envelope.Update.Kind {
	case "user_message_chunk":
		clean, changed := publicBlock(envelope.Update.Content)
		if !changed {
			return line
		}
		if clean == nil {
			return nil
		}
		content = clean
	case "user_message":
		var blocks []json.RawMessage
		if json.Unmarshal(envelope.Update.Content, &blocks) != nil {
			return line
		}
		kept := make([]json.RawMessage, 0, len(blocks))
		changed := false
		for _, block := range blocks {
			clean, modified := publicBlock(block)
			changed = changed || modified
			if clean != nil {
				kept = append(kept, clean)
			}
		}
		if !changed {
			return line
		}
		content, _ = json.Marshal(kept)
	default:
		return line
	}
	// Preserve all other fields, including identifiers and extension metadata.
	var message, parameters, update map[string]json.RawMessage
	_ = json.Unmarshal(line, &message)
	_ = json.Unmarshal(params, &parameters)
	_ = json.Unmarshal(parameters["update"], &update)
	update["content"] = content
	parameters["update"], _ = json.Marshal(update)
	message["params"], _ = json.Marshal(parameters)
	out, _ := json.Marshal(message)
	return out
}
