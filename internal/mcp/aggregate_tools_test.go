package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/wickedev/carrier/internal/tool"
)

// fakeClients builds a one-server client map ("fake") whose server advertises
// resources and prompts.
func fakeClients(t *testing.T) map[string]*Client {
	t.Helper()
	c := newFakeClient(t)
	return map[string]*Client{"fake": c}
}

func TestSupportsCapabilities(t *testing.T) {
	c := newFakeClient(t)
	for _, cap := range []string{"tools", "resources", "prompts"} {
		if !c.Supports(cap) {
			t.Fatalf("expected Supports(%q) true", cap)
		}
	}
	if c.Supports("nope") {
		t.Fatalf("Supports(nope) should be false")
	}

	// A tools-only server supports neither resources nor prompts.
	to := NewClient(NewInProcessTransport(toolsOnlyServer), ClientConfig{})
	t.Cleanup(func() { _ = to.Close() })
	if _, err := to.Initialize(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	if to.Supports("resources") || to.Supports("prompts") {
		t.Fatalf("tools-only server should not support resources/prompts")
	}
}

func TestClientResourcesRoundTrip(t *testing.T) {
	c := newFakeClient(t)
	defs, err := c.ListResources(context.Background())
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(defs) != 1 || defs[0].URI != "file:///readme.md" {
		t.Fatalf("unexpected resources: %+v", defs)
	}
	res, err := c.ReadResource(context.Background(), "file:///readme.md")
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if len(res.Contents) != 1 || res.Contents[0].Text != "# Hello" {
		t.Fatalf("unexpected contents: %+v", res.Contents)
	}
}

func TestClientPromptsRoundTrip(t *testing.T) {
	c := newFakeClient(t)
	defs, err := c.ListPrompts(context.Background())
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	if len(defs) != 1 || defs[0].Name != "greet" {
		t.Fatalf("unexpected prompts: %+v", defs)
	}
	got, err := c.GetPrompt(context.Background(), "greet", map[string]string{"who": "Sam"})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if len(got.Messages) != 1 || got.Messages[0].Content.Text != "Hello, Sam" {
		t.Fatalf("unexpected prompt render: %+v", got.Messages)
	}
}

func TestListResourcesToolAggregates(t *testing.T) {
	clients := fakeClients(t)
	tools := NewResourceTools(clients)
	if len(tools) != 2 {
		t.Fatalf("expected 2 resource tools, got %d", len(tools))
	}
	list := tools[0]
	if list.Name() != "list_mcp_resources" || list.Exposure() != tool.Deferred {
		t.Fatalf("unexpected list tool: %s exposure=%v", list.Name(), list.Exposure())
	}
	res, err := list.Exec(context.Background(), map[string]any{}, tool.ExecContext{})
	if err != nil || res.IsError {
		t.Fatalf("list exec: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Content, "fake") || !strings.Contains(res.Content, "file:///readme.md") {
		t.Fatalf("listing missing server/uri: %q", res.Content)
	}
}

func TestReadResourceTool(t *testing.T) {
	clients := fakeClients(t)
	read := NewResourceTools(clients)[1]
	if read.Name() != "read_mcp_resource" {
		t.Fatalf("unexpected tool name %q", read.Name())
	}

	// Happy path.
	res, err := read.Exec(context.Background(), map[string]any{
		"server": "fake", "uri": "file:///readme.md",
	}, tool.ExecContext{})
	if err != nil || res.IsError {
		t.Fatalf("read exec: err=%v res=%+v", err, res)
	}
	if res.Content != "# Hello" {
		t.Fatalf("read content: %q", res.Content)
	}

	// Unknown server is an error result.
	bad, _ := read.Exec(context.Background(), map[string]any{
		"server": "ghost", "uri": "x",
	}, tool.ExecContext{})
	if !bad.IsError {
		t.Fatalf("expected error for unknown server, got %+v", bad)
	}
}

func TestPromptToolsAggregateAndRender(t *testing.T) {
	clients := fakeClients(t)
	tools := NewPromptTools(clients)
	if len(tools) != 2 {
		t.Fatalf("expected 2 prompt tools, got %d", len(tools))
	}
	list, get := tools[0], tools[1]

	lres, err := list.Exec(context.Background(), map[string]any{}, tool.ExecContext{})
	if err != nil || lres.IsError {
		t.Fatalf("prompt list: err=%v res=%+v", err, lres)
	}
	if !strings.Contains(lres.Content, "greet") || !strings.Contains(lres.Content, "who*") {
		t.Fatalf("prompt listing missing name/required arg: %q", lres.Content)
	}

	gres, err := get.Exec(context.Background(), map[string]any{
		"server": "fake", "name": "greet",
		"arguments": map[string]any{"who": "Ada"},
	}, tool.ExecContext{})
	if err != nil || gres.IsError {
		t.Fatalf("prompt get: err=%v res=%+v", err, gres)
	}
	if !strings.Contains(gres.Content, "Hello, Ada") {
		t.Fatalf("prompt render: %q", gres.Content)
	}
}

// TestResourcesOnlyServerRetained locks the session-setup contract: a server
// that supports resources/prompts but has no tools/list must NOT be dropped on
// tool-registration failure — its resource/prompt tools still have to work.
func TestResourcesOnlyServerRetained(t *testing.T) {
	c := NewClient(NewInProcessTransport(resourcesOnlyServer), ClientConfig{})
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}

	// tools/list errors (the session must tolerate this, not drop the client).
	if err := RegisterInto(tool.NewRegistry(), "resonly", c); err == nil {
		t.Fatalf("expected RegisterInto to fail for a tools-less server")
	}
	// And the server does not advertise tools, so the session suppresses the log.
	if c.Supports("tools") {
		t.Fatalf("resources-only server should not advertise tools")
	}

	// The aggregate resource/prompt tools still work against the retained client.
	clients := map[string]*Client{"resonly": c}
	if !AnySupports(clients, "resources") || !AnySupports(clients, "prompts") {
		t.Fatalf("retained client should back resource/prompt tools")
	}
	listRes := NewResourceTools(clients)[0]
	res, err := listRes.Exec(context.Background(), map[string]any{}, tool.ExecContext{})
	if err != nil || res.IsError || !strings.Contains(res.Content, "mem://note") {
		t.Fatalf("resource listing failed: err=%v res=%+v", err, res)
	}
	listPrompts := NewPromptTools(clients)[0]
	pres, err := listPrompts.Exec(context.Background(), map[string]any{}, tool.ExecContext{})
	if err != nil || pres.IsError || !strings.Contains(pres.Content, "resonly") {
		t.Fatalf("prompt listing failed: err=%v res=%+v", err, pres)
	}
}

func TestAnySupportsGating(t *testing.T) {
	// Tools-only server → no resource/prompt support.
	to := NewClient(NewInProcessTransport(toolsOnlyServer), ClientConfig{})
	t.Cleanup(func() { _ = to.Close() })
	if _, err := to.Initialize(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	only := map[string]*Client{"toolsonly": to}
	if AnySupports(only, "resources") || AnySupports(only, "prompts") {
		t.Fatalf("tools-only map should not report resource/prompt support")
	}

	mixed := map[string]*Client{"toolsonly": to, "fake": newFakeClient(t)}
	if !AnySupports(mixed, "resources") || !AnySupports(mixed, "prompts") {
		t.Fatalf("mixed map should report support via the capable server")
	}
}
