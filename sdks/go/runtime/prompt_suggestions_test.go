package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	agentacp "agent-acp.local/sdks/go"
	model "agent-acp.local/sdks/go/model"
)

type suggestionHandshake struct {
	Version      int            `json:"version"`
	Capabilities map[string]any `json:"capabilities"`
}

func TestPromptSuggestionsNegotiation(t *testing.T) {
	elicitation := map[string]any{"form": map[string]any{}}
	withoutSuggestions := map[string]any{"elicitation": elicitation}
	otherV1Capabilities := map[string]any{
		"elicitation": elicitation,
		"subagents":   map[string]any{},
		"session":     map[string]any{"notices": map[string]any{}, "compaction": map[string]any{}},
	}
	v1Suggestions := map[string]any{
		"elicitation": elicitation,
		"subagents":   map[string]any{},
		"session":     map[string]any{"notices": map[string]any{}, "compaction": map[string]any{}, "promptSuggestions": map[string]any{}},
	}
	v2Suggestions := map[string]any{
		"elicitation": elicitation,
		"session":     map[string]any{"promptSuggestions": map[string]any{}},
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		offers  []suggestionHandshake
	}{
		{"v1-default", false, []suggestionHandshake{{1, otherV1Capabilities}}},
		{"v1-opt-in", true, []suggestionHandshake{{1, v1Suggestions}}},
		{"v2-default", false, []suggestionHandshake{{2, withoutSuggestions}}},
		{"v2-opt-in", true, []suggestionHandshake{{2, v2Suggestions}}},
		{"fallback-default", false, []suggestionHandshake{{2, withoutSuggestions}, {1, otherV1Capabilities}}},
		{"fallback-opt-in", true, []suggestionHandshake{{2, v2Suggestions}, {1, v1Suggestions}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offers, err := json.Marshal(tc.offers)
			if err != nil {
				t.Fatal(err)
			}
			rt, err := New(Config{
				HarnessInstance: "suggestion-fixture", WorkingDirectory: t.TempDir(),
				Command: os.Args[0], Args: []string{"-test.run=^TestPromptSuggestionsPeer$"},
				Env:             map[string]string{"ACP_SUGGESTION_TEST_OFFERS": string(offers)},
				ProtocolVersion: tc.offers[0].Version, PromptSuggestions: tc.enabled,
				ChildSessions: true, NoticeUpdates: true, CompactionUpdates: true,
				Elicitation: &Elicitation{Form: true, Create: func(context.Context, ElicitationRequest) (ElicitationResponse, error) {
					return ElicitationResponse{}, nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			opened, err := agentacp.New(rt).Open(ctx, &model.OpenRequest{HarnessInstance: "suggestion-fixture"})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.offers[len(tc.offers)-1].Version
			if got, err := rt.NegotiatedProtocolVersion(opened.GetSession().GetRef()); err != nil || got != want {
				t.Fatalf("negotiated version = %d, %v; want %d", got, err, want)
			}
		})
	}
}

func TestPromptSuggestionsV1HarnessParser(t *testing.T) {
	// Exercise the generated parser bundled with the pinned local Claude harness.
	parser, err := filepath.Abs("../../../harnesses/local/node_modules/@agentclientprotocol/sdk/dist/v1/unstable/schema/zod.gen.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(parser); os.IsNotExist(err) {
		t.Skip("install the pinned harnesses with npm ci --prefix harnesses/local")
	} else if err != nil {
		t.Fatal(err)
	}
	config := Config{PromptSuggestions: true}
	request, err := json.Marshal(config.initializeParams(1, nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", `
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const { zInitializeRequest } = await import(pathToFileURL(process.argv[1]));
const request = zInitializeRequest.parse(JSON.parse(readFileSync(0, "utf8")));
assert.deepStrictEqual(request.clientCapabilities?.session?.promptSuggestions, {});
`, parser)
	cmd.Stdin = bytes.NewReader(request)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("v1 harness parser did not preserve the capability: %v\n%s", err, output)
	}
}

func TestPromptSuggestionsPeer(t *testing.T) {
	config := os.Getenv("ACP_SUGGESTION_TEST_OFFERS")
	if config == "" {
		return
	}
	var offers []suggestionHandshake
	if err := json.Unmarshal([]byte(config), &offers); err != nil || len(offers) == 0 {
		os.Exit(1)
	}
	selected := offers[len(offers)-1].Version
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		if json.Unmarshal(in.Bytes(), &req) != nil {
			os.Exit(2)
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch {
		case req.Method == "initialize" && len(offers) > 0:
			expected := offers[0]
			offers = offers[1:]
			capKey, otherKey := "clientCapabilities", "capabilities"
			if expected.Version == 2 {
				capKey, otherKey = otherKey, capKey
			}
			_, hasWrongKey := req.Params[otherKey]
			if hasWrongKey || req.Params["protocolVersion"] != float64(expected.Version) ||
				!reflect.DeepEqual(req.Params[capKey], expected.Capabilities) {
				reply["error"] = map[string]any{"code": -32602, "message": fmt.Sprintf(
					"got initialize %s; want v%d %s=%v", in.Bytes(), expected.Version, capKey, expected.Capabilities)}
				break
			}
			result := map[string]any{"protocolVersion": selected}
			if selected == 2 {
				result["info"] = map[string]string{"name": "fixture", "title": "Fixture", "version": "1"}
				result["capabilities"] = map[string]any{"session": map[string]any{}}
			}
			reply["result"] = result
		case req.Method == "session/new" && len(offers) == 0:
			reply["result"] = map[string]string{"sessionId": "suggestion-session"}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "unexpected request: " + req.Method}
		}
		if out.Encode(reply) != nil {
			os.Exit(3)
		}
	}
	os.Exit(0)
}
