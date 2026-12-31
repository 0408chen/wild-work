package traework

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"wild-work/internal/auth"
	"wild-work/internal/provider"
)

func TestAgentV3Local(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var x agentMap
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			t.Error("invalid payload")
		}
		if r.URL.Path != agentTask || x["model_name"] != "minimax-m4__dev" || x["agent_version"] != "v3" || !strings.Contains(agentJSON(x["render_context"]), "hello") || agentJSON(x["available_tool_list"]) != "[\"mcp__local__lookup\"]" {
			t.Error("invalid agent payload")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: thought\ndata: {\"thought\":\"OK\"}\n\nevent: turn_completion\ndata: {}\n\n")
	}))
	defer server.Close()
	c := NewTraeCode()
	c.AgentHost = server.URL
	c.StreamHTTP = server.Client()
	rc, code, _, err := c.ChatStream(&auth.Auth{UID: "local"}, []byte(`{"model":"minimax-m4","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`))
	if err != nil || code != 200 {
		t.Fatal(code, err)
	}
	defer rc.Close()
	w := httptest.NewRecorder()
	_, err = c.Stream(w, rc, "minimax-m4")
	if err != nil || !strings.Contains(w.Body.String(), "OK") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal(err, w.Body.String())
	}
}
func TestAgentCallLocal(t *testing.T) {
	input := `event: tool_call
data: {"toolcall_id":"one","tool_name":"run_mcp","arguments":"{\"tool_name\":\"lookup\","}

event: tool_call
data: {"toolcall_id":"one","arguments":"\"args\":{\"n\":1}}"}

event: turn_completion
data: {"finish_reason":"stop"}

`
	obj, err := AggregateWithModel(strings.NewReader(input), "minimax-m4")
	if err != nil || !strings.Contains(agentJSON(obj), "lookup") || strings.Contains(agentJSON(obj), "run_mcp") {
		t.Fatal(err, obj)
	}
	w := httptest.NewRecorder()
	_, err = StreamWithModel(w, strings.NewReader(input), "minimax-m4")
	if err != nil || !strings.Contains(w.Body.String(), "lookup") || !strings.Contains(w.Body.String(), `"finish_reason":"tool_calls"`) {
		t.Fatal(err, w.Body.String())
	}
}

func TestAgentPatchFields(t *testing.T) {
	got := joinAgentArgs(agentJSON(agentMap{"args": agentMap{"text": "hello"}}), agentJSON(agentMap{"args": agentMap{"text": " world"}}))
	if !strings.Contains(got, "hello world") {
		t.Fatal(got)
	}
}
func TestAgentDeniedLocal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		json.NewEncoder(w).Encode(agentMap{"code": 4011, "message": "access_rejected [U002]"})
	}))
	defer server.Close()
	c := NewTraeCode()
	c.AgentHost = server.URL
	c.StreamHTTP = server.Client()
	_, code, raw, _ := c.ChatStream(&auth.Auth{}, []byte(agentJSON(agentMap{"model": "minimax-m4", "messages": []agentMap{{"role": "user", "content": "hello"}}})))
	if code != 403 || c.Classify(code, string(raw)) != provider.ErrPassthrough || !strings.Contains(string(raw), "trae_4011") {
		t.Fatalf("%d", code)
	}
}

func TestAgentCompactHistory(t *testing.T) {
	history := "private-marker" + strings.Repeat("x", 270000)
	src := agentMap{"model": "test", "messages": []agentMap{{"role": "user", "content": history}, {"role": "assistant", "content": "answer"}, {"role": "user", "content": "latest"}}}
	b, err := NewTraeCode().prepareAgent([]byte(agentJSON(src)), &auth.Auth{})
	if err != nil || strings.Count(string(b), "private-marker") != 1 || !strings.Contains(string(b), "answer") || !strings.Contains(string(b), "latest") || len(b) > 300000 {
		t.Fatal(err, len(b))
	}
}
func TestAgentRefusalKinds(t *testing.T) {
	for _, v := range []struct {
		code int64
		msg  string
		want provider.ErrKind
	}{{4011, "access_rejected [U002]", provider.ErrPassthrough}, {4011, "rate limit", provider.ErrSoftRate}, {1005, "plan", provider.ErrHardCredit}, {4011, "other", provider.ErrClient}} {
		if got := (&SOLOStreamError{Code: v.code, Msg: v.msg}).Kind(); got != v.want {
			t.Fatal(v, got)
		}
	}
}

func TestAgentDenialEvent(t *testing.T) {
	input := "event: error\ndata: " + agentJSON(agentMap{"code": 4011, "message": "access_rejected [U002] private-marker"}) + "\n\n"
	_, err := AggregateWithModel(strings.NewReader(input), "test")
	se, ok := err.(*SOLOStreamError)
	if !ok || se.Kind() != provider.ErrPassthrough || strings.Contains(err.Error(), "private-marker") {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	_, err = NewTraeCode().Stream(w, strings.NewReader(input), "test")
	if err == nil || !strings.Contains(w.Body.String(), "trae_4011") || strings.Contains(w.Body.String(), "private-marker") {
		t.Fatal(err, w.Body.String())
	}
}
