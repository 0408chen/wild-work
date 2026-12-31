package traework

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
	"wild-work/internal/auth"
)

const agentTask = "/api/agent/v3/create_agent_task"

type agentMap = map[string]any

func agentID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func agentJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// The agent endpoint needs the entire transcript on every turn.
func (c *Client) prepareAgent(src []byte, a *auth.Auth) ([]byte, error) {
	var o agentMap
	if err := json.Unmarshal(src, &o); err != nil {
		return nil, err
	}
	model, _ := o["model"].(string)
	model = strings.TrimPrefix(strings.TrimSpace(model), "traecode/")
	if model == "" {
		return nil, fmt.Errorf("missing TraeCode model")
	}
	var images []agentImage
	total := 0
	var p strings.Builder
	msgs, _ := o["messages"].([]any)
	lastTurn := 0
	for _, v := range msgs {
		m, _ := v.(agentMap)
		role, _ := m["role"].(string)
		if role == "user" {
			lastTurn = p.Len()
		}
		if role == "developer" {
			role = "system"
		}
		fmt.Fprintf(&p, "%s", role)
		if id, ok := m["tool_call_id"].(string); ok {
			fmt.Fprintf(&p, " [%s]", id)
		}
		p.WriteString(": ")
		switch content := m["content"].(type) {
		case string:
			p.WriteString(content)
		case []any:
			for _, part := range content {
				block, _ := part.(agentMap)
				if block["type"] == "image_url" || block["type"] == "input_image" || block["type"] == "image" || block["image_url"] != nil {
					if role != "user" {
						return nil, fmt.Errorf("TraeCode images require user role")
					}
					im, err := decodeAgentImage(block)
					if err != nil {
						return nil, err
					}
					total += len(im.data)
					if total > 2*maxAgentImage || len(images) >= 16 {
						return nil, fmt.Errorf("TraeCode accepts up to 16 images and 10 MiB total")
					}
					images = append(images, im)
					fmt.Fprintf(&p, "[image %d]\n", len(images))
					continue
				}
				text, ok := block["text"].(string)
				if !ok {
					return nil, fmt.Errorf("unsupported TraeCode content block")
				}
				p.WriteString(text)
				p.WriteByte('\n')
			}
		}
		if m["tool_calls"] != nil {
			p.WriteString(agentJSON(m["tool_calls"]))
		}
		p.WriteString("\n\n")
	}
	transcript := p.String()
	prompt := strings.TrimSpace(transcript)
	if prompt == "" {
		return nil, fmt.Errorf("missing TraeCode messages")
	}
	normalizeToolChoice(o)
	breakToolSchemaCycles(o)
	normalizeTools(o)
	tools, _ := o["tools"].([]any)
	names, labels := []string{}, []string{}
	defs, servers := []agentMap{}, []agentMap{}
	seen := map[string]bool{}
	choice, _ := o["tool_choice"].(string)
	for _, v := range tools {
		t, _ := v.(agentMap)
		f, _ := t["function"].(agentMap)
		n, _ := f["name"].(string)
		if n == "" || seen[n] || choice == "none" || (choice != "" && choice != "auto" && choice != "required" && choice != n) {
			continue
		}
		schema, _ := f["parameters"].(string)
		if schema == "" {
			schema = "{}"
		}
		desc, _ := f["description"].(string)
		seen[n] = true
		label := "mcp__local__" + n
		names = append(names, n)
		labels = append(labels, label)
		defs = append(defs, agentMap{"name": n, "label": n, "full_label": label, "description": desc, "input_schema": schema})
	}
	if len(defs) > 0 {
		servers = append(servers, agentMap{"server_name": "local", "server_label": "local", "description": "", "tools": defs})
	}
	fn := functionForModel(model)
	if fn != Function && fn != "solo_agent_lite" {
		fn = FunctionCode
	}
	// 长会话只在模板变量中保留完整历史。消息和图片查询保留末轮，避免重复携带历史。
	// 512 KiB 是社区观察值，只用来选择精简格式，不截断历史或拒绝请求。
	display := prompt
	copies := 2
	if len(images) > 0 {
		copies = 4
	}
	if copies*len(agentJSON(prompt))+len(agentJSON(servers)) >= 512<<10 && lastTurn > 0 {
		display = strings.TrimSpace(transcript[lastTurn:])
	}
	parts := []agentMap{{"type": "text", "text_content": display}}
	input := agentMap{"id": strings.ReplaceAll(agentID(), "-", "")[:24]}
	body := agentMap{
		"conversation_id": agentID(), "session_id": agentID(), "user_id": a.UID, "device_id": a.DeviceID,
		"agent_type": fn, "agent_id": fn, "agent_name": fn, "function": fn, "agent_version": "v3",
		"config_name": model, "model_name": model + "__dev", "config_source": 1, "mode_type": 0, "access_type": 1, "ide_version": "3.4.42",
		"user_input":          input,
		"render_context":      agentMap{"variables": agentJSON(agentMap{"user_input": prompt, "date": time.Now().Format("2006-01-02"), "workspace_path": ""})},
		"available_tool_list": labels, "mcp_tool_list": servers, "mcp_tool_name": agentMap{"local": names},
	}
	if len(images) > 0 {
		query := []agentMap{{"type": "text", "data": agentMap{"content": display}}}
		for _, im := range images {
			id, err := c.uploadAgentImage(a, im)
			if err != nil {
				return nil, err
			}
			parts = append(parts, agentMap{"type": "image", "image_id": id})
			query = append(query, agentMap{"type": "image", "data": agentMap{"image_id": id}})
		}
		input["query"] = agentJSON(query)
		body["query"] = input["query"]
	}
	input["messages"] = parts
	payload, err := json.Marshal(body)
	if err == nil {
		log.Printf("traecode agent request bytes=%d prompt_bytes=%d tools=%d images=%d compact=%t", len(payload), len(prompt), len(labels), len(images), display != prompt)
	}
	return payload, err
}

// Keep interleaved calls separate until the final event.
type agentCall struct{ id, name, args string }

// Agent v3 may split a call into independent JSON patches or raw fragments.
func mergeAgentPatch(dst, src agentMap) {
	for k, v := range src {
		switch b := v.(type) {
		case string:
			if a, ok := dst[k].(string); ok {
				dst[k] = a + b
				continue
			}
		case []any:
			if a, ok := dst[k].([]any); ok {
				dst[k] = append(a, b...)
				continue
			}
		case agentMap:
			if a, ok := dst[k].(agentMap); ok {
				mergeAgentPatch(a, b)
				continue
			}
		}
		dst[k] = v
	}
}
func joinAgentArgs(a, b string) string {
	var x, y agentMap
	if json.Unmarshal([]byte(a), &x) == nil && x != nil && json.Unmarshal([]byte(b), &y) == nil && y != nil {
		mergeAgentPatch(x, y)
		return agentJSON(x)
	}
	return a + b
}
func (s *sseState) addCall(data string) {
	var raw agentMap
	if json.Unmarshal([]byte(data), &raw) != nil {
		s.badCall = true
		return
	}
	id, _ := raw["toolcall_id"].(string)
	name, _ := raw["tool_name"].(string)
	if id == "" {
		id, _ = raw["id"].(string)
	}
	if id == "" {
		for i := len(s.calls) - 1; i >= 0; i-- {
			if name == "" || s.calls[i].name == name {
				id = s.calls[i].id
				break
			}
		}
		if id == "" {
			id = "call_" + agentID()
		}
	}
	args, ok := raw["arguments"].(string)
	if !ok && raw["arguments"] != nil {
		args = agentJSON(raw["arguments"])
	}
	for i := range s.calls {
		c := &s.calls[i]
		if c.id == id {
			if name != "" {
				c.name = name
			}
			c.args = joinAgentArgs(c.args, args)
			return
		}
	}
	s.calls = append(s.calls, agentCall{id, name, args})
}
func (s *sseState) finishCalls(ev *SOLOEvent) {
	if len(s.calls) == 0 && !s.badCall {
		return
	}
	defer func() { s.calls = nil; s.badCall = false }()
	out := []agentMap{}
	for i, c := range s.calls {
		if c.args == "" {
			c.args = "{}"
		}
		if c.name == "run_mcp" {
			var wrap agentMap
			if json.Unmarshal([]byte(c.args), &wrap) != nil {
				s.badCall = true
				break
			}
			c.name, _ = wrap["tool_name"].(string)
			if arg, ok := wrap["args"].(string); ok {
				c.args = arg
			} else {
				c.args = agentJSON(wrap["args"])
			}
		}
		c.name = strings.TrimPrefix(c.name, "mcp__local__")
		if c.id == "" || c.name == "" || !json.Valid([]byte(c.args)) {
			s.badCall = true
			break
		}
		out = append(out, agentMap{"index": i, "type": "function", "id": c.id, "function": agentMap{"name": c.name, "arguments": c.args}})
	}
	if s.badCall {
		*ev = SOLOEvent{Event: "error", ErrorCode: 502, ErrorMessage: "invalid TraeCode tool call"}
		return
	}
	ev.ToolCalls, _ = json.Marshal(out)
	if ev.FinishReason == "" || ev.FinishReason == "stop" {
		ev.FinishReason = "tool_calls"
	}
}
