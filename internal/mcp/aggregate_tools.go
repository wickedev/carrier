package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/wickedev/carrier/internal/tool"
)

// This file exposes MCP *resources* and *prompts* — distinct from tools — to the
// model as a small set of aggregate, cross-server tools. Unlike per-tool
// adaptation (see mcpTool), these tools span every connected server: list calls
// fan out over the clients that advertise the capability, and read/get calls
// take an explicit "server" argument. They ship Exposure.Deferred so they stay
// out of the default tool list and are recovered on demand via tool_search;
// session wiring only registers them when at least one server supports the
// matching capability, so there are never dead tools.

// errResult mirrors tool.errResult (unexported there) for this package.
func errResult(format string, a ...any) (tool.Result, error) {
	return tool.Result{Content: "error: " + fmt.Sprintf(format, a...), IsError: true}, nil
}

func strArg(input map[string]any, key string) string {
	s, _ := input[key].(string)
	return s
}

// sortedServers returns the client server names in a stable order so aggregate
// listings are deterministic.
func sortedServers(clients map[string]*Client) []string {
	names := make([]string, 0, len(clients))
	for name := range clients {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// --- resources ----------------------------------------------------------------

type listResourcesTool struct {
	tool.Base
	clients map[string]*Client
}

// NewResourceTools returns the resource-facing tools (list_mcp_resources,
// read_mcp_resource) bound to the given server→client map.
func NewResourceTools(clients map[string]*Client) []tool.Tool {
	return []tool.Tool{
		&listResourcesTool{
			Base: tool.Base{
				ToolName: "list_mcp_resources",
				ToolDescription: "List resources exposed by connected MCP servers (files, data, " +
					"context the server makes available). Returns each resource's server, URI, " +
					"name, and MIME type. Optionally filter to one server.",
				ReadOnly:        true,
				ConcurrencySafe: true,
				Expose:          tool.Deferred,
				ToolSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"server": map[string]any{
							"type":        "string",
							"description": "Optional: limit to this MCP server name.",
						},
					},
				},
			},
			clients: clients,
		},
		&readResourceTool{
			Base: tool.Base{
				ToolName: "read_mcp_resource",
				ToolDescription: "Read the contents of one MCP resource by server and URI " +
					"(get the URI from list_mcp_resources).",
				ReadOnly:        true,
				ConcurrencySafe: true,
				Expose:          tool.Deferred,
				ToolSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"server": map[string]any{
							"type":        "string",
							"description": "The MCP server name that owns the resource.",
						},
						"uri": map[string]any{
							"type":        "string",
							"description": "The resource URI to read.",
						},
					},
					"required": []any{"server", "uri"},
				},
			},
			clients: clients,
		},
	}
}

func (t *listResourcesTool) Exec(ctx context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	filter := strArg(input, "server")
	var b strings.Builder
	count := 0
	for _, name := range sortedServers(t.clients) {
		if filter != "" && name != filter {
			continue
		}
		c := t.clients[name]
		if !c.Supports("resources") {
			continue
		}
		defs, err := c.ListResources(ctx)
		if err != nil {
			fmt.Fprintf(&b, "%s: error listing resources: %v\n", name, err)
			continue
		}
		for _, d := range defs {
			mime := d.MIMEType
			if mime == "" {
				mime = "-"
			}
			fmt.Fprintf(&b, "%s │ %s │ %s │ %s", name, d.URI, d.Name, mime)
			if d.Description != "" {
				fmt.Fprintf(&b, " │ %s", d.Description)
			}
			b.WriteByte('\n')
			count++
		}
	}
	if count == 0 {
		if b.Len() == 0 {
			return tool.Result{Content: "No MCP resources available."}, nil
		}
		return tool.Result{Content: b.String()}, nil
	}
	return tool.Result{Content: b.String()}, nil
}

type readResourceTool struct {
	tool.Base
	clients map[string]*Client
}

func (t *readResourceTool) Exec(ctx context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	server := strArg(input, "server")
	uri := strArg(input, "uri")
	if server == "" || uri == "" {
		return errResult("read_mcp_resource requires 'server' and 'uri'")
	}
	c, ok := t.clients[server]
	if !ok {
		return errResult("no MCP server named %q", server)
	}
	if !c.Supports("resources") {
		return errResult("MCP server %q does not support resources", server)
	}
	res, err := c.ReadResource(ctx, uri)
	if err != nil {
		return errResult("%v", err)
	}
	var b strings.Builder
	var images []tool.Image
	for i, cont := range res.Contents {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch {
		case cont.Text != "":
			b.WriteString(cont.Text)
		case cont.Blob != "" && strings.HasPrefix(cont.MIMEType, "image/"):
			images = append(images, tool.Image{MediaType: cont.MIMEType, Base64: cont.Blob})
			fmt.Fprintf(&b, "[attached %s image %s]", cont.MIMEType, cont.URI)
		case cont.Blob != "":
			fmt.Fprintf(&b, "[binary %s resource, %d base64 bytes]", cont.MIMEType, len(cont.Blob))
		}
	}
	if b.Len() == 0 && len(images) == 0 {
		return tool.Result{Content: fmt.Sprintf("Resource %s is empty.", uri)}, nil
	}
	return tool.Result{Content: b.String(), Images: images}, nil
}

// --- prompts ------------------------------------------------------------------

type listPromptsTool struct {
	tool.Base
	clients map[string]*Client
}

// NewPromptTools returns the prompt-facing tools (list_mcp_prompts,
// get_mcp_prompt) bound to the given server→client map.
func NewPromptTools(clients map[string]*Client) []tool.Tool {
	return []tool.Tool{
		&listPromptsTool{
			Base: tool.Base{
				ToolName: "list_mcp_prompts",
				ToolDescription: "List prompt templates exposed by connected MCP servers. Returns each " +
					"prompt's server, name, description, and arguments. Optionally filter to one server.",
				ReadOnly:        true,
				ConcurrencySafe: true,
				Expose:          tool.Deferred,
				ToolSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"server": map[string]any{
							"type":        "string",
							"description": "Optional: limit to this MCP server name.",
						},
					},
				},
			},
			clients: clients,
		},
		&getPromptTool{
			Base: tool.Base{
				ToolName: "get_mcp_prompt",
				ToolDescription: "Render an MCP prompt template by server and name, returning its messages. " +
					"Pass template arguments via 'arguments' (see list_mcp_prompts).",
				ReadOnly:        true,
				ConcurrencySafe: true,
				Expose:          tool.Deferred,
				ToolSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"server": map[string]any{
							"type":        "string",
							"description": "The MCP server name that owns the prompt.",
						},
						"name": map[string]any{
							"type":        "string",
							"description": "The prompt template name to render.",
						},
						"arguments": map[string]any{
							"type":        "object",
							"description": "Template argument values (string→string).",
						},
					},
					"required": []any{"server", "name"},
				},
			},
			clients: clients,
		},
	}
}

func (t *listPromptsTool) Exec(ctx context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	filter := strArg(input, "server")
	var b strings.Builder
	count := 0
	for _, name := range sortedServers(t.clients) {
		if filter != "" && name != filter {
			continue
		}
		c := t.clients[name]
		if !c.Supports("prompts") {
			continue
		}
		defs, err := c.ListPrompts(ctx)
		if err != nil {
			fmt.Fprintf(&b, "%s: error listing prompts: %v\n", name, err)
			continue
		}
		for _, d := range defs {
			fmt.Fprintf(&b, "%s │ %s", name, d.Name)
			if d.Description != "" {
				fmt.Fprintf(&b, " │ %s", d.Description)
			}
			if len(d.Arguments) > 0 {
				args := make([]string, 0, len(d.Arguments))
				for _, a := range d.Arguments {
					if a.Required {
						args = append(args, a.Name+"*")
					} else {
						args = append(args, a.Name)
					}
				}
				fmt.Fprintf(&b, " │ args: %s", strings.Join(args, ", "))
			}
			b.WriteByte('\n')
			count++
		}
	}
	if count == 0 && b.Len() == 0 {
		return tool.Result{Content: "No MCP prompts available."}, nil
	}
	return tool.Result{Content: b.String()}, nil
}

type getPromptTool struct {
	tool.Base
	clients map[string]*Client
}

func (t *getPromptTool) Exec(ctx context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	server := strArg(input, "server")
	name := strArg(input, "name")
	if server == "" || name == "" {
		return errResult("get_mcp_prompt requires 'server' and 'name'")
	}
	c, ok := t.clients[server]
	if !ok {
		return errResult("no MCP server named %q", server)
	}
	if !c.Supports("prompts") {
		return errResult("MCP server %q does not support prompts", server)
	}
	args := map[string]string{}
	if raw, ok := input["arguments"].(map[string]any); ok {
		for k, v := range raw {
			args[k] = fmt.Sprintf("%v", v)
		}
	}
	res, err := c.GetPrompt(ctx, name, args)
	if err != nil {
		return errResult("%v", err)
	}
	var b strings.Builder
	if res.Description != "" {
		fmt.Fprintf(&b, "%s\n\n", res.Description)
	}
	for i, m := range res.Messages {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s: %s", m.Role, m.Content.Text)
	}
	return tool.Result{Content: b.String()}, nil
}

// AnySupports reports whether any client in the map advertised the capability.
// Used by session wiring to decide whether to register the aggregate tools.
func AnySupports(clients map[string]*Client, capability string) bool {
	for _, c := range clients {
		if c.Supports(capability) {
			return true
		}
	}
	return false
}
