package traework

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"wild-work/internal/auth"
)

const samplePNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg=="

func TestTraeImagePipeline(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			var routes []string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				routes = append(routes, r.URL.Path)
				raw, _ := io.ReadAll(r.Body)
				switch r.URL.Path {
				case imageInit:
					if r.Header.Get("X-Uid") != "local" || !strings.Contains(string(raw), ".png") {
						t.Error("init")
					}
					fmt.Fprintf(w, `{"Result":{"store_infos":[{"store_uri":"obj","auth":"scoped"}],"session_key":"key","upload_hosts":[%q]}}`, "https://"+r.Host)
				case "/obj":
					if r.Method != "PUT" || r.Header.Get("Authorization") != "scoped" || r.Header.Get("X-Uid") != "" || r.Header.Get("Content-CRC32") != fmt.Sprintf("%08x", crc32.ChecksumIEEE(raw)) || r.Header.Get("Content-Type") != "image/png" {
						t.Error("PUT")
					}
					if fail {
						http.Error(w, "private", 403)
					}
				case imageCommit:
					if !strings.Contains(string(raw), `"session_key":"key"`) {
						t.Error("commit")
					}
					io.WriteString(w, `{"data":{"override_resource_id":"ref"}}`)
				case agentTask:
					var x agentMap
					if json.Unmarshal(raw, &x) != nil || x["config_name"] != "deepseek-v4.1-flash" || strings.Contains(string(raw), "base64") {
						t.Error("payload")
					}
					input := x["user_input"].(agentMap)
					if input["query"] != x["query"] || !strings.Contains(input["query"].(string), `"image_id":"ref"`) || !strings.Contains(agentJSON(input["messages"]), `"image_id":"ref"`) {
						t.Error("references")
					}
					io.WriteString(w, "data: [DONE]\n\n")
				default:
					t.Error("unexpected request")
				}
			}))
			defer srv.Close()
			c := NewTraeCode()
			c.AgentHost = srv.URL
			c.HTTP = srv.Client()
			c.StreamHTTP = c.HTTP
			body := []byte(fmt.Sprintf(`{"model":"traecode/deepseek-v4.1-flash","messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":%q}}]}]}`, samplePNG))
			rc, status, b, err := c.ChatStream(&auth.Auth{UID: "local"}, body)
			if rc != nil {
				rc.Close()
			}
			if err != nil || (fail && (status != 502 || len(routes) != 2 || strings.Contains(string(b), "private"))) || (!fail && (status != 200 || len(routes) != 4)) {
				t.Fatal(status, routes, err)
			}
		})
	}
}
func TestTraeImageReject(t *testing.T) {
	for _, v := range []string{"https://example.org/img", "data:image/png;base64,AA==", "data:image/png;base64,!!", strings.Replace(samplePNG, "png", "jpeg", 1)} {
		if _, err := decodeAgentImage(agentMap{"image_url": v}); err == nil {
			t.Error("invalid input accepted")
		}
	}
}
